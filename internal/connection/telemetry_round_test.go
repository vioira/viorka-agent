package connection

import (
	"fmt"
	"testing"
	"time"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

func TestTelemetryRoundKeepsUpWithCollection(t *testing.T) {
	for _, tc := range []struct {
		collect, report uint64
		history         bool
		want            uint64
	}{
		{30, 60, false, 62},
		{1, 60, false, 1801},
		{2, 180, false, 902},
		{1, 180, false, 1801},
		{1, 180, true, 1801},
	} {
		t.Run(fmt.Sprintf("C%d_R%d_history_%t", tc.collect, tc.report, tc.history), func(t *testing.T) {
			settings := v1.DefaultTelemetrySettings()
			settings.CollectionSeconds, settings.HttpReportSeconds = tc.collect, tc.report
			s, start := scheduleFixture(t, settings)
			s.window.historyEnabled = tc.history
			var received uint64
			for sec := uint64(0); sec <= 1800; sec++ {
				now := start.Add(time.Duration(sec) * time.Second)
				s.advance(now)
				drainSchedule(t, s)
				for send := s.take(now); send != nil; send = s.take(now) {
					if sec == 0 || sec%tc.report != 0 || send.flight.bytes > 56<<10 {
						t.Fatalf("unexpected %d-byte batch at %ds", send.flight.bytes, sec)
					}
					for _, sample := range send.flight.samples {
						received++
						if sample.kind != 0 || sample.sequence != received {
							t.Fatalf("at %ds expected fast %d, got kind %d sequence %d", sec, received, sample.kind, sample.sequence)
						}
					}
					s.finish(send, now, "") // Immediate receipt, including for continuations.
				}
				if sec > 0 && sec%tc.report == 0 && s.window.pending.len() != 0 {
					t.Fatalf("%d pending after report at %ds", s.window.pending.len(), sec)
				}
			}
			if received != tc.want || s.window.droppedExpired != 0 || s.window.droppedLimit != 0 {
				t.Fatalf("received %d/%d, expired %d, evicted %d", received, tc.want, s.window.droppedExpired, s.window.droppedLimit)
			}
		})
	}
}

func TestTelemetryRoundRawAndHistoryLimits(t *testing.T) {
	s, now := scheduleFixture(t, v1.DefaultTelemetrySettings())
	s.window.historyEnabled = true
	b := windowFixture(t)
	// Expire unsent samples in 17 distinct, already settled buckets.
	for i := range 17 {
		f := b.Fast[0]
		f.Sequence = uint64(i + 1)
		f.SampledAt = now.Add(-2*time.Hour + time.Duration(i)*5*time.Minute)
		if err := s.window.add(f); err != nil {
			t.Fatal(err)
		}
	}
	// The protocol permits eight full samples per batch. Leave one for the next R.
	for i := range 65 {
		b.Full[0].Sequence = uint64(i + 1)
		if err := s.window.add(b.Full[0]); err != nil {
			t.Fatal(err)
		}
	}
	var full uint64
	for round, want := range []struct{ batches, perBatch, buckets int }{
		{8, 8, 16},
		{1, 1, 1},
	} {
		s.baseWanted = true
		for i := range want.batches {
			send := s.take(now)
			if send == nil || len(send.flight.samples) != want.perBatch {
				t.Fatalf("round %d missing full batch %d", round, i)
			}
			for _, sample := range send.flight.samples {
				full++
				if sample.kind != 1 || sample.sequence != full {
					t.Fatalf("expected full %d, got kind %d sequence %d", full, sample.kind, sample.sequence)
				}
			}
			s.finish(send, now, "")
		}
		history := s.take(now)
		if history == nil || len(history.flight.samples) != want.buckets {
			t.Fatalf("round %d missing independent history batch", round)
		}
		for _, sample := range history.flight.samples {
			if sample.kind != telemetrySampleHistoryKind {
				t.Fatal("mixed raw and historical samples")
			}
		}
		s.finish(history, now, "")
		if s.take(now) != nil || s.limitedRounds != 1 {
			t.Fatal("round exceeded its batch budget or counted the wrong number of limited rounds")
		}
		now = now.Add(time.Minute)
	}
}

func TestTelemetryRoundDefersSamplesCollectedDuringSend(t *testing.T) {
	settings := v1.DefaultTelemetrySettings()
	settings.CollectionSeconds, settings.HttpReportSeconds = 1, 180
	s, start := scheduleFixture(t, settings)
	now := start.Add(180 * time.Second)
	for at := start; !at.After(now); at = at.Add(time.Second) {
		s.advance(at)
		drainSchedule(t, s)
	}
	first := s.take(now)
	if first == nil || s.window.pending.len() == 0 {
		t.Fatal("fixture needs multiple batches")
	}
	now = now.Add(time.Second)
	s.advance(now)
	drainSchedule(t, s)
	s.finish(first, now, "")
	second := s.take(now)
	if second == nil || second.flight.last[0] != 181 {
		t.Fatal("continuation did not stop at the original queue tail")
	}
	s.finish(second, now, "")
	if s.take(now) != nil || s.window.pending.len() != 1 || s.window.pending.at(0).sequence != 182 {
		t.Fatal("newly collected sample did not survive until the next round")
	}
}

func fullRoundFixture(t *testing.T, count int) (*telemetrySchedule, time.Time) {
	t.Helper()
	s, start := scheduleFixture(t, v1.DefaultTelemetrySettings())
	full := windowFixture(t).Full[0]
	for i := 1; i <= count; i++ {
		full.Sequence = uint64(i)
		if err := s.window.add(full); err != nil {
			t.Fatal(err)
		}
	}
	s.baseWanted = true
	return s, start
}

func TestTelemetryRoundFailureKeepsOnlyUnconfirmedTail(t *testing.T) {
	for _, code := range []string{"overloaded", "rate_limited", "network_error", "invalid_response"} {
		t.Run(code, func(t *testing.T) {
			s, start := fullRoundFixture(t, 17)
			first := s.take(start)
			if first == nil || s.take(start) != nil {
				t.Fatal("expected exactly one in-flight batch")
			}
			s.finish(first, start.Add(time.Second), "")
			second := s.take(start.Add(time.Second))
			if second == nil || second.flight.samples[0].sequence != 9 {
				t.Fatal("missing second batch")
			}
			at := start.Add(2 * time.Second)
			s.finish(second, at, code)
			if s.window.acknowledged != 8 || s.window.retried != 8 || s.window.pending.len() != 9 || s.window.pending.at(8).sent {
				t.Fatal("lost unconfirmed samples or marked unsent tail attempted")
			}
			eligible := start.Add(time.Minute)
			switch code {
			case "overloaded", "rate_limited":
				eligible = at.Add(time.Minute)
			case "invalid_response":
				eligible = at.Add(2 * time.Minute)
			}
			if s.take(at) != nil || s.take(eligible.Add(-time.Nanosecond)) != nil {
				t.Fatal("continued during backoff")
			}
			retry := s.take(eligible)
			if retry == nil || retry.flight.samples[0].sequence != 9 || retry.flight.samples[0].at != start {
				t.Fatal("confirmed prefix replayed or retry identity changed")
			}
			s.finish(retry, eligible, "")
			last := s.take(eligible)
			if last == nil || len(last.flight.samples) != 1 || last.flight.samples[0].sequence != 17 {
				t.Fatal("failed round prevented draining the next round")
			}
			s.finish(last, eligible, "")
		})
	}
}

func TestTelemetryRoundDeadlineAndCadence(t *testing.T) {
	s, start := fullRoundFixture(t, 17)
	first := s.take(start)
	// An earlier backoff can delay a round into the next scheduled tick.
	s.baseWanted = true
	s.finish(first, start.Add(12*time.Second), "")
	second := s.take(start.Add(12 * time.Second))
	if second == nil || s.take(start.Add(13*time.Second)) != nil {
		t.Fatal("missing continuation or overlapping send")
	}
	s.finish(second, start.Add(15*time.Second), "")
	if s.take(start.Add(15*time.Second)) != nil || s.window.pending.len() != 1 {
		t.Fatal("second batch extended the round deadline")
	}
	if s.take(start.Add(time.Minute-time.Nanosecond)) != nil || s.take(start.Add(time.Minute)) == nil {
		t.Fatal("continuation consumed a scheduled report or moved the R deadline")
	}
}

func TestTelemetryRoundControlTransitions(t *testing.T) {
	for _, transition := range []string{"realtime", "reconnect", "settings"} {
		t.Run(transition, func(t *testing.T) {
			s, now := fullRoundFixture(t, 9)
			first := s.take(now)
			switch transition {
			case "realtime":
				if s.demand(leaseDemand(1, true), now) != nil {
					t.Fatal("demand applied before receipt")
				}
				checkLeaseResult(t, s.finish(first, now, ""), "applied", "realtime", "")
			case "reconnect":
				s.disconnect(now)
				if err := s.reconnected(1, "generation-2", now); err != nil {
					t.Fatal(err)
				}
				s.finish(first, now, "")
				next := s.take(now)
				if next == nil || next.round == first.round || next.flight.samples[0].sequence != 9 {
					t.Fatal("reconnect failed to start a fresh round with the pending tail")
				}
				s.finish(next, now, "")
			case "settings":
				settings := s.cadence.settings
				settings.Revision++
				settings.HttpReportSeconds = 180
				if err := s.settings(settings, now); err != nil {
					t.Fatal(err)
				}
				s.finish(first, now, "")
			}
			if s.take(now) != nil {
				t.Fatal("old round continued after control transition")
			}
		})
	}
}

func TestTelemetryRoundRespectsSharedRollingBudget(t *testing.T) {
	s, start := fullRoundFixture(t, 9)
	// Leave one credit now. The next credit expires five seconds into the round.
	for i := 0; i < len(s.frameSlots)-1; i++ {
		s.frameSlots[i] = start.Add(time.Duration(5+i/2) * time.Second)
	}
	s.nextSlot = len(s.frameSlots) - 1
	s.advance(start)
	drainSchedule(t, s)
	first := s.take(start)
	if first == nil {
		t.Fatal("unused frame credit")
	}
	s.finish(first, start, "")
	at := start.Add(2 * time.Second)
	s.advance(at)
	drainSchedule(t, s)
	ready := start.Add(5 * time.Second)
	if s.take(at) != nil || !s.nextWake(at).Equal(ready) || s.window.pending.at(0).sent {
		t.Fatal("budget did not defer the unsent tail until the next credit")
	}
	second := s.take(ready)
	if second == nil || second.flight.samples[0].sequence != 9 {
		t.Fatal("lost continuation when the budget recovered")
	}
	s.finish(second, ready, "")
}

func TestTelemetryRoundScalesWithQueuedBytes(t *testing.T) {
	cfg := v1.DefaultTelemetrySettings()
	cfg.CollectionSeconds, cfg.HttpReportSeconds = 1, 180
	s, start := scheduleFixture(t, cfg)
	s.window.maxBytes = 1 << 20
	fast := windowFixture(t).Fast[0]
	for i := 1; i < 32; i++ {
		nic := *fast.Interfaces[0]
		nic.Name = fmt.Sprintf("eth%d", i)
		nic.Ifindex += uint64(i)
		fast.Interfaces = append(fast.Interfaces, &nic)
	}
	for i := range 180 {
		fast.Sequence = uint64(i + 1)
		fast.SampledAt = start.Add(time.Duration(i) * time.Second)
		if err := s.window.add(fast); err != nil {
			t.Fatal(err)
		}
	}
	now := start.Add(180 * time.Second)
	s.baseWanted = true
	batches := 0
	for send := s.take(now); send != nil; send = s.take(now) {
		batches++
		s.finish(send, now, "")
	}
	if batches <= 8 || batches > 29 || s.window.acknowledged != 180 || s.window.pending.len() != 0 || s.limitedRounds != 0 {
		t.Fatalf("large round: batches=%d acknowledged=%d pending=%d", batches, s.window.acknowledged, s.window.pending.len())
	}
	if telemetryRoundLimit(1<<20) != 29 {
		t.Fatal("large bursts must leave credit for history, metering and control")
	}
}
