package connection

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

func TestTelemetryRunnerOrdinaryWSSThenRealtime(t *testing.T) {
	fixture := uploadFixture(t)
	start := time.Now().UTC()
	var nanos atomic.Int64
	nanos.Store(start.UnixNano())
	now := func() time.Time { return time.Unix(0, nanos.Load()) }
	received := make(chan v1.TelemetryBatch, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	client := &Client{}
	credential, err := client.sessions.Get(context.Background(), "runner-test", func(context.Context) (sessionCredential, error) {
		return sessionCredential{Token: strings.Repeat("a", 64), ExpiresAt: time.Now().Add(15 * time.Minute)}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	settings := v1.DefaultTelemetrySettings()
	settings.CollectionSeconds = 60
	settings.HttpReportSeconds = 30
	var sequence uint64
	noop := func(context.Context, time.Time) (any, error) { return nil, nil }
	sources := telemetrySources{fast: func(_ context.Context, at time.Time) (any, error) {
		sequence++
		f := *fixture.Fast[0]
		f.Sequence = sequence
		f.SampledAt = at
		return &f, nil
	}, full: noop, ip: noop, save: func(context.Context, time.Time, bool) error { return nil }}
	schedule, err := newTelemetrySchedule(context.Background(), settings, credential.Generation, "generation-1", start, sources)
	if err != nil {
		t.Fatal(err)
	}
	frames := make(chan v1.TelemetryBatch, 1)
	var sent int
	deliver := func(ctx context.Context, raw []byte, id string, count uint64, _ []*v1.TelemetryDailyTraffic) error {
		var envelope v1.Envelope
		if err := json.Unmarshal(raw, &envelope); err != nil {
			return err
		}
		batch, err := v1.DecodeTelemetryBatch(envelope.Payload, fixture.NodeID, time.Now(), 30, false)
		if err != nil {
			return err
		}
		if batch.BatchID != id || uint64(len(batch.Fast)+len(batch.Full)+len(batch.PublicIp)) != count {
			t.Error("frame correlation")
		}
		sent++
		if sent == 1 {
			select {
			case received <- batch:
			case <-ctx.Done():
				return ctx.Err()
			}
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		select {
		case frames <- batch:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	transport := client.telemetryTransport(fixture.NodeID, fixture.RunID, func() telemetryFrameDelivery { return deliver })
	saved := &telemetrySettings{current: &settings, write: func(string, any) error { return nil }}
	runner := startTelemetryRunner(context.Background(), schedule, credential, saved, transport, now, false)
	defer func() {
		unblock()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := runner.stop(ctx); err != nil {
			t.Error(err)
		}
	}()
	waitFast := func(count uint64) {
		t.Helper()
		timeout := time.After(2 * time.Second)
		for {
			select {
			case d := <-runner.diagnostics:
				if d.Completed[0] >= count {
					return
				}
			case <-timeout:
				t.Fatalf("timeout waiting for fast sample %d", count)
			}
		}
	}
	waitFast(1)
	nanos.Store(start.Add(time.Second).UnixNano())
	runner.events <- telemetryEvent{kind: "wake"}
	waitFast(2)
	nanos.Store(start.Add(30 * time.Second).UnixNano())
	runner.events <- telemetryEvent{kind: "wake"}
	select {
	case batch := <-received:
		if len(batch.Fast) != 2 || batch.Fast[0].Sequence != 1 || batch.Fast[1].Sequence != 2 || batch.Fast[1].SampledAt.Sub(batch.Fast[0].SampledAt) != time.Second {
			t.Fatal("first ordinary report did not carry both startup samples")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ordinary WSS frame timeout")
	}
	runner.events <- telemetryEvent{kind: "demand", correlation: "enable", demand: leaseDemand(1, true)}
	changed := settings
	changed.Revision++
	runner.events <- telemetryEvent{kind: "settings", correlation: "settings", settings: changed}
	select {
	case c := <-runner.controls:
		if c.settings == nil || c.settings.State != "applied" {
			t.Fatal("enable acknowledged before the receipt")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("control blocked behind the WSS receipt")
	}
	select {
	case <-frames:
		t.Fatal("WSS before ordinary report completion")
	default:
	}
	unblock()
	select {
	case c := <-runner.controls:
		if c.correlation != "enable" {
			t.Fatal("wrong demand correlation")
		}
		checkLeaseResult(t, c.demand, "applied", "realtime", "")
	case <-time.After(2 * time.Second):
		t.Fatal("missing mode receipt")
	}
	select {
	case batch := <-frames:
		if len(batch.Fast) != 1 || batch.Fast[0].Sequence != 3 {
			t.Fatal("live sent old snapshot instead of completed fast")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("live frame timeout")
	}
}

func TestReviewLeaseFailure(t *testing.T) {
	settings := v1.DefaultTelemetrySettings()
	s, at := scheduleFixture(t, settings)
	entered, release := make(chan struct{}), make(chan struct{})
	transmit := func(ctx context.Context, request telemetryTransmission) error {
		if request.send.attempt.baseWSS || request.send.attempt.meterWSS {
			t.Error("expected realtime transmission")
		}
		close(entered)
		select {
		case <-release:
			return &telemetryUploadError{Code: "overloaded"}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	r := startTelemetryRunner(t.Context(), s, sessionCredential{}, &telemetrySettings{current: &settings}, transmit, func() time.Time { return at }, false)
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := r.stop(ctx); err != nil {
			t.Error(err)
		}
	}()
	demand := func(id string, revision uint64, enabled bool) {
		r.events <- telemetryEvent{kind: "demand", correlation: id, demand: leaseDemand(revision, enabled)}
	}
	receipt := func(id string, revision uint64) *v1.TelemetryDemandResult {
		t.Helper()
		select {
		case c := <-r.controls:
			if c.correlation != id || c.generation != "generation-1" || c.demand == nil || c.demand.SessionGeneration != c.generation ||
				c.demand.DemandRevision != revision || c.demand.LeaseID != "lease-1" {
				t.Fatalf("wrong demand correlation: %+v %+v", c, c.demand)
			}
			return c.demand
		case <-time.After(2 * time.Second):
			t.Fatalf("missing receipt for %s", id)
			return nil
		}
	}
	demand("enable", 1, true)
	checkLeaseResult(t, receipt("enable", 1), "applied", "realtime", "")
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("realtime transmission did not start")
	}
	demand("renew", 2, true)
	demand("disable", 3, false)
	// A rejected command proves the scheduler has received the disable and
	// must not replace its correlation while the frame remains in flight.
	demand("stale", 1, true)
	checkLeaseResult(t, receipt("stale", 1), "rejected", "http", "stale_demand")
	close(release)
	checkLeaseResult(t, receipt("disable", 3), "applied", "http", "")
}

func TestGrantMeterWakeCoalescesDuringCollection(t *testing.T) {
	at := time.Now()
	settings := v1.DefaultTelemetrySettings()
	noop := func(context.Context, time.Time) (any, error) { return nil, nil }
	started := make(chan struct{}, 2)
	release := make(chan struct{}, 2)
	sources := telemetrySources{fast: noop, full: noop, ip: noop, save: func(context.Context, time.Time, bool) error { return nil },
		meterEnabled: func() bool { return true },
		meter: func(ctx context.Context, _ time.Time) (any, error) {
			started <- struct{}{}
			select {
			case <-release:
				return userTrafficPage{}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	}
	s, err := newTelemetrySchedule(t.Context(), settings, 1, "session", at, sources)
	if err != nil {
		t.Fatal(err)
	}
	s.cadence.full = at.Add(time.Minute)
	r := startTelemetryRunner(t.Context(), s, sessionCredential{}, &telemetrySettings{current: &settings}, nil, func() time.Time { return at }, false)
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := r.stop(ctx); err != nil {
			t.Error(err)
		}
	}()
	wait := func() {
		t.Helper()
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("meter waited for periodic deadline")
		}
	}
	r.requestMeter()
	wait()
	for range 20 {
		r.requestMeter()
	}
	release <- struct{}{}
	wait()
	if len(r.meterWake) != 0 {
		t.Fatal("burst scheduled more than one follow-up")
	}
	release <- struct{}{}
}
