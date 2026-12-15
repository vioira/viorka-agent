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
	rss := uint64(1234)
	b.Full[0].Resources = &v1.TelemetryResources{AgentRssBytes: &rss}
	meter := testUserTrafficPage(f.SampledAt)
	meter.Sequence = b.Full[0].Sequence + 1
	var window telemetryWindow
	for _, v := range []any{f, &withoutUptime, b.Full[0], ip, meter} {
		if err := window.add(v); err != nil {
			t.Fatal(err)
		}
	}
	window.discardUnsupported(0)
	size := 0
	for i := range window.pending.len() {
		size += len(window.pending.at(i).raw) + 1
	}
	if window.pending.hasUnsupported(0) || window.pending.bytes != size || window.pending.meterPages != 0 || window.droppedUnsupported != 1 {
		t.Fatal("queue retained unsupported features or incorrect accounting")
	}
	flight := window.take()
	if flight == nil || len(flight.samples) != 4 || flight.bytes != size {
		t.Fatal("lost base observations")
	}
	raw, err := encodeTelemetryWindow(flight.samples, b.NodeID, b.RunID, "batch")
	if err != nil {
		t.Fatal(err)
	}
	batch, err := v1.DecodeTelemetryBatch(raw, b.NodeID, time.Now(), 60, false)
	if err != nil || len(batch.Fast) != 2 || batch.Fast[0].Sequence != f.Sequence || len(batch.Full) != 1 || len(batch.PublicIp) != 1 {
		t.Fatal("compatible observations changed", err)
	}
	if !slices.Contains(batch.Fast[1].Errors, "uptime_unavailable") || batch.Full[0].Resources != nil || batch.PublicIp[0].Uptime != nil {
		t.Fatal("incompatible extensions replayed")
	}
}

func TestReviewDowngrade(t *testing.T) {
	s, at := scheduleFixture(t, v1.DefaultTelemetrySettings())
	b := windowFixture(t)
	fast, full := b.Fast[0], b.Full[0]
	fast.Errors = slices.DeleteFunc(fast.Errors, func(s string) bool { return s == "uptime_unavailable" })
	rss := uint64(1234)
	full.Resources = &v1.TelemetryResources{AgentRssBytes: &rss}
	full.TcpProbes = &v1.TelemetryTCPProbeBatch{SampledAt: at, Targets: []*v1.TelemetryTCPProbe{
		{Target: "example.com:443", Ping: 10}, {Target: "icmp:example.com", Ping: 15},
	}}
	for _, sample := range []any{fast, full} {
		if err := s.window.add(sample); err != nil {
			t.Fatal(err)
		}
	}
	// The cached full and the older fast in the queue need independent rewrites.
	s.window.release(s.window.take())
	for range 2 {
		fast.Sequence++
		fast.SampledAt = fast.SampledAt.Add(time.Second)
		if err := s.window.add(fast); err != nil {
			t.Fatal(err)
		}
	}
	s.disconnect(at.Add(3 * time.Second))
	now := at.Add(4 * time.Second)
	if err := s.reconnected(2, "generation-2", now); err != nil {
		t.Fatal(err)
	}
	s.features = func() telemetryFeatures { return telemetryTCPProbe }
	send := s.take(now)
	if send == nil || len(send.flight.samples) != 3 || s.window.droppedUnsupported != 0 {
		t.Fatal("downgrade dropped compatible observations")
	}
	raw, err := encodeTelemetryWindow(send.flight.samples, b.NodeID, b.RunID, "batch")
	if err != nil {
		t.Fatal(err)
	}
	batch, err := v1.DecodeTelemetryBatch(raw, b.NodeID, now, 60, false)
	if err != nil || len(batch.Fast) != 2 || len(batch.Full) != 1 {
		t.Fatal("invalid replay", err)
	}
	for i, f := range batch.Fast {
		if f.Sequence != uint64(i+2) || !f.SampledAt.Equal(at.Add(time.Duration(i+1)*time.Second)) ||
			!slices.Contains(f.Errors, "uptime_unavailable") || f.Interfaces[0].RXBytes != fast.Interfaces[0].RXBytes {
			t.Fatalf("changed fast observation: %+v", f)
		}
	}
	h := batch.Full[0]
	if h.Resources != nil || h.Sequence != full.Sequence || !h.SampledAt.Equal(at) || h.TcpProbes == nil ||
		len(h.TcpProbes.Targets) != 1 || h.TcpProbes.Targets[0].Target != "example.com:443" {
		t.Fatalf("changed full observation: %+v", h)
	}
	s.finish(send, now, "network_error")
	s.window.discardUnsupported(0)
	if s.window.pending.len() != 3 || s.window.pending.hasUnsupported(0) || s.window.latest[1].features != 0 {
		t.Fatal("retry after losing probe support discarded host data")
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
