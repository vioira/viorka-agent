package connection

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

type telemetryEvent struct {
	kind             string
	correlation      string
	demand           v1.TelemetryDemand
	settings         v1.TelemetrySettings
	credential       sessionCredential
	serverGeneration string
	awaitActivation  bool
}
type telemetryControl struct {
	generation  string
	correlation string
	demand      *v1.TelemetryDemandResult
	settings    *v1.TelemetrySettingsResult
	probe       *v1.TelemetryTCPProbeSettings
}
type telemetryTransmission struct {
	send       *telemetrySend
	credential sessionCredential
}
type telemetryTransmissionResult struct {
	send *telemetrySend
	err  error
}

// transmit executes one logical window, using the existing management writer
// for WSS. It must not retry or retain a flight after returning. The runner
// supplies a 15-second deadline and owns the sole sending worker.
type telemetryTransmit func(context.Context, telemetryTransmission) error

type telemetryDiagnostics struct {
	Completed [5]uint64
	Errors    [5]error
}
type telemetryRunner struct {
	health      atomic.Pointer[heartbeatDiagnostics]
	diagnostics chan telemetryDiagnostics
	meterWake   chan struct{}
	events      chan telemetryEvent
	controls    chan telemetryControl
	done        chan struct{}
	cancel      context.CancelFunc
	err         error // published by closing done
}

// requestMeter follows the successful task.result write on the management
// socket. Bursts need just one fresh snapshot after the last grant change.
func (r *telemetryRunner) requestMeter() {
	select {
	case r.meterWake <- struct{}{}:
	default:
	}
}

func startTelemetryRunner(parent context.Context, s *telemetrySchedule, credential sessionCredential, settings *telemetrySettings, transmit telemetryTransmit, now func() time.Time, awaitActivation bool) *telemetryRunner {
	ctx, cancel := context.WithCancel(parent)
	r := &telemetryRunner{meterWake: make(chan struct{}, 1), diagnostics: make(chan telemetryDiagnostics, 1), events: make(chan telemetryEvent, 8), controls: make(chan telemetryControl, 8), done: make(chan struct{}), cancel: cancel}
	go r.run(ctx, s, credential, settings, transmit, now, awaitActivation)
	return r
}
func (r *telemetryRunner) run(ctx context.Context, s *telemetrySchedule, credential sessionCredential, settings *telemetrySettings, transmit telemetryTransmit, now func() time.Time, awaitActivation bool) {
	logger := settings.logger
	if logger == nil {
		logger = slog.Default()
	}
	defer close(r.done)
	senderCtx, cancelSender := context.WithCancel(ctx)
	requests := make(chan telemetryTransmission, 1)
	results := make(chan telemetryTransmissionResult, 1)
	senderDone := make(chan struct{})
	go func() {
		defer close(senderDone)
		for {
			select {
			case <-senderCtx.Done():
				return
			case request := <-requests:
				if senderCtx.Err() != nil {
					return
				}
				// Queueing and previous ACKs count against the same round deadline.
				started := request.send.attempt.Started
				if round := request.send.round; round != nil {
					started = round.started
				}
				attempt, stop := context.WithTimeout(senderCtx, started.Add(telemetryRoundTimeout).Sub(now()))
				err := transmit(attempt, request)
				stop()
				select {
				case results <- telemetryTransmissionResult{request.send, err}:
				case <-senderCtx.Done():
					return
				}
			}
		}
	}()
	defer func() {
		cancelSender()
		s.workers.cancel()
		shutdown, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		select {
		case <-senderDone:
		case <-shutdown.Done():
			r.err = errors.Join(r.err, fmt.Errorf("telemetry sender shutdown: %w", shutdown.Err()))
		}
		workerErr := s.workers.stop(shutdown)
		r.err = errors.Join(r.err, workerErr)
		level := slog.LevelInfo
		if r.err != nil {
			level = slog.LevelError
		}
		logger.Log(context.Background(), level, "Telemetry shutdown", "worker_shutdown_and_final_save_ok", workerErr == nil, "shutdown_ok", r.err == nil)
	}()
	control := func(c telemetryControl) bool {
		if c.generation == "" {
			c.generation = s.lease.generation
		}
		select {
		case r.controls <- c:
			return true
		default:
			r.err = fmt.Errorf("telemetry control consumer stalled")
			return false
		}
	}
	var operational telemetryLogState
	operational.failed[3] = s.trafficError != nil
	var diagnostics telemetryDiagnostics
	diagnostics.Errors[3] = s.trafficError
	publish := func() {
		select {
		case r.diagnostics <- diagnostics:
		default:
			select {
			case <-r.diagnostics:
			default:
			}
			select {
			case r.diagnostics <- diagnostics:
			default:
			}
		}
	}
	publish()
	correlation := ""
	credentialActive := !awaitActivation
	activate := func(event telemetryEvent, at time.Time) error {
		if err := s.reconnected(event.credential.Generation, event.serverGeneration, at); err != nil {
			return err
		}
		credential = event.credential
		credentialActive = true
		awaitActivation = false
		return nil
	}
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		at := now()
		if result := s.advance(at); result != nil {
			if !control(telemetryControl{correlation: correlation, demand: result}) {
				return
			}
		}
		if credentialActive && !awaitActivation {
			if send := s.take(at); send != nil {
				operational.send = at
				// Only take can create active ownership, so this fixed queue is never full.
				select {
				case requests <- telemetryTransmission{send, credential}:
				case <-ctx.Done():
					return
				}
			}
		}
		operational.record(ctx, logger, s, at)
		r.health.Store(operational.snapshot(s))
		next := s.nextWake(at)
		delay := next.Sub(at)
		if delay < 0 {
			delay = 0
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(delay)
		// Leave a request queued while an older snapshot is being collected
		// or paged. Its remaining pages cannot include a newer grant.
		var meterWake <-chan struct{}
		if !s.workers.meterBusy && s.meterNext.IsZero() {
			meterWake = r.meterWake
		}
		select {
		case <-meterWake:
			if s.workers.meterEnabled != nil && s.workers.meterEnabled() {
				s.meterNext = now()
			}
		case <-ctx.Done():
			return
		case <-timer.C:
		case result := <-s.workers.results:
			// Group errors are already represented in observations where possible.
			// A bad local sample is dropped; it never tears down management or tasks.
			diagnostics.Errors[result.kind] = s.collected(result)
			diagnostics.Completed[result.kind]++
			operational.collection(result, diagnostics.Errors[result.kind], now())
			publish()
		case result := <-results:
			code := ""
			if result.err != nil {
				var upload *telemetryUploadError
				if errors.As(result.err, &upload) {
					code = upload.Code
				} else {
					code = "network_error"
				}
			}
			operational.sendFailed = code != ""
			if code == "" {
				operational.accepted = now()
			}
			operational.lastError = code
			if receipt := s.finish(result.send, now(), code); receipt != nil {
				if !control(telemetryControl{correlation: correlation, demand: receipt}) {
					return
				}
			}
		case event := <-r.events:
			at = now()
			switch event.kind {
			case "demand":
				receipt := s.demand(event.demand, at)
				if receipt == nil {
					correlation = event.correlation
				} else if !control(telemetryControl{correlation: event.correlation, demand: receipt}) {
					return
				}
			case "settings":
				result := settings.apply(event.settings)
				if result.State == "applied" {
					if err := s.settings(event.settings, at); err != nil {
						r.err = err
						return
					}
				}
				if !control(telemetryControl{correlation: event.correlation, settings: &result, probe: event.settings.TcpProbe}) {
					return
				}
			case "disconnected":
				s.disconnect(at)
				awaitActivation = false
			case "ready":
				awaitActivation = event.awaitActivation
				result := settings.apply(event.settings)
				if result.State == "applied" {
					if err := s.settings(event.settings, at); err != nil {
						r.err = err
						return
					}
					if !awaitActivation {
						if err := activate(event, at); err != nil {
							r.err = err
							return
						}
					}
				}
				if !control(telemetryControl{generation: event.serverGeneration, correlation: event.correlation, settings: &result, probe: event.settings.TcpProbe}) {
					return
				}
			case "activated":
				if err := activate(event, at); err != nil {
					r.err = err
					return
				}
			case "wake": // injectable-clock tests; no state mutation
			default:
				r.err = fmt.Errorf("unknown local telemetry event")
				return
			}
		}
	}
}
func (r *telemetryRunner) stop(ctx context.Context) error {
	r.cancel()
	select {
	case <-r.done:
		return r.err
	case <-ctx.Done():
		return fmt.Errorf("telemetry runner shutdown: %w", ctx.Err())
	}
}
