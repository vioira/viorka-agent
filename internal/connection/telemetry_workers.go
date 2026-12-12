package connection

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/vioira/viorka-agent/internal/collector"
	"github.com/vioira/viorka-agent/internal/config"
	"github.com/vioira/viorka-agent/internal/network"
	managed "github.com/vioira/viorka-agent/internal/runtime"
	"github.com/vioira/viorka-agent/internal/state"
	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

type telemetryWorkResult struct {
	kind  int
	value any
	err   error
}
type telemetrySources struct {
	dailyLedger        *state.TrafficLedger
	configureProbe     func(*v1.TelemetryTCPProbeSettings)
	validate           func(v1.TelemetryTrafficSettings) error
	configure          func(v1.TelemetryTrafficSettings) error
	calibrate          func(context.Context, string, v1.TrafficCalibration, time.Time) (*v1.TrafficCalibration, error)
	probe              func(context.Context, time.Time) error
	probeChanged       <-chan struct{}
	probeEnabled       func() bool
	meter              func(context.Context, time.Time) (any, error)
	meterEnabled       func() bool
	setPeerDiagnostics func(bool)
	trafficError       error // startup diagnostic; a blocked ledger does not disable other groups
	fast, full, ip     func(context.Context, time.Time) (any, error)
	save               func(context.Context, time.Time, bool) error
}

type userTrafficPage struct {
	sample *v1.TelemetryFull
	next   time.Time
}

// The full worker owns one immutable snapshot and releases each emitted page.
// Subsequent pages retain the original observation time and engine generation.
type userTrafficCursor struct {
	remaining []*v1.EngineUserTraffic
	observed  time.Time
	warmed    bool
}

func (c *userTrafficCursor) next(ctx context.Context, at time.Time, enabled bool, read func(context.Context) ([]*v1.EngineUserTraffic, bool)) userTrafficPage {
	if !enabled || at.Sub(c.observed) > telemetryRetention {
		*c = userTrafficCursor{}
	}
	if !enabled {
		return userTrafficPage{}
	}
	if len(c.remaining) == 0 {
		c.remaining, c.warmed = read(ctx)
		c.observed = at
	}
	var page userTrafficPage
	if len(c.remaining) != 0 {
		n := min(96, len(c.remaining))
		page.sample = &v1.TelemetryFull{
			SampledAt: c.observed.UTC(), Errors: []string{}, UserTrafficOnly: true,
			UserTraffic: slices.Clone(c.remaining[:n]),
		}
		clear(c.remaining[:n])
		c.remaining = c.remaining[n:]
	}
	if len(c.remaining) > 0 || c.warmed {
		page.next = at.Add(2 * time.Second)
	}
	if len(c.remaining) == 0 {
		*c = userTrafficCursor{}
	}
	return page
}

// Production sources are instantiated once per Agent run. Reconnecting or
// changing cadence never reconstructs CPU/network/disk/traffic baselines.
func newTelemetrySources(cfg config.Local, store *state.Store, id state.Identity, logger *slog.Logger, serviceActivity, userTraffic, resources, probeEnabled, slowUptime func() bool, addresses *collector.PublicIPs, probeBudget *network.ProbeBudget) (telemetrySources, error) {
	fast, err := collector.NewTelemetryFast(cfg.NetworkFilter)
	if err != nil {
		return telemetrySources{}, err
	}
	ledger, ledgerErr := state.OpenTrafficLedger(store, id.PanelURL, id.NodeID)
	// Open returns a blocked ledger for unsafe/corrupt state. Keep it attached so
	// fast reports unknown traffic instead of starting a false zero ledger.
	if ledger == nil {
		return telemetrySources{}, fmt.Errorf("open traffic ledger: %w", ledgerErr)
	}
	if cfg.ProbeOnly {
		ledger.EnableProbeCheckpoints()
	}
	fast.SetTrafficLedger(ledger)
	var engines *managed.Managed
	if !cfg.ProbeOnly {
		engines = managed.NewManaged(logger)
	}
	full, ip := collector.NewTelemetryFull(), collector.NewTelemetryPublicIP(addresses)
	probes := collector.NewTCPProbes(cfg.TCPProbe, cfg.DNSFallbackServers, logger).WithBudget(probeBudget)
	var peerDiagnostics atomic.Bool
	sources := telemetrySources{
		configureProbe: func(next *v1.TelemetryTCPProbeSettings) {
			// An explicit engine profile uses local defaults for inherited probes.
			// The Panel's revision and explicit per-node settings retain their meaning.
			if next == nil || cfg.Engine != "" && next.UseGlobal {
				probes.Configure(cfg.TCPProbe)
				return
			}
			local := config.TCPProbe{TimeoutMS: 1000}
			if cfg.TCPProbe != nil {
				local = *cfg.TCPProbe
			}
			local.Targets = next.Targets
			probes.Configure(&local)
		},
		probeChanged: probes.Changes(),
		probeEnabled: probes.HasTargets,
		probe: func(ctx context.Context, at time.Time) error {
			if !probeEnabled() {
				return nil
			}
			_, err := probes.Sample(ctx, at)
			return err
		},
		dailyLedger:  ledger,
		trafficError: ledgerErr,
		configure:    fast.ApplyTraffic,
		validate:     fast.ValidateTraffic,
		calibrate:    ledger.CalibrateWithReceipt,
		fast: func(ctx context.Context, at time.Time) (any, error) {
			v, _, err := fast.SampleWithUptime(ctx, at, !slowUptime())
			return v, err
		},
		full: func(ctx context.Context, at time.Time) (any, error) {
			var snapshot *v1.TelemetryTCPProbeBatch
			if probeEnabled() {
				snapshot = probes.Snapshot(at)
			}
			value, err := full.SampleWithResources(ctx, at, resources())
			if err == nil {
				value.TcpProbes = snapshot

				if engines != nil && serviceActivity() {
					if peerDiagnostics.Load() {
						value.ServiceActivity = engines.ServiceActivity(ctx)
					} else {
						value.ServiceActivity = engines.ServiceCounters(ctx)
					}
				}
			}
			return value, err
		},
		ip: func(ctx context.Context, at time.Time) (any, error) {
			return ip.SampleWithUptime(ctx, at, slowUptime())
		},
		save: ledger.Save,
	}
	if engines != nil {
		var meter userTrafficCursor
		sources.meterEnabled = userTraffic
		sources.setPeerDiagnostics = peerDiagnostics.Store
		sources.meter = func(ctx context.Context, at time.Time) (any, error) {
			return meter.next(ctx, at, userTraffic(), engines.UserTraffic), nil
		}
	}
	return sources, nil
}

// Fixed workers and an independent TCP round worker. The scheduler owns busy
// and must consume complete before submitting the next operation of that kind.
// Slow full/IP/disk persistence cannot queue or block fast sampling.
type telemetryWorkers struct {
	requests     [4]chan telemetrySampleRequest
	results      chan telemetryWorkResult
	busy         [4]bool
	cancel       context.CancelFunc
	done         chan struct{}
	finalErr     error
	stopping     <-chan struct{}
	meterEnabled func() bool
	meterBusy    bool
}

type telemetrySampleRequest struct {
	at    time.Time
	meter bool
}

func startTelemetryWorkers(parent context.Context, s telemetrySources) *telemetryWorkers {
	ctx, cancel := context.WithCancel(parent)
	w := &telemetryWorkers{results: make(chan telemetryWorkResult, 4), cancel: cancel, done: make(chan struct{}), stopping: ctx.Done(), meterEnabled: s.meterEnabled}
	var collectors sync.WaitGroup
	collectors.Add(3)
	if s.probe != nil {
		collectors.Add(1)
		go func() {
			defer collectors.Done()
			timer := time.NewTimer(collector.TCPProbeInterval)
			defer timer.Stop()
			timer.Stop()
			for {
				if s.probeEnabled != nil && !s.probeEnabled() {
					select {
					case <-ctx.Done():
						return
					case <-s.probeChanged:
					}
					continue
				}
				at := time.Now()
				round, stop := context.WithTimeout(ctx, 12*time.Second)
				err := s.probe(round, at)
				stop()
				select {
				case <-ctx.Done():
					return
				case w.results <- telemetryWorkResult{kind: 4, err: err}:
				}
				timer.Reset(time.Until(at.Add(collector.TCPProbeInterval)))
				select {
				case <-ctx.Done():
					return
				case <-timer.C:
				case <-s.probeChanged:
					timer.Stop()
				}
			}
		}()
	}
	functions := []func(context.Context, time.Time) (any, error){s.fast, s.full, s.ip}
	for kind := 0; kind < 4; kind++ {
		w.requests[kind] = make(chan telemetrySampleRequest, 1)
	}
	for kind, fn := range functions {
		go func() {
			defer collectors.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case request := <-w.requests[kind]:
					if ctx.Err() != nil {
						return
					}
					timeout := 5 * time.Second
					sample := fn
					if request.meter {
						timeout = 10 * time.Second
						sample = s.meter
					}
					if kind == 2 {
						timeout = 24 * time.Second
					}
					probe, stop := context.WithTimeout(ctx, timeout)
					value, err := sample(probe, request.at)
					stop()
					select {
					case w.results <- telemetryWorkResult{kind, value, err}:
					case <-ctx.Done():
						return
					}
				}
			}
		}()
	}
	go func() {
		defer close(w.done)
		for {
			select {
			case <-ctx.Done():
				// No final write races a last fast observation. Save has its own bounded
				// context because the sampling context is already canceled.
				collectors.Wait()
				final, stop := context.WithTimeout(context.Background(), 5*time.Second)
				err := s.save(final, time.Now(), true)
				stop()
				w.finalErr = err
				return
			case request := <-w.requests[3]:
				if ctx.Err() != nil {
					continue
				}
				save, stop := context.WithTimeout(ctx, 5*time.Second)
				err := s.save(save, request.at, false)
				stop()
				select {
				case w.results <- telemetryWorkResult{kind: 3, err: err}:
				case <-ctx.Done():
				}
			}
		}
	}()
	return w
}
func (w *telemetryWorkers) submit(kind int, at time.Time) bool {
	return w.submitRequest(kind, telemetrySampleRequest{at: at})
}

func (w *telemetryWorkers) submitMeter(at time.Time) bool {
	return w.submitRequest(1, telemetrySampleRequest{at: at, meter: true})
}

func (w *telemetryWorkers) submitRequest(kind int, request telemetrySampleRequest) bool {
	if kind < 0 || kind >= len(w.requests) || w.busy[kind] || request.at.IsZero() {
		return false
	}
	select {
	case <-w.stopping:
		return false
	default:
	}
	select {
	case w.requests[kind] <- request:
		w.busy[kind] = true
		if kind == 1 {
			w.meterBusy = request.meter
		}
		return true
	default:
		return false
	}
}
func (w *telemetryWorkers) complete(result telemetryWorkResult) {
	if result.kind >= 0 && result.kind < len(w.busy) {
		w.busy[result.kind] = false
		if result.kind == 1 {
			w.meterBusy = false
		}
	}
}

// stop is bounded even on a kernel filesystem call that ignores cancellation.
// A timeout is an explicit shutdown failure, not a successful final save.
func (w *telemetryWorkers) stop(ctx context.Context) error {
	w.cancel()
	select {
	case <-w.done:
		return w.finalErr
	case <-ctx.Done():
		return fmt.Errorf("telemetry worker shutdown: %w", ctx.Err())
	}
}
