package connection

import (
	"context"
	"fmt"
	"time"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

type telemetrySend struct {
	attempt telemetryAttempt
	flight  *telemetryFlight
}

// telemetrySchedule is the single owner of cadence, pending samples, leases,
// and send ownership. The management writer executes the returned send. Sampling
// and WSS receipts do not block this scheduler.
type telemetrySchedule struct {
	trafficError                       error
	cadence                            *telemetryCadence
	retry                              *telemetryRetry
	lease                              *telemetryLease
	workers                            *telemetryWorkers
	window                             telemetryWindow
	features                           func() telemetryFeatures
	setPeerDiagnostics                 func(bool)
	active                             *telemetrySend
	ip, save                           time.Time
	meterNext                          time.Time
	fullPending                        bool
	awaitingNetworkBaseline            bool
	startupFollowup                    time.Time
	baseWanted, liveWanted, resumeBase bool
}

func newTelemetrySchedule(ctx context.Context, settings v1.TelemetrySettings, generation uint64, serverGeneration string, now time.Time, sources telemetrySources) (*telemetrySchedule, error) {
	cadence, err := newTelemetryCadence(settings, now)
	if err != nil {
		return nil, err
	}
	retry, err := newTelemetryRetry(settings.HttpReportSeconds, generation)
	if err != nil {
		return nil, err
	}
	return &telemetrySchedule{
		trafficError: sources.trafficError, cadence: cadence, retry: retry, setPeerDiagnostics: sources.setPeerDiagnostics,
		lease: newTelemetryLease(serverGeneration), workers: startTelemetryWorkers(ctx, sources),
		ip: now, save: now.Add(time.Minute), awaitingNetworkBaseline: true,
	}, nil
}
func (s *telemetrySchedule) mode(now time.Time) {
	realtime := s.lease.realtime && !s.retry.degraded && !s.retry.blocked && !s.retry.unsupported
	was := s.cadence.realtime
	s.cadence.realtimeMode(realtime, now)
	if was != realtime && s.setPeerDiagnostics != nil {
		s.setPeerDiagnostics(realtime)
		if realtime {
			s.fullPending = true
		}
	}
	if was && !realtime {
		s.liveWanted = false
		// Returning to ordinary cadence retains the existing R attempt budget.
		s.baseWanted = true
	}
	if !was && realtime {
		s.baseWanted = false
		s.liveWanted = false
	}
}
func (s *telemetrySchedule) demand(d v1.TelemetryDemand, now time.Time) *v1.TelemetryDemandResult {
	result := s.lease.receive(d, now, s.active != nil)
	s.mode(now)
	if result != nil && result.State == "applied" && d.Enabled && !s.cadence.realtime {
		result.Mode = "degraded"
	}
	return result
}

// WSS-only metering stages one page at a time. The sender first drains any
// older FIFO prefix, and the next page waits until this page is acknowledged
// or abandoned by the bounded window's expiration/capability rules.
func (s *telemetrySchedule) canCollectMeter() bool {
	return s.lease.connected && !s.lease.pending && s.active == nil && s.window.pending.meterPages == 0 &&
		!s.retry.blocked && !s.retry.unsupported
}

// advance runs once at each deadline, never catches up missed ticks. A real
// time.Time retains monotonic clock information for leases and retry budgets.
func (s *telemetrySchedule) advance(now time.Time) *v1.TelemetryDemandResult {
	if s.features != nil {
		s.window.historyEnabled = s.features()&telemetryHistoryReplay != 0
	}
	s.window.expire(now)
	s.lease.expire(now)
	result := s.lease.settle(now, s.active != nil)
	s.mode(now)
	due := s.cadence.due(now)
	followupDue := !s.startupFollowup.IsZero() && !now.Before(s.startupFollowup)
	if due.Fast || followupDue {
		if s.workers.submit(0, now) && followupDue {
			s.startupFollowup = time.Time{}
		}
	}
	if due.Full {
		s.fullPending = true
		if s.meterNext.IsZero() && !s.workers.meterBusy && s.workers.meterEnabled != nil && s.workers.meterEnabled() {
			s.meterNext = now
		}
	}
	if s.fullPending && s.workers.submit(1, now) {
		s.fullPending = false
	}
	if !s.meterNext.IsZero() && !now.Before(s.meterNext) && s.canCollectMeter() && s.workers.submitMeter(now) {
		s.meterNext = time.Time{}
	}
	if !now.Before(s.ip) {
		s.workers.submit(2, now)
		s.ip = now.Add(600 * time.Second)
	}
	if !now.Before(s.save) {
		s.workers.submit(3, now)
		s.save = now.Add(time.Minute)
	}
	if due.Base {
		s.baseWanted = true
	}
	if due.Live {
		s.liveWanted = true
	}
	if result != nil && result.State == "applied" && s.lease.current.Enabled && !s.cadence.realtime {
		result.Mode = "degraded"
	}
	return result
}
func (s *telemetrySchedule) collected(result telemetryWorkResult) error {
	s.workers.complete(result)
	if page, ok := result.value.(userTrafficPage); ok {
		s.meterNext = page.next
		result.value = nil
		if page.sample != nil {
			result.value = page.sample
		}
	}
	if result.value != nil && result.kind < 3 {
		// Both kinds of full observations share one wire watermark. Assign the
		// sequence here so meter pages cannot advance the host collector's
		// disk baseline or cause the next host observation to look like replay.
		if full, ok := result.value.(*v1.TelemetryFull); ok && full != nil {
			full.Sequence = s.window.sequence[1] + 1
		}
		if err := s.window.add(result.value); err != nil {
			return err
		}
		if fast, ok := result.value.(*v1.TelemetryFast); ok && len(fast.Interfaces) > 0 {
			if s.awaitingNetworkBaseline {
				s.awaitingNetworkBaseline = false
				s.startupFollowup = fast.SampledAt.Add(time.Second)
			} else {
				// An earlier scheduled sample (e.g. entering realtime) can supply the second reading.
				s.startupFollowup = time.Time{}
			}
		}
	}
	return result.err
}

// take transfers exactly one bounded window. Realtime waits for the fast
// operation scheduled on this W deadline, so it can send the new observation.
// Ordinary uploads never wait for a slow full/IP worker or force fast collection.
func (s *telemetrySchedule) take(now time.Time) *telemetrySend {
	if s.active != nil || !s.lease.connected {
		return nil
	}
	base := !s.cadence.realtime
	normal := base && (s.baseWanted || s.resumeBase) && !s.lease.pending || !base && s.liveWanted && !s.workers.busy[0]
	meter := !s.lease.pending && s.window.pending.meterPages != 0
	if !normal && !meter {
		return nil
	}
	s.window.expire(now)
	if s.features != nil {
		s.window.discardUnsupported(s.features())
	}
	if s.window.pending.len() == 0 && (!s.window.restoreLatest || s.window.latest == [3]*telemetrySample{}) && !s.window.historyReady(now) {
		return nil
	}
	var attempt telemetryAttempt
	var ok bool
	if normal {
		attempt, ok = s.retry.begin(now, base)
	}
	if !ok && meter && s.window.pending.meterPages != 0 {
		attempt, ok = s.retry.beginMeter(now)
	}
	if !ok {
		return nil
	}
	var flight *telemetryFlight
	if attempt.meterWSS {
		flight = s.window.take()
	} else {
		flight = s.window.takeWithHistory(now)
	}
	if flight == nil {
		s.retry.active = nil
		return nil
	}
	s.active = &telemetrySend{attempt, flight}
	if attempt.meterWSS {
		return s.active
	}
	if base {
		s.baseWanted = false
		s.resumeBase = false
	} else {
		s.liveWanted = false
	}
	return s.active
}
func (s *telemetrySchedule) finish(send *telemetrySend, now time.Time, code string) *v1.TelemetryDemandResult {
	if send == nil || send != s.active {
		return nil
	}
	s.window.complete(send.flight, code == "")
	s.window.expire(now)
	s.active = nil
	owned := s.retry.finish(send.attempt, now, code)
	if owned && code != "" && !send.attempt.baseWSS && !send.attempt.meterWSS {
		// A new demand revision is needed after failed realtime. Duplicate enable
		// cannot resurrect the invalidated lease. The unconfirmed suffix stays queued.
		s.lease.realtime = false
		s.lease.pending = false
		s.lease.expires = time.Time{}
		s.resumeBase = true
	}
	if owned && code != "" && send.attempt.baseWSS {
		s.baseWanted = true
	}
	result := s.lease.settle(now, false)
	s.mode(now)
	if result != nil && result.State == "applied" && s.lease.current.Enabled && !s.cadence.realtime {
		result.Mode = "degraded"
	}
	return result
}

// Disconnect revokes the realtime lease and pauses transmission. Collection
// and bounded buffering continue until the next authenticated connection.
func (s *telemetrySchedule) disconnect(now time.Time) {
	s.lease.disconnect()
	s.mode(now)
}

// settings accepts only an already-persisted revision from telemetrySettings.
func (s *telemetrySchedule) settings(next v1.TelemetrySettings, now time.Time) error {
	old := s.cadence.settings
	if err := s.cadence.change(next, now); err != nil {
		return err
	}
	if next.HttpReportSeconds != old.HttpReportSeconds && !s.cadence.realtime && !s.resumeBase {
		s.baseWanted = false
	}
	if next.WssReportSeconds != old.WssReportSeconds && s.cadence.realtime {
		s.liveWanted = false
	}
	return s.retry.setReport(next.HttpReportSeconds)
}

// nextWake omits already-consumed send intentions while a worker/receipt is
// outstanding. Results and commands wake the owner through their own channels.
func (s *telemetrySchedule) nextWake(now time.Time) time.Time {
	next := time.Time{}
	add := func(at time.Time) {
		if !at.IsZero() && (next.IsZero() || at.Before(next)) {
			next = at
		}
	}
	add(s.cadence.fast)
	if !s.workers.busy[0] {
		add(s.startupFollowup)
	}
	add(s.cadence.full)
	if !s.workers.busy[1] && s.canCollectMeter() {
		add(s.meterNext)
	}
	add(s.cadence.base)
	add(s.cadence.live)
	add(s.ip)
	add(s.save)
	if (s.lease.realtime || s.lease.pending) && s.lease.current.Enabled {
		add(s.lease.expires)
	}
	if s.active == nil && !s.retry.blocked && !s.retry.unsupported && !s.lease.pending && s.lease.connected {
		if s.window.pending.meterPages != 0 {
			if at := s.retry.earliestMeter(); at.After(now) {
				add(at)
			}
		}
		if !s.cadence.realtime && (s.baseWanted || s.resumeBase) {
			at := s.retry.earliest(true)
			// Eligible sends are handled in the same owner iteration. Only future
			// throttles belong in the timer; absence of samples must not busy-loop.
			if at.After(now) {
				add(at)
			}
		}
	}
	return next
}

// reconnected is called only after ready and persisted settings are accepted.
// Local token generation and server WSS generation are distinct identities.
func (s *telemetrySchedule) reconnected(generation uint64, serverGeneration string, now time.Time) error {
	reconnected := generation > s.retry.generation || s.lease.generation != serverGeneration || !s.lease.connected
	if generation < s.retry.generation {
		return fmt.Errorf("stale telemetry credentials")
	}
	if generation > s.retry.generation {
		if err := s.retry.sessionChanged(generation); err != nil {
			return err
		}
	}
	if s.lease.generation != serverGeneration || !s.lease.connected {
		s.lease = newTelemetryLease(serverGeneration)
	}
	s.retry.negotiated(generation)
	if reconnected {
		s.retry.reconnect()
	}
	s.mode(now)
	if reconnected {
		s.window.restoreLatest = true
		s.window.preferHistory = false
		// Restore the Panel's volatile snapshot without waiting for the next
		// cadence tick. take still enforces in-flight ownership and explicit
		// server throttles; cached groups keep their observation identities.
		s.baseWanted = true
	}
	return nil
}
