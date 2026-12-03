package connection

import (
	"context"
	"slices"
	"testing"
	"time"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

func TestTelemetryReplayRetainsSupportedSamples(t *testing.T) {
	b := uploadFixture(t)
	f := b.Fast[0]
	withoutUptime := *f
	withoutUptime.Sequence++
	withoutUptime.Errors = slices.DeleteFunc(slices.Clone(f.Errors), func(s string) bool { return s == "uptime_unavailable" })
	seconds := 1.25
	ip := &v1.TelemetryPublicIP{
		Sequence: 1, SampledAt: f.SampledAt,
		Errors: []string{"ipv4_unavailable", "ipv6_unavailable"},
		Uptime: &v1.TelemetryUptime{SampledAt: f.SampledAt, Seconds: &seconds},
	}
	var window telemetryWindow
	for _, v := range []any{f, &withoutUptime, b.Full[0], ip} {
		if err := window.add(v); err != nil {
			t.Fatal(err)
		}
	}
	window.discardUnsupported(0)
	flight := window.take()
	if flight == nil || len(flight.samples) != 2 || window.latest[0] != nil || window.latest[2] != nil || window.droppedUnsupported != 2 {
		t.Fatal("unsupported snapshots or replay remained")
	}
	raw, err := encodeTelemetryWindow(flight.samples, b.NodeID, b.RunID, "batch")
	if err != nil {
		t.Fatal(err)
	}
	batch, err := v1.DecodeTelemetryBatch(raw, b.NodeID, time.Now(), 60, false)
	if err != nil || len(batch.Fast) != 1 || batch.Fast[0].Sequence != f.Sequence || len(batch.Full) != 1 || len(batch.PublicIp) != 0 {
		t.Fatal("compatible observations changed", err)
	}
}

func TestSlowWorkerCadenceSurvivesRealtime(t *testing.T) {
	settings := v1.DefaultTelemetrySettings()
	at := time.Now()
	var calls []time.Time
	noop := func(context.Context, time.Time) (any, error) { return nil, nil }
	s, err := newTelemetrySchedule(t.Context(), settings, 1, "generation-1", at, telemetrySources{
		fast: noop, full: noop, ip: func(_ context.Context, tick time.Time) (any, error) { calls = append(calls, tick); return nil, nil },
		save: func(context.Context, time.Time, bool) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := s.workers.stop(ctx); err != nil {
			t.Error(err)
		}
	}()
	s.advance(at)
	drainSchedule(t, s)
	s.demand(leaseDemand(1, true), at.Add(time.Second))
	for _, sec := range []int{2, 4, 8, 60, 91, 300, 599, 600} {
		s.advance(at.Add(time.Duration(sec) * time.Second))
		drainSchedule(t, s)
	}
	if len(calls) != 2 || !calls[0].Equal(at) || !calls[1].Equal(at.Add(10*time.Minute)) {
		t.Fatal(calls)
	}
}
