package connection

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"time"

	"github.com/vioira/viorka-agent/internal/state"
	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

var errTelemetryStopped = errors.New("telemetry scheduler stopped")

type telemetryClientSession struct {
	client               *Client
	identity             state.Identity
	credential           sessionCredential
	port                 *telemetryWSSPort
	generation, readyID  string
	activationResultID   string
	awaitingActivation   bool
	applied              bool
	allowServiceActivity bool
	allowUserTraffic     bool
	reportProbeStatus    bool
}

func (t *telemetryClientSession) enqueue(event telemetryEvent) error {
	runner := t.client.telemetry
	if runner == nil {
		return fmt.Errorf("telemetry not negotiated")
	}
	select {
	case <-runner.done:
		return fmt.Errorf("%w: %v", errTelemetryStopped, runner.err)
	default:
	}
	select {
	case runner.events <- event:
		return nil
	default:
		return fmt.Errorf("telemetry control queue full")
	}
}
func (t *telemetryClientSession) close() {
	if t.port != nil {
		t.port.close()
	}
	if t.client.telemetry != nil {
		if err := t.enqueue(telemetryEvent{kind: "disconnected"}); err != nil {
			t.client.telemetry.cancel()
		}
	}
}
func (t *telemetryClientSession) control(control telemetryControl, send func(v1.Envelope) error) error {
	if control.generation != t.generation {
		return nil
	}
	var message v1.Envelope
	if control.settings != nil {
		result := *control.settings
		// Bind the result to this session and the exact settings handed to
		// the scheduler, even when a newer revision is already in flight.
		if t.reportProbeStatus && result.State == "applied" {
			result.ProbeStatus = t.client.cfg.ProbeStatus(control.probe)
		}
		message = v1.Message("node.settings.v3_result", t.identity.NodeID, ID(), result)
	} else if control.demand != nil {
		message = v1.Message("node.metrics.demand_result", t.identity.NodeID, ID(), control.demand)
	} else {
		return fmt.Errorf("empty telemetry control result")
	}
	message.CorrelationID = control.correlation
	if err := send(message); err != nil {
		return err
	}
	if control.settings != nil {
		if control.correlation == t.readyID {
			t.applied = control.settings.State == "applied"
		}
		if t.awaitingActivation && control.settings.State == "applied" {
			t.activationResultID = message.MessageID
		}
	}
	return nil
}
func (t *telemetryClientSession) handle(e v1.Envelope, send func(v1.Envelope) error) (bool, error) {
	switch e.Type {
	case "node.telemetry.ready", "node.telemetry.activated", "node.settings.v3", "node.metrics.demand", "node.metrics.receipt":
	default:
		return false, nil
	}
	if !t.client.telemetryEnabled || e.Revision != nil {
		return true, fmt.Errorf("unnegotiated telemetry message")
	}
	if e.Type == "node.metrics.receipt" {
		if !t.applied || t.port == nil {
			return true, fmt.Errorf("telemetry receipt before ready")
		}
		t.port.receipt(e)
		return true, nil
	}
	if e.Type == "node.telemetry.activated" {
		var activation v1.TelemetryActivated
		if !t.awaitingActivation || !t.applied || t.activationResultID == "" || e.CorrelationID != t.activationResultID ||
			v1.ValidateTelemetryJSON(e.Payload, "TelemetryActivated", false) != nil ||
			v1.DecodeTelemetry(e.Payload, &activation, false) != nil || activation.SessionGeneration != t.generation {
			return true, fmt.Errorf("invalid telemetry activation")
		}
		if err := t.enqueue(telemetryEvent{kind: "activated", credential: t.credential, serverGeneration: t.generation}); err != nil {
			return true, err
		}
		t.awaitingActivation = false
		return true, nil
	}
	if e.CorrelationID != "" {
		return true, fmt.Errorf("unexpected telemetry correlation")
	}
	switch e.Type {
	case "node.telemetry.ready":
		if t.generation != "" {
			return true, fmt.Errorf("duplicate telemetry ready")
		}
		var ready v1.TelemetryReady
		if v1.ValidateTelemetryJSON(e.Payload, "TelemetryReady", false) != nil || v1.DecodeTelemetry(e.Payload, &ready, false) != nil || ready.DailyTrafficReconcile && !ready.DailyTraffic || ready.Resources && runtime.GOOS != "linux" || !ready.WebsocketOnly || ready.Settings == nil || ready.Settings.Validate() != nil {
			return true, fmt.Errorf("invalid telemetry ready")
		}
		if ready.UserTraffic && !t.allowUserTraffic || ready.ServiceActivity && !t.allowServiceActivity {
			return true, fmt.Errorf("engine telemetry not negotiated")
		}
		t.client.activitySupported.Store(ready.ServiceActivity)
		t.client.userTrafficSupported.Store(ready.UserTraffic)
		t.client.resourcesSupported.Store(ready.Resources)
		t.client.slowUptimeSupported.Store(ready.SlowUptime)
		t.client.historyReplaySupported.Store(ready.HistoryReplay)
		t.client.dailyTrafficSupported.Store(ready.DailyTraffic)
		t.client.dailyReconcileSupported.Store(ready.DailyTrafficReconcile)
		if !validProbeNegotiation(ready.Settings, ready.IcmpProbe && ready.TcpProbe) || ready.IcmpProbe && !ready.TcpProbe {
			return true, fmt.Errorf("ICMP probes not negotiated")
		}
		if ready.ProbeStatus && (!ready.TcpProbe || ready.Settings.TcpProbe == nil) {
			return true, fmt.Errorf("probe status requires managed probe settings")
		}
		t.reportProbeStatus = ready.ProbeStatus
		t.client.icmpProbeSupported.Store(ready.IcmpProbe)
		t.client.tcpProbeSupported.Store(ready.TcpProbe)
		t.generation = ready.SessionGeneration
		t.readyID = e.MessageID
		t.awaitingActivation = ready.ActivationAck
		t.port = t.client.telemetryBridge.attach()
		t.port.reconcile = ready.DailyTrafficReconcile
		t.port.dailyAck = func(ctx context.Context, sent []*v1.TelemetryDailyTraffic, acks []*v1.TelemetryDailyTrafficAck) {
			ledger := t.client.dailyLedger
			if ledger == nil {
				return
			}
			if ready.DailyTrafficReconcile {
				if err := ledger.ReconcileDaily(ctx, sent, acks); err != nil {
					t.client.log().Warn("日流量校准未持久化", "error", err)
				}
				return
			}
			ledger.AcknowledgeDaily(acks)
		}
		if t.client.telemetry != nil {
			return true, t.enqueue(telemetryEvent{kind: "ready", correlation: e.MessageID, settings: *ready.Settings, credential: t.credential, serverGeneration: ready.SessionGeneration, awaitActivation: t.awaitingActivation})
		}
		return true, t.start(ready, send)
	case "node.settings.v3":
		if t.generation == "" {
			return true, fmt.Errorf("settings before telemetry ready")
		}
		var settings v1.TelemetrySettings
		if v1.ValidateTelemetryJSON(e.Payload, "TelemetrySettings", false) != nil || v1.DecodeTelemetry(e.Payload, &settings, false) != nil {
			return true, fmt.Errorf("invalid telemetry settings")
		}
		if !validProbeNegotiation(&settings, t.client.icmpProbeSupported.Load()) {
			return true, fmt.Errorf("ICMP probes not negotiated")
		}
		if !t.applied || t.awaitingActivation {
			t.readyID = e.MessageID
			if t.client.telemetry == nil {
				return true, t.start(v1.TelemetryReady{SessionGeneration: t.generation, Settings: &settings}, send)
			}
			return true, t.enqueue(telemetryEvent{kind: "ready", correlation: e.MessageID, settings: settings, credential: t.credential, serverGeneration: t.generation, awaitActivation: t.awaitingActivation})
		}
		return true, t.enqueue(telemetryEvent{kind: "settings", correlation: e.MessageID, settings: settings})
	case "node.metrics.demand":
		if !t.applied || t.awaitingActivation {
			return true, fmt.Errorf("demand before telemetry activation")
		}
		var demand v1.TelemetryDemand
		if v1.ValidateTelemetryJSON(e.Payload, "TelemetryDemand", false) != nil || v1.DecodeTelemetry(e.Payload, &demand, false) != nil {
			return true, fmt.Errorf("invalid telemetry demand")
		}
		return true, t.enqueue(telemetryEvent{kind: "demand", correlation: e.MessageID, demand: demand})
	}
	return true, nil
}
func validProbeNegotiation(settings *v1.TelemetrySettings, icmp bool) bool {
	if icmp || settings.TcpProbe == nil {
		return true
	}
	for _, target := range settings.TcpProbe.Targets {
		if strings.HasPrefix(target, v1.ICMPPrefix) {
			return false
		}
	}
	return true
}

func (t *telemetryClientSession) start(ready v1.TelemetryReady, send func(v1.Envelope) error) error {
	c := t.client
	settings, err := loadTelemetrySettings(c.store, t.identity)
	if err != nil {
		return err
	}
	settings.setLogLevel = c.applyLogLevel
	settings.logger = c.logger
	var sources telemetrySources
	if c.telemetrySource != nil {
		sources, err = c.telemetrySource()
	} else {
		sources, err = newTelemetrySources(c.cfg, c.store, t.identity, c.log(), c.activitySupported.Load, c.userTrafficSupported.Load, c.resourcesSupported.Load, c.tcpProbeSupported.Load, c.slowUptimeSupported.Load, c.addresses, c.probeBudget)
	}
	if err != nil {
		return err
	}
	settings.validate = sources.validate
	settings.configure = sources.configure
	settings.configureProbe = sources.configureProbe
	result := settings.apply(*ready.Settings)
	if result.State != "applied" {
		return t.control(telemetryControl{generation: t.generation, correlation: t.readyID, settings: &result, probe: ready.Settings.TcpProbe}, send)
	}
	c.serviceMeters = sources.serviceMeters
	c.dailyLedger = sources.dailyLedger
	c.trafficCalibrate = sources.calibrate
	var run [16]byte
	if _, err = rand.Read(run[:]); err != nil {
		return fmt.Errorf("telemetry run identity: %w", err)
	}
	run[6] = (run[6] & 15) | 64
	run[8] = (run[8] & 63) | 128
	runID := fmt.Sprintf("%x-%x-%x-%x-%x", run[:4], run[4:6], run[6:8], run[8:10], run[10:])
	schedule, err := newTelemetrySchedule(c.runCtx, *ready.Settings, t.credential.Generation, t.generation, time.Now(), sources)
	if err != nil {
		return err
	}
	if err = t.control(telemetryControl{generation: t.generation, correlation: t.readyID, settings: &result, probe: ready.Settings.TcpProbe}, send); err != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return errors.Join(err, schedule.workers.stop(ctx))
	}
	schedule.window.maxBytes = c.cfg.TelemetryBufferBytes
	schedule.features = c.telemetryFeatures
	schedule.window.historyEnabled = c.historyReplaySupported.Load()
	c.telemetry = startTelemetryRunner(c.runCtx, schedule, t.credential, settings, c.telemetryTransport(t.identity.NodeID, runID, c.telemetryBridge.delivery), time.Now, t.awaitingActivation)
	return nil
}
