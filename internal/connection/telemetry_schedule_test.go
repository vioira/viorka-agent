package connection

import (
	"context"
	"testing"
	"time"

	"github.com/vioira/viorka-agent/internal/state"
	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

func scheduleFixture(t *testing.T, settings v1.TelemetrySettings) (*telemetrySchedule, time.Time) {
	t.Helper()
	batch := windowFixture(t)
	now := batch.Fast[0].SampledAt
	var seq uint64
	noop := func(context.Context, time.Time) (any, error) { return nil, nil }
	sources := telemetrySources{fast: func(_ context.Context, at time.Time) (any, error) {
		seq++
		f := *batch.Fast[0]
		f.Sequence = seq
		f.SampledAt = at
		return &f, nil
	}, full: noop, ip: noop, save: func(context.Context, time.Time, bool) error { return nil }}
	s, err := newTelemetrySchedule(context.Background(), settings, 1, "generation-1", now, sources)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := s.workers.stop(ctx); err != nil {
			t.Error(err)
		}
	})
	return s, now
}
func drainSchedule(t *testing.T, s *telemetrySchedule) {
	t.Helper()
	for {
		busy := false
		for _, v := range s.workers.busy {
			busy = busy || v
		}
		if !busy {
			return
		}
		select {
		case r := <-s.workers.results:
			if err := s.collected(r); err != nil {
				t.Fatal(err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("scheduled work timeout")
		}
	}
}
func TestTelemetryScheduleOrdinaryRealtimeRecovery(t *testing.T) {
	settings := v1.DefaultTelemetrySettings()
	settings.CollectionSeconds = 2
	s, start := scheduleFixture(t, settings)
	for seconds := 0; seconds <= 60; seconds += 2 {
		s.advance(start.Add(time.Duration(seconds) * time.Second))
		drainSchedule(t, s)
	}
	now := start.Add(time.Minute)
	post := s.take(now)
	if post == nil || !post.attempt.baseWSS || len(post.flight.samples) != 31 {
		t.Fatalf("ordinary report window: %+v", post)
	}
	if s.take(now) != nil {
		t.Fatal("parallel send")
	}
	if r := s.demand(leaseDemand(1, true), now.Add(time.Second)); r != nil || s.cadence.realtime {
		t.Fatal("enabled before ordinary report completion")
	}
	s.advance(now.Add(2 * time.Second))
	drainSchedule(t, s)
	if s.window.pending.len() != 1 {
		t.Fatal("sampling stopped during ordinary reporting")
	}
	// The ordinary report owns only 1..31; a new sample collected during the flight
	// must survive its completion and become the first live sample.
	for i, sample := range post.flight.samples {
		if sample.sequence != uint64(i+1) {
			t.Fatal("ordinary report window identity changed", i, sample.sequence)
		}
	}
	result := s.finish(post, now.Add(15*time.Second), "")
	checkLeaseResult(t, result, "applied", "realtime", "")
	s.advance(now.Add(15 * time.Second))
	if s.take(now.Add(15*time.Second)) != nil {
		t.Fatal("WSS sent before new fast completed")
	}
	drainSchedule(t, s)
	live := s.take(now.Add(15 * time.Second))
	if live == nil || live.attempt.baseWSS || len(live.flight.samples) != 2 {
		t.Fatal("pending window not transferred to live")
	}
	if live.flight.samples[0].sequence != 32 || live.flight.samples[1].sequence != 33 {
		t.Fatal("live transfer repeated ordinary cadence history or lost pending sample")
	}
	s.finish(live, now.Add(16*time.Second), "network_error")
	if s.cadence.realtime || !s.resumeBase {
		t.Fatal("WSS failure did not fall back")
	}
	if s.take(now.Add(16*time.Second)) != nil {
		t.Fatal("fallback bypassed R")
	}
	s.advance(now.Add(time.Minute))
	drainSchedule(t, s)
	fallback := s.take(now.Add(time.Minute))
	if fallback == nil || !fallback.attempt.baseWSS || len(fallback.flight.samples) != 3 {
		t.Fatal("fallback lost unconfirmed history")
	}
	if s.finish(live, now.Add(time.Minute), "") != nil || s.active != fallback {
		t.Fatal("late WSS completion stole new flight")
	}
	s.finish(fallback, now.Add(time.Minute+time.Second), "")
	if s.retry.degraded || s.window.pending.len() != 0 {
		t.Fatal("recovery left offline backlog")
	}
	checkLeaseResult(t, s.demand(leaseDemand(1, true), now.Add(time.Minute+time.Second)), "rejected", "http", "lease_expired")
}

func TestTelemetryScheduleForcesTrafficBoundarySamples(t *testing.T) {
	settings := v1.DefaultTelemetrySettings()
	start := time.Date(2027, 2, 27, 23, 59, 50, 0, time.UTC)
	ledger, err := state.NewTrafficLedger("https://panel.test", "node")
	if err != nil {
		t.Fatal(err)
	}
	var samples []time.Time
	noop := func(context.Context, time.Time) (any, error) { return nil, nil }
	sources := telemetrySources{
		dailyLedger: ledger,
		fast: func(_ context.Context, at time.Time) (any, error) {
			samples = append(samples, at)
			return nil, nil
		},
		full: noop,
		ip:   noop,
		save: func(context.Context, time.Time, bool) error { return nil },
	}
	s, err := newTelemetrySchedule(context.Background(), settings, 1, "generation-1", start, sources)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := s.workers.stop(ctx); err != nil {
			t.Error(err)
		}
	})
	s.advance(start)
	drainSchedule(t, s)
	check := func(boundary time.Time) {
		t.Helper()
		if !s.trafficBoundary.Equal(boundary) || !s.nextWake(boundary.Add(-time.Second)).Equal(boundary) {
			t.Fatalf("next traffic boundary = %v, want %v", s.trafficBoundary, boundary)
		}
		n := len(samples)
		s.advance(boundary)
		drainSchedule(t, s)
		s.advance(boundary.Add(time.Millisecond))
		drainSchedule(t, s)
		if len(samples) != n+1 || !samples[n].Equal(boundary) {
			t.Fatalf("boundary samples = %v", samples)
		}
	}
	midnight := start.Add(10 * time.Second)
	check(midnight)
	// The applied schedule resets at 08:01 Shanghai on the last day of
	// February. Neither the ordinary cadence nor local midnight lands there.
	flow := v1.DefaultTrafficSettings()
	flow.Timezone, flow.ResetDay, flow.ResetHour, flow.ResetMinute = "Asia/Shanghai", 30, 8, 1
	settings.Revision++
	settings.Traffic = &flow
	changed := midnight.Add(time.Second)
	if err := s.settings(settings, changed); err != nil {
		t.Fatal(err)
	}
	if !s.nextWake(changed).Equal(changed) {
		t.Fatal("schedule change did not request an immediate traffic reading")
	}
	s.advance(changed)
	drainSchedule(t, s)
	if !samples[len(samples)-1].Equal(changed) {
		t.Fatalf("no reading under the new schedule: %v", samples)
	}
	s.advance(start.Add(time.Minute))
	drainSchedule(t, s)
	check(midnight.Add(time.Minute))
	if !s.trafficBoundary.Equal(midnight.Add(16 * time.Hour)) {
		t.Fatalf("lost next Shanghai midnight: %v", s.trafficBoundary)
	}
}
func TestTelemetryScheduleRenewalDuringFailedSend(t *testing.T) {
	s, at := scheduleFixture(t, v1.DefaultTelemetrySettings())
	checkLeaseResult(t, s.demand(leaseDemand(1, true), at), "applied", "realtime", "")
	s.advance(at)
	drainSchedule(t, s)
	live := s.take(at)
	renewed := at.Add(time.Second)
	if live == nil || live.attempt.baseWSS || s.demand(leaseDemand(2, true), renewed) != nil {
		t.Fatal("renewal did not wait for the live frame")
	}
	result := s.finish(live, renewed, "overloaded")
	checkLeaseResult(t, result, "applied", "degraded", "")
	if result.DemandRevision != 2 || !s.lease.expires.Equal(renewed.Add(90*time.Second)) || s.cadence.realtime {
		t.Fatal("renewal lost or server throttle bypassed")
	}
	retryAt := s.retry.refusedUntil
	retry := s.take(retryAt)
	if retry == nil || !retry.attempt.baseWSS || s.finish(retry, retryAt, "") != nil || !s.cadence.realtime {
		t.Fatal("recovery failed to use the renewed lease")
	}
}

func TestTelemetryScheduleSkipsAcknowledgedWSSTelemetry(t *testing.T) {
	settings := v1.DefaultTelemetrySettings()
	settings.CollectionSeconds = 60
	settings.HttpReportSeconds = 30
	s, start := scheduleFixture(t, settings)
	s.advance(start)
	drainSchedule(t, s)
	followup := start.Add(time.Second)
	if wake := s.nextWake(start); !wake.Equal(followup) {
		t.Fatalf("cold start should wake at %v, got %v", followup, wake)
	}
	s.advance(followup)
	drainSchedule(t, s)
	if s.take(followup) != nil || !s.nextWake(followup).Equal(start.Add(30*time.Second)) {
		t.Fatal("startup sample changed reporting or scheduled another follow-up")
	}
	for _, seconds := range []int{30, 60, 90} {
		now := start.Add(time.Duration(seconds) * time.Second)
		s.advance(now)
		drainSchedule(t, s)
		send := s.take(now)
		if seconds == 90 {
			if send != nil {
				t.Fatal("resent acknowledged observation")
			}
			continue
		}
		if send == nil {
			t.Fatal("missing pending observation")
		}
		samples := send.flight.samples
		if seconds == 30 {
			if len(samples) != 2 || !samples[0].at.Equal(start) || !samples[1].at.Equal(followup) {
				t.Fatalf("first ordinary report should contain both startup observations: %+v", samples)
			}
		} else if len(samples) != 1 || samples[0].sequence != 3 || !samples[0].at.Equal(now) {
			t.Fatal("regular fast cadence changed after startup")
		}
		s.finish(send, now.Add(time.Second), "")
		if !s.nextWake(now.Add(time.Second)).After(now.Add(time.Second)) {
			t.Fatal("timer busy loop")
		}
	}
}

func TestTelemetryStartupFollowupCoalescesWithRealtime(t *testing.T) {
	for _, delay := range []time.Duration{500 * time.Millisecond, time.Second} {
		t.Run(delay.String(), func(t *testing.T) {
			s, start := scheduleFixture(t, v1.DefaultTelemetrySettings())
			s.advance(start)
			drainSchedule(t, s)
			at := start.Add(delay)
			checkLeaseResult(t, s.demand(leaseDemand(1, true), at), "applied", "realtime", "")
			s.advance(at)
			drainSchedule(t, s)
			s.advance(start.Add(time.Second))
			drainSchedule(t, s)
			live := s.take(start.Add(time.Second))
			if live == nil || live.attempt.baseWSS || len(live.flight.samples) != 2 || !live.flight.samples[1].at.Equal(at) {
				t.Fatal("expected exactly one fast sample after the baseline")
			}
			s.finish(live, start.Add(time.Second), "")
			s.disconnect(start.Add(2 * time.Second))
			if err := s.reconnected(2, "generation-2", start.Add(3*time.Second)); err != nil {
				t.Fatal(err)
			}
			s.advance(start.Add(4 * time.Second))
			drainSchedule(t, s)
			if s.window.sequence[0] != 2 || !s.nextWake(start.Add(4*time.Second)).Equal(s.cadence.fast) {
				t.Fatal("ordinary reconnect scheduled another startup sample")
			}
		})
	}
}
func TestTelemetryScheduleCooldownAndGenerationFence(t *testing.T) {
	s, start := scheduleFixture(t, v1.DefaultTelemetrySettings())
	s.advance(start)
	drainSchedule(t, s)
	now := start.Add(time.Minute)
	s.advance(now)
	drainSchedule(t, s)
	send := s.take(now)
	if send == nil {
		t.Fatal("missing send")
	}
	s.finish(send, now, "invalid_response")
	for _, seconds := range []int{90, 120, 150} {
		at := start.Add(time.Duration(seconds) * time.Second)
		s.advance(at)
		drainSchedule(t, s)
		if s.take(at) != nil {
			t.Fatal("cooldown bypass")
		}
	}
	if s.window.pending.len() != 5 {
		t.Fatal("cooldown lost history")
	}
	at := start.Add(180 * time.Second)
	s.advance(at)
	drainSchedule(t, s)
	probe := s.take(at)
	if probe == nil || len(probe.flight.samples) != 6 {
		t.Fatal("half-open must replay ordered history")
	}
	if err := s.reconnected(2, "generation-2", at); err != nil {
		t.Fatal(err)
	}
	if s.take(at) != nil {
		t.Fatal("new generation overlapped old ordinary report")
	}
	s.finish(probe, at, "")
	if s.retry.degraded {
		t.Fatal("reconnect retained degraded state")
	}
	if err := s.reconnected(1, "generation-1", at); err == nil {
		t.Fatal("old credentials accepted")
	}
}

func TestTelemetryScheduleSettingsRephasePendingIntent(t *testing.T) {
	s, start := scheduleFixture(t, v1.DefaultTelemetrySettings())
	s.advance(start)
	drainSchedule(t, s)
	at := start.Add(time.Minute)
	s.advance(at)
	drainSchedule(t, s)
	next := s.cadence.settings
	next.Revision++
	next.HttpReportSeconds = 180
	if err := s.settings(next, at); err != nil {
		t.Fatal(err)
	}
	if s.take(at) != nil || s.baseWanted {
		t.Fatal("old ordinary report intention survived new R phase")
	}
	checkLeaseResult(t, s.demand(leaseDemand(1, true), at), "applied", "realtime", "")
	s.advance(at)
	drainSchedule(t, s)
	next.Revision++
	next.WssReportSeconds = 5
	if err := s.settings(next, at); err != nil {
		t.Fatal(err)
	}
	if s.take(at) != nil || s.liveWanted {
		t.Fatal("old WSS intention survived new W phase")
	}
	s.advance(at.Add(5 * time.Second))
	drainSchedule(t, s)
	send := s.take(at.Add(5 * time.Second))
	if send == nil || send.attempt.baseWSS {
		t.Fatal("new W phase not scheduled")
	}
	s.finish(send, at.Add(5*time.Second), "")
}

func TestTelemetryOrdinaryJitterPreservesWindow(t *testing.T) {
	s, start := scheduleFixture(t, v1.DefaultTelemetrySettings())
	for _, seconds := range []int{0, 30, 60} {
		s.advance(start.Add(time.Duration(seconds) * time.Second))
		drainSchedule(t, s)
	}
	first := s.take(start.Add(time.Minute + 10*time.Millisecond))
	if first == nil {
		t.Fatal("missing first ordinary report")
	}
	s.finish(first, start.Add(time.Minute+15*time.Millisecond), "")
	s.advance(start.Add(90 * time.Second))
	drainSchedule(t, s)
	s.advance(start.Add(120 * time.Second))
	drainSchedule(t, s)
	if s.take(start.Add(120*time.Second)) != nil {
		t.Fatal("bypassed lastBase+R")
	}
	next := start.Add(120*time.Second + 10*time.Millisecond)
	if !s.nextWake(start.Add(120 * time.Second)).Equal(next) {
		t.Fatal("did not schedule rate-limit boundary")
	}
	second := s.take(next)
	if second == nil || len(second.flight.samples) != 2 || second.flight.samples[0].sequence != 4 || second.flight.samples[1].sequence != 5 || s.window.droppedExpired != 0 {
		t.Fatalf("healthy timing jitter discarded observations: send=%+v cooldown_drops=%d", second, s.window.droppedExpired)
	}
	s.finish(second, next.Add(time.Millisecond), "")
}

func TestTelemetryReconnectRestoresCachedGroupsBeforeNextTick(t *testing.T) {
	s, start := scheduleFixture(t, v1.DefaultTelemetrySettings())
	batch := windowFixture(t)
	for _, value := range []any{batch.Fast[0], batch.Full[0], &v1.TelemetryPublicIP{Sequence: 1, SampledAt: start, Ipv4: "8.8.8.8", Errors: []string{"ipv6_unavailable"}}} {
		if err := s.window.add(value); err != nil {
			t.Fatal(err)
		}
	}
	// The previous samples were already sent; only the immutable latest cache remains.
	s.window.release(s.window.take())
	s.disconnect(start)
	at := start.Add(5 * time.Second)
	if err := s.reconnected(2, "restarted-panel", at); err != nil {
		t.Fatal(err)
	}
	send := s.take(at)
	if send == nil || !send.attempt.baseWSS || len(send.flight.samples) != 3 {
		t.Fatal("reconnect did not immediately restore all cached groups")
	}
	for _, sample := range send.flight.samples {
		cached := s.window.latest[sample.kind]
		if sample.sequence != cached.sequence || string(sample.raw) != string(cached.raw) {
			t.Fatal("reconnect changed observation identity or timestamp")
		}
	}
	if s.take(at) != nil {
		t.Fatal("overlapping reconnect send")
	}
	s.finish(send, at, "")
	// A repeated settings/ready acknowledgement on this same connection must not
	// schedule another cached snapshot after the normal retry budget expires.
	if err := s.reconnected(2, "restarted-panel", at.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if s.take(at.Add(time.Minute)) != nil {
		t.Fatal("same connection scheduled another bootstrap")
	}
}

func TestTelemetryReconnectSnapshotRespectsRetryBudget(t *testing.T) {
	for _, code := range []string{"rate_limited", "session_invalid"} {
		t.Run(code, func(t *testing.T) {
			s, start := scheduleFixture(t, v1.DefaultTelemetrySettings())
			if err := s.window.add(windowFixture(t).Fast[0]); err != nil {
				t.Fatal(err)
			}
			s.baseWanted = true
			first := s.take(start)
			if first == nil {
				t.Fatal("missing first upload")
			}
			s.finish(first, start, code)
			s.disconnect(start)
			at := start.Add(5 * time.Second)
			if err := s.reconnected(2, "new-panel", at); err != nil {
				t.Fatal(err)
			}
			if s.take(at) != nil {
				t.Fatal("reconnect bypassed pacing or rejection")
			}
			if code == "session_invalid" {
				if s.take(start.Add(10*time.Minute)) != nil {
					t.Fatal("reconnect bypassed blocked identity")
				}
				return
			}
			eligible := s.retry.earliest(true)
			if s.take(eligible.Add(-time.Nanosecond)) != nil {
				t.Fatal("early retry")
			}
			if s.take(eligible) == nil {
				t.Fatal("snapshot waited for a cadence tick after budget became available")
			}
		})
	}
}

func TestTelemetryReconnectClearsCooldownAndPacing(t *testing.T) {
	for _, generation := range []uint64{1, 2} {
		for _, code := range []string{"", "stale_session", "session_expired", "invalid_batch", "invalid_response"} {
			t.Run(code, func(t *testing.T) {
				s, start := scheduleFixture(t, v1.DefaultTelemetrySettings())
				if err := s.window.add(windowFixture(t).Fast[0]); err != nil {
					t.Fatal(err)
				}
				s.baseWanted = true
				first := s.take(start)
				s.finish(first, start, code)
				s.disconnect(start)
				at := start.Add(time.Second)
				if err := s.reconnected(generation, "new-panel", at); err != nil {
					t.Fatal(err)
				}
				send := s.take(at)
				if send == nil || !send.attempt.baseWSS || len(send.flight.samples) == 0 {
					t.Fatal("reconnect did not upload immediately")
				}
				s.finish(send, at, "")
			})
		}
	}
}

func TestTelemetryReconnectFencesLateCooldown(t *testing.T) {
	s, start := scheduleFixture(t, v1.DefaultTelemetrySettings())
	if err := s.window.add(windowFixture(t).Fast[0]); err != nil {
		t.Fatal(err)
	}
	s.baseWanted = true
	old := s.take(start)
	s.disconnect(start)
	at := start.Add(time.Second)
	if err := s.reconnected(1, "new-panel", at); err != nil {
		t.Fatal(err)
	}
	if s.take(at) != nil {
		t.Fatal("reconnect overlapped old upload")
	}
	s.finish(old, at, "stale_session")
	if s.retry.degraded || !s.retry.baseCooldown.IsZero() || !s.retry.liveCooldown.IsZero() {
		t.Fatal("old response reinstated cooldown")
	}
	if s.take(at) == nil {
		t.Fatal("snapshot did not follow old upload completion")
	}
}

func TestSharedTrafficPagesUseIndependentWSSPacing(t *testing.T) {
	s, at := scheduleFixture(t, v1.DefaultTelemetrySettings())
	f := testUserTrafficPage(at)
	hostDue := at.Add(180 * time.Second)
	s.cadence.full = hostDue
	err := s.collected(telemetryWorkResult{kind: 1, value: userTrafficPage{sample: f, next: at.Add(2 * time.Second)}})
	if err != nil || s.baseWanted || !s.meterNext.Equal(at.Add(2*time.Second)) || !s.cadence.full.Equal(hostDue) {
		t.Fatal("subsequent page deferred", err)
	}
	s.cadence.realtime = true
	s.baseWanted = false
	err = s.collected(telemetryWorkResult{kind: 1, value: userTrafficPage{sample: f}})
	if err != nil || s.liveWanted || s.baseWanted || !s.meterNext.IsZero() || !s.cadence.full.Equal(hostDue) || f.Sequence != 2 {
		t.Fatal("last page changed transport or cadence", err)
	}
}

func testUserTrafficPage(at time.Time) *v1.TelemetryFull {
	return &v1.TelemetryFull{SampledAt: at, Errors: []string{}, UserTrafficOnly: true, UserTraffic: []*v1.EngineUserTraffic{{
		EngineID: "engine", ServiceID: "service", GrantID: "grant", Version: 1, Generation: "0123456789abcdef0123456789abcdef",
	}}}
}

func TestWebsocketMeterFlushWaitsForAcknowledgment(t *testing.T) {
	s, at := scheduleFixture(t, v1.DefaultTelemetrySettings())
	s.retry.lastBase = at
	s.cadence.fast = at.Add(30 * time.Second)
	s.cadence.full = at.Add(60 * time.Second)
	s.ip = s.cadence.full
	host := windowFixture(t).Full[0]
	if err := s.window.add(host); err != nil {
		t.Fatal(err)
	}
	if err := s.collected(telemetryWorkResult{kind: 1, value: userTrafficPage{sample: testUserTrafficPage(at), next: at.Add(2 * time.Second)}}); err != nil {
		t.Fatal(err)
	}
	send := s.take(at)
	if send == nil || !send.attempt.meterWSS || len(send.flight.samples) != 2 || send.flight.samples[0].meterOnly ||
		!send.flight.samples[1].meterOnly || !s.retry.lastBase.Equal(at) || s.canCollectMeter() {
		t.Fatal("meter upload did not send the FIFO prefix without using the baseline slot")
	}
	sequence := send.flight.samples[1].sequence
	send.flight.acknowledged = 1
	s.finish(send, at, "network_error")
	after := at.Add(time.Second)
	retryAt := at.Add(2 * time.Second)
	if s.canCollectMeter() || s.take(after) != nil || !s.nextWake(after).Equal(retryAt) {
		t.Fatal("unacknowledged meter page did not apply bounded backpressure")
	}
	send = s.take(retryAt)
	if send == nil || !send.attempt.meterWSS || len(send.flight.samples) != 1 || send.flight.samples[0].sequence != sequence {
		t.Fatal("retry did not preserve the unacknowledged meter observation")
	}
	s.finish(send, retryAt, "")
	if !s.canCollectMeter() {
		t.Fatal("meter worker remained blocked after acknowledgment")
	}
}

func TestUserTrafficCursorReadsOncePerSweep(t *testing.T) {
	var cursor userTrafficCursor
	at := time.Now()
	sequences := 0
	read := func(context.Context) ([]*v1.EngineUserTraffic, bool) {
		sequences++
		rows := make([]*v1.EngineUserTraffic, 193)
		for i := range rows {
			rows[i] = &v1.EngineUserTraffic{Version: uint64(i + 1)}
		}
		return rows, sequences == 1
	}
	for i, expected := range []int{96, 96, 1} {
		requestAt := at.Add(time.Duration(i) * 2 * time.Second)
		page := cursor.next(context.Background(), requestAt, true, read)
		if page.sample == nil || len(page.sample.UserTraffic) != expected || !page.sample.SampledAt.Equal(at) ||
			!page.sample.UserTrafficOnly || !page.next.Equal(requestAt.Add(2*time.Second)) || sequences != 1 {
			t.Fatalf("incorrect page: %+v, reads %d", page, sequences)
		}
	}
	page := cursor.next(context.Background(), at.Add(6*time.Second), true, read)
	if sequences != 2 || page.sample == nil || !page.sample.SampledAt.Equal(at.Add(6*time.Second)) {
		t.Fatalf("counter warm-up did not trigger a fresh sweep: %+v, reads %d", page, sequences)
	}
	disabled := cursor.next(context.Background(), at, false, read)
	if disabled.sample != nil || !disabled.next.IsZero() || len(cursor.remaining) != 0 {
		t.Fatalf("disabled metering retained a page: %+v", disabled)
	}
}
