package connection

import (
	"context"
	"fmt"
	"time"

	"github.com/vioira/viorka-agent/internal/state"
	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

const (
	telemetryRoundTimeout    = 15 * time.Second
	telemetryFramesPerMinute = 90 // reserve 30 management messages for control
	// At the shortest R, leave room for two history batches and up to
	// 30 independently paced meter pages in the same minute.
	telemetryMaxRoundBatches = (telemetryFramesPerMinute-30)/2 - 1
)

// When bytes force a split, each adjacent pair of batches exceeds one
// batch's capacity. Allow two batches per full payload plus one tail, with
// a floor for count-limited groups and a hard cap for control responsiveness.
func telemetryRoundLimit(queuedBytes int) int {
	return min(telemetryMaxRoundBatches, max(8, 2*(queuedBytes/telemetrySampleBytes)+1))
}

// One ordinary reporting deadline can drain several small flights, but only
// one is detached from the queue at a time. History has one final, separate slot.
type telemetryRound struct {
	through           [3]uint64
	started           time.Time
	rawBatches, limit int
	delivery          telemetryFrameDelivery // only accessed by the sending worker
}

func (r *telemetryRound) rawPending(w *telemetryWindow) bool {
	if w.pending.len() == 0 {
		return false
	}
	head := w.pending.at(0)
	return head.sequence <= r.through[head.kind]
}

func (r *telemetryRound) canContinue(w *telemetryWindow, now time.Time) bool {
	return now.Before(r.started.Add(telemetryRoundTimeout)) &&
		(r.rawBatches < r.limit && r.rawPending(w) || w.historyReady(r.started))
}

func (r *telemetryRound) take(w *telemetryWindow) *telemetryFlight {
	if r.rawBatches < r.limit {
		if f := w.takeThrough(r.through); f != nil {
			r.rawBatches++
			return f
		}
	}
	return w.takeHistory(r.started)
}

type telemetrySend struct {
	attempt        telemetryAttempt
	flight         *telemetryFlight
	round          *telemetryRound
	demandRevision uint64
}

// telemetrySchedule is the single owner of cadence, pending samples, leases,
// and send ownership. The management writer executes the returned send. Sampling
// and WSS receipts do not block this scheduler.
type telemetrySchedule struct {
	ledger                             *state.TrafficLedger
	trafficError                       error
	cadence                            *telemetryCadence
	retry                              *telemetryRetry
	lease                              *telemetryLease
	workers                            *telemetryWorkers
	window                             telemetryWindow
	features                           func() telemetryFeatures
	setPeerDiagnostics                 func(bool)
	active                             *telemetrySend
	round                              *telemetryRound
	limitedRounds                      uint64
	frameSlots                         [telemetryFramesPerMinute]time.Time
	nextSlot                           int
	ip, save                           time.Time
	meterNext                          time.Time
	fullPending                        bool
	awaitingNetworkBaseline            bool
	startupFollowup                    time.Time
	dailyBoundary                      time.Time
	dailyBoundaryPending               bool
	dailyTimezone                      string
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
	s := &telemetrySchedule{
		ledger: sources.dailyLedger, trafficError: sources.trafficError, cadence: cadence, retry: retry, setPeerDiagnostics: sources.setPeerDiagnostics,
		lease: newTelemetryLease(serverGeneration), workers: startTelemetryWorkers(ctx, sources),
		ip: now, save: now.Add(time.Minute), awaitingNetworkBaseline: true,
	}
	s.resetDailyBoundary(settings, now)
	return s, nil
}

func (s *telemetrySchedule) resetDailyBoundary(settings v1.TelemetrySettings, now time.Time) {
	previousBoundary := s.dailyBoundary
	pending := s.dailyBoundaryPending
	s.dailyBoundary = time.Time{}
	s.dailyBoundaryPending = false
	s.dailyTimezone = ""
	if s.ledger == nil {
		return
	}
	traffic := settings.TrafficSettings()
	boundary, err := state.NextDailyBoundary(now, traffic.Timezone)
	if err != nil {
		return
	}
	s.dailyTimezone = traffic.Timezone
	s.dailyBoundary = boundary
	// A settings update can wake the owner just after the old boundary. Keep
	// that due sample instead of silently replacing it with tomorrow's deadline.
	if pending || !previousBoundary.IsZero() && !now.Before(previousBoundary) {
		s.dailyBoundaryPending = true
	}
}

func (s *telemetrySchedule) advanceDailyBoundary(now time.Time) {
	if s.dailyBoundary.IsZero() || now.Before(s.dailyBoundary) {
		return
	}
	s.dailyBoundaryPending = true
	boundary, err := state.NextDailyBoundary(now.Add(time.Nanosecond), s.dailyTimezone)
	if err != nil {
		s.dailyBoundary = time.Time{}
		return
	}
	s.dailyBoundary = boundary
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
		s.round = nil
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
	s.advanceDailyBoundary(now)
	due := s.cadence.due(now)
	followupDue := !s.startupFollowup.IsZero() && !now.Before(s.startupFollowup)
	if due.Fast || followupDue || s.dailyBoundaryPending {
		if s.workers.submit(0, now) {
			s.dailyBoundaryPending = false
			if followupDue {
				s.startupFollowup = time.Time{}
			}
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
	if s.active != nil || !s.lease.connected || s.lease.pending {
		return nil
	}
	base := !s.cadence.realtime
	normal := base && (s.baseWanted || s.resumeBase) || !base && s.liveWanted && !s.workers.busy[0]
	meter := s.window.pending.meterPages != 0
	if (!normal && !meter && s.round == nil) || now.Before(s.frameSlots[s.nextSlot]) {
		return nil
	}
	s.window.expire(now)
	if s.features != nil {
		s.window.discardUnsupported(s.features())
	}
	if s.round != nil && (!base || !s.round.canContinue(&s.window, now)) {
		s.round = nil
	}
	if s.window.pending.len() == 0 && (!s.window.restoreLatest || s.window.latest == [3]*telemetrySample{}) && !s.window.historyReady(now) {
		return nil
	}
	var attempt telemetryAttempt
	var ok bool
	continuing := s.round != nil
	if continuing {
		attempt, ok = s.retry.continueBase(now)
	} else if normal {
		attempt, ok = s.retry.begin(now, base)
	}
	if !ok && !continuing && s.window.pending.meterPages != 0 {
		attempt, ok = s.retry.beginMeter(now)
	}
	if !ok {
		return nil
	}
	var flight *telemetryFlight
	switch {
	case attempt.meterWSS:
		flight = s.window.take()
	case !base:
		// Realtime keeps its independent W cadence and history fairness.
		flight = s.window.takeWithHistory(now)
	default:
		if s.round == nil {
			s.round = &telemetryRound{
				through: s.window.sequence, started: now,
				limit: telemetryRoundLimit(s.window.pending.bytes),
			}
		}
		flight = s.round.take(&s.window)
	}
	if flight == nil {
		s.round = nil
		s.retry.active = nil
		return nil
	}
	// Each window fits one frame including its reserved metadata. Share the
	// rolling budget across ordinary, realtime, history and metering traffic.
	s.frameSlots[s.nextSlot] = now.Add(time.Minute)
	s.nextSlot = (s.nextSlot + 1) % len(s.frameSlots)
	s.active = &telemetrySend{attempt: attempt, flight: flight, round: s.round, demandRevision: s.lease.current.DemandRevision}
	if attempt.meterWSS || continuing {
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
	history := send.flight.historical()
	s.window.complete(send.flight, code == "")
	s.window.expire(now)
	s.active = nil
	owned := s.retry.finish(send.attempt, now, code)
	if !owned || code != "" || history || s.lease.pending {
		s.round = nil
	} else if s.round != nil && s.round.rawBatches == s.round.limit && s.round.rawPending(&s.window) {
		s.limitedRounds++
	}
	if owned && code != "" && !send.attempt.baseWSS && !send.attempt.meterWSS {
		// Reconnect fences attempts across sessions. Within this session only
		// invalidate the lease that sent the frame; settle newer intent below.
		if send.demandRevision == s.lease.current.DemandRevision {
			s.lease.realtime = false
			s.lease.expires = time.Time{}
		}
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
	s.round = nil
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
		s.round = nil
		s.baseWanted = false
	}
	if next.WssReportSeconds != old.WssReportSeconds && s.cadence.realtime {
		s.liveWanted = false
	}
	s.resetDailyBoundary(next, now)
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
	if s.dailyBoundaryPending {
		if !s.workers.busy[0] {
			add(now)
		}
	} else {
		add(s.dailyBoundary)
	}
	add(s.ip)
	add(s.save)
	if (s.lease.realtime || s.lease.pending) && s.lease.current.Enabled {
		add(s.lease.expires)
	}
	if s.active == nil && !s.retry.blocked && !s.retry.unsupported && !s.lease.pending && s.lease.connected {
		if at := s.frameSlots[s.nextSlot]; at.After(now) && (s.round != nil || s.liveWanted || s.baseWanted || s.resumeBase || s.window.pending.meterPages != 0) {
			add(at)
		}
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
		s.round = nil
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
