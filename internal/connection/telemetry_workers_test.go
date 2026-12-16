package connection

import (
	"bytes"
	"context"
	"errors"
	"github.com/vioira/viorka-agent/internal/collector"
	"github.com/vioira/viorka-agent/internal/config"
	"github.com/vioira/viorka-agent/internal/state"
	v1 "github.com/vioira/viorka-agent/protocol/v1"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestTelemetrySourcesCheckpointCadenceAndShutdown(t *testing.T) {
	for _, tt := range []struct {
		name     string
		probe    bool
		interval uint64
	}{
		{"ordinary", false, 1},
		{"probe", true, 5},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store, err := state.Open(filepath.Join(t.TempDir(), "state"))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			id := state.Identity{PanelURL: "https://panel.test", NodeID: "node"}
			off := func() bool { return false }
			s, err := newTelemetrySources(config.Local{ProbeOnly: tt.probe}, store, id, nil, off, off, off, off, off, collector.NewPublicIPs(), nil)
			if err != nil {
				t.Fatal(err)
			}
			checkDisk := func(want uint64) {
				t.Helper()
				l, err := state.OpenTrafficLedger(store, id.PanelURL, id.NodeID)
				if err != nil {
					t.Fatal(err)
				}
				disk, ok := l.Snapshot()
				if !ok || disk.RX != want {
					t.Fatalf("want durable RX %d, got %d (present %t)", want, disk.RX, ok)
				}
			}
			start := time.Now().UTC().Truncate(24 * time.Hour).Add(-time.Hour)
			ctx := t.Context()
			for minute := uint64(0); minute <= 6; minute++ {
				at := start.Add(time.Duration(minute) * time.Minute)
				counters := []state.TrafficInterface{{Name: "eth0", Ifindex: 2, RX: minute}}
				if _, err = s.dailyLedger.Observe(at, "11111111-1111-4111-8111-111111111111", strings.Repeat("a", 64), counters); err != nil {
					t.Fatal(err)
				}
				if err = s.save(ctx, at, false); err != nil {
					t.Fatal(err)
				}
				checkDisk(minute - minute%tt.interval)
			}
			workers := startTelemetryWorkers(ctx, s)
			stop, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			if err = workers.stop(stop); err != nil {
				t.Fatal(err)
			}
			checkDisk(6)
		})
	}
}

func receiveWork(t *testing.T, w *telemetryWorkers) telemetryWorkResult {
	t.Helper()
	select {
	case r := <-w.results:
		w.complete(r)
		return r
	case <-time.After(2 * time.Second):
		t.Fatal("worker result timeout")
		return telemetryWorkResult{}
	}
}
func TestTelemetryWorkersIsolationAndFinalSave(t *testing.T) {
	b := windowFixture(t)
	started := make(chan int, 3)
	var sequence uint64
	var canceled atomic.Int32
	var final atomic.Int32
	blocked := func(kind int) func(context.Context, time.Time) (any, error) {
		return func(ctx context.Context, _ time.Time) (any, error) {
			started <- kind
			<-ctx.Done()
			canceled.Add(1)
			return nil, ctx.Err()
		}
	}
	sources := telemetrySources{
		fast: func(context.Context, time.Time) (any, error) {
			sequence++
			s := *b.Fast[0]
			s.Sequence = sequence
			return &s, nil
		}, full: blocked(1), ip: blocked(2),
		save: func(ctx context.Context, _ time.Time, force bool) error {
			if force {
				if canceled.Load() != 3 {
					return errors.New("final save before collector completion")
				}
				final.Add(1)
				return nil
			}
			started <- 3
			<-ctx.Done()
			canceled.Add(1)
			return ctx.Err()
		},
	}
	w := startTelemetryWorkers(context.Background(), sources)
	defer w.cancel()
	now := time.Now()
	for _, kind := range []int{1, 2, 3} {
		if !w.submit(kind, now) {
			t.Fatal("submit")
		}
	}
	for i := 0; i < 3; i++ {
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("worker did not start")
		}
	}
	var window telemetryWindow
	for i := 0; i < 3; i++ {
		if !w.submit(0, now) || w.submit(0, now) {
			t.Fatal("single outstanding operation violated")
		}
		r := receiveWork(t, w)
		if r.kind != 0 || r.err != nil {
			t.Fatalf("fast blocked: %+v", r)
		}
		if err := window.add(r.value); err != nil {
			t.Fatal(err)
		}
	}
	if window.pending.len() != 3 {
		t.Fatal("fast observations lost")
	}
	for _, kind := range []int{1, 2, 3} {
		if w.submit(kind, now) {
			t.Fatal("queued duplicate slow operation")
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := w.stop(ctx); err != nil {
		t.Fatal(err)
	}
	if final.Load() != 1 {
		t.Fatal("final save missing")
	}
	if err := w.stop(ctx); err != nil {
		t.Fatal("repeat stop", err)
	}
	if w.submit(0, now) {
		t.Fatal("accepted after shutdown")
	}
}
func TestTelemetryWorkersShutdownTimeoutIsVisible(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	noop := func(context.Context, time.Time) (any, error) { return nil, nil }
	finalErr := errors.New("disk sync failed")
	w := startTelemetryWorkers(context.Background(), telemetrySources{fast: noop, full: func(context.Context, time.Time) (any, error) { close(entered); <-release; return nil, nil }, ip: noop, save: func(context.Context, time.Time, bool) error { return finalErr }})
	defer func() {
		close(release)
		select {
		case <-w.done:
		case <-time.After(2 * time.Second):
			t.Error("worker did not exit after release")
		}
	}()
	w.submit(1, time.Now())
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("full not started")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := w.stop(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("shutdown falsely succeeded: %v", err)
	}
	// Release occurs in defer; no stuck test goroutine is left behind.
}
func TestTelemetryWorkersFinalSaveFailure(t *testing.T) {
	noop := func(context.Context, time.Time) (any, error) { return nil, nil }
	failure := errors.New("final write failed")
	w := startTelemetryWorkers(context.Background(), telemetrySources{fast: noop, full: noop, ip: noop, save: func(context.Context, time.Time, bool) error { return failure }})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := w.stop(ctx); !errors.Is(err, failure) {
		t.Fatalf("lost final failure: %v", err)
	}
}

func TestTelemetrySourcesPreserveCorruptTraffic(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	store, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	original := []byte("corrupt ledger must be preserved")
	path := filepath.Join(dir, "traffic.dat")
	if err = os.WriteFile(path, original, 0600); err != nil {
		t.Fatal(err)
	}
	sources, err := newTelemetrySources(config.Local{}, store, state.Identity{PanelURL: "https://panel.test", NodeID: "node-test"}, nil, func() bool { return false }, func() bool { return false }, func() bool { return false }, func() bool { return false }, func() bool { return false }, collector.NewPublicIPs(), nil)
	if err != nil {
		t.Fatal("corrupt traffic disabled all collection", err)
	}
	if sources.trafficError == nil {
		t.Fatal("missing startup diagnostic")
	}
	now := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if value, err := sources.fast(ctx, now); value == nil || err != nil {
		t.Fatal("fast group unavailable", err)
	}
	if err = sources.save(ctx, now, true); err == nil {
		t.Fatal("blocked ledger reported save success")
	}
	actual, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(original, actual) {
		t.Fatal("corrupt ledger overwritten")
	}
}

func TestEngineProfileOnlySuppressesInheritedProbeTargets(t *testing.T) {
	store, err := state.Open(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	id := state.Identity{PanelURL: "https://panel.example", NodeID: "node"}
	off := func() bool { return false }
	global := &v1.TelemetryTCPProbeSettings{UseGlobal: true, Targets: []string{"example.com:443"}}
	custom := &v1.TelemetryTCPProbeSettings{Targets: []string{"icmp:example.com"}}
	local := &config.TCPProbe{TimeoutMS: 1000, Targets: []string{"example.org:443"}}
	for _, tt := range []struct {
		name string
		cfg  config.Local
		on   bool
	}{
		{"generic inherits", config.Local{}, true},
		{"probe only inherits", config.Local{ProbeOnly: true}, true},
		{"profile defaults to idle", config.Local{Engine: "realm"}, false},
		{"profile preserves local targets", config.Local{Engine: "realm", TCPProbe: local}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sources, err := newTelemetrySources(tt.cfg, store, id, nil, off, off, off, off, off, collector.NewPublicIPs(), nil)
			if err != nil {
				t.Fatal(err)
			}
			if tt.cfg.ProbeOnly && (sources.meter != nil || sources.meterEnabled != nil || sources.setPeerDiagnostics != nil) {
				t.Fatal("probe-only source initialized engine collectors")
			}
			sources.configureProbe(global)
			if sources.probeEnabled() != tt.on {
				t.Fatal("unexpected inherited probe activation")
			}
			sources.configureProbe(custom)
			if !sources.probeEnabled() {
				t.Fatal("explicit per-node probe was ignored")
			}
			changed := func() bool {
				select {
				case <-sources.probeChanged:
					return true
				default:
					return false
				}
			}
			if !changed() {
				t.Fatal("no notification for new targets")
			}
			updated := *custom
			if tt.cfg.LowResource() {
				updated.Concurrency = 11
			} else {
				updated.LowResourceConcurrency = 5
			}
			sources.configureProbe(&updated)
			if changed() {
				t.Fatal("inactive concurrency setting restarted the round")
			}
			updated.Concurrency, updated.LowResourceConcurrency = 11, 5
			sources.configureProbe(&updated)
			if !changed() {
				t.Fatal("active concurrency setting did not restart the round")
			}
			sources.configureProbe(&v1.TelemetryTCPProbeSettings{Targets: []string{}})
			if sources.probeEnabled() {
				t.Fatal("explicit per-node disable was ignored")
			}
		})
	}
}

func TestTCPWorkerIndependentCadenceAndShutdown(t *testing.T) {
	changes := make(chan struct{}, 1)
	probes := make(chan time.Time, 3)
	fullStarted := make(chan struct{})
	sources := telemetrySources{
		fast: func(context.Context, time.Time) (any, error) { return nil, nil },
		full: func(ctx context.Context, _ time.Time) (any, error) {
			close(fullStarted)
			<-ctx.Done()
			return nil, ctx.Err()
		},
		ip:           func(context.Context, time.Time) (any, error) { return nil, nil },
		save:         func(context.Context, time.Time, bool) error { return nil },
		probeChanged: changes,
		probe:        func(ctx context.Context, at time.Time) error { probes <- at; return nil },
	}
	w := startTelemetryWorkers(context.Background(), sources)
	defer w.cancel()
	w.submit(1, time.Now())
	<-fullStarted
	select {
	case <-probes:
	case <-time.After(time.Second):
		t.Fatal("initial TCP round blocked on full")
	}
	select {
	case <-probes:
		t.Fatal("extra TCP round before interval")
	case <-time.After(30 * time.Millisecond):
	}
	changes <- struct{}{}
	select {
	case <-probes:
	case <-time.After(time.Second):
		t.Fatal("target change did not trigger TCP round")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := w.stop(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestNegotiatedProbeStatus(t *testing.T) {
	local := &config.TCPProbe{Targets: []string{"private.example:443"}, TimeoutMS: 1000}
	for _, tc := range []struct {
		cfg    config.Local
		global bool
		source string
		count  uint64
	}{
		{config.Local{}, true, "global", 2},
		{config.Local{ProbeOnly: true}, true, "global", 2},
		{config.Local{Engine: "realm"}, true, "local", 0},
		{config.Local{Engine: "xray", TCPProbe: local}, true, "local", 1},
		{config.Local{Engine: "sing-box", TCPProbe: local}, false, "node", 2},
	} {
		p := &v1.TelemetryTCPProbeSettings{Targets: []string{"foo.example:80", "bar.example:80"}, UseGlobal: tc.global, Concurrency: 7, LowResourceConcurrency: 3}
		s := telemetryClientSession{client: &Client{cfg: tc.cfg}}
		for _, negotiated := range []bool{false, true} {
			s.reportProbeStatus = negotiated
			r := v1.TelemetrySettingsResult{State: "applied", Revision: 2, AppliedRevision: 2}
			err := s.control(telemetryControl{settings: &r, probe: p}, func(e v1.Envelope) error {
				var result v1.TelemetrySettingsResult
				if v1.ValidateTelemetryJSON(e.Payload, "TelemetrySettingsResult", false) != nil || v1.DecodeTelemetry(e.Payload, &result, false) != nil || result.Validate() != nil || bytes.Contains(e.Payload, []byte("example")) {
					t.Fatalf("invalid status: %s", e.Payload)
				}
				actual := result.ProbeStatus
				if negotiated != (actual != nil) || actual != nil && (actual.Source != tc.source || actual.Count != tc.count) {
					t.Fatalf("unexpected probe status: %s", e.Payload)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if tc.cfg.LowResource() && tc.cfg.ProbeSettings(p).Concurrency != 3 {
				t.Fatal("lost low-resource limit")
			}
		}
	}
}
