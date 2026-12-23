package connection

import (
	"context"
	"log/slog"
	"time"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

// Owned by the scheduler. No credentials, identifiers, raw sample content or
// arbitrary error strings are copied into operational logs.
type telemetryLogState struct {
	next            time.Time
	collected       [5]time.Time
	failed          [5]bool
	send, accepted  time.Time
	sendFailed      bool
	capacityWarning bool
	limitedRounds   uint64
	lastError       string
}

func (d *telemetryLogState) collection(result telemetryWorkResult, err error, now time.Time) {
	d.collected[result.kind] = now
	failed := err != nil
	switch sample := result.value.(type) {
	case *v1.TelemetryFast:
		failed = failed || (sample != nil && len(sample.Errors) > 0)
	case *v1.TelemetryFull:
		failed = failed || (sample != nil && len(sample.Errors) > 0)
	case *v1.TelemetryPublicIP:
		// A single-stack host can report a valid public address. Preserve
		// per-family failures in the sample for operators checking dual stack.
		failed = failed || sample == nil || (sample.Ipv4 == "" && sample.Ipv6 == "")
	}
	d.failed[result.kind] = failed
}

// Estimate one ordinary interval from the latest encoded host observations.
// Cold-start, IP, metering and retry traffic may need additional headroom.
func (s *telemetrySchedule) ordinarySize() (estimated, budget int) {
	limit, _ := s.window.limits()
	budget = min(limit, telemetryMaxRoundBatches*telemetrySampleBytes)
	cfg := s.cadence.settings
	if fast := s.window.latest[0]; fast != nil {
		points := (cfg.HttpReportSeconds + cfg.CollectionSeconds - 1) / cfg.CollectionSeconds
		estimated = int(points) * (len(fast.raw) + 1)
	}
	if full := s.window.latest[1]; full != nil {
		estimated += len(full.raw) + 1
	}
	return estimated, budget
}

func (d *telemetryLogState) record(ctx context.Context, logger *slog.Logger, s *telemetrySchedule, now time.Time) {
	if !d.next.IsZero() && now.Before(d.next) {
		return
	}
	d.next = now.Add(time.Minute)
	mode := s.diagnosticMode()
	remaining := func(until time.Time) float64 {
		if until.After(now) {
			return until.Sub(now).Seconds()
		}
		return 0
	}
	inflightCount, inflightBytes := 0, 0
	if s.active != nil {
		inflightCount = len(s.active.flight.samples)
		for _, sample := range s.active.flight.samples {
			inflightBytes += len(sample.raw) + 1
		}
	}
	bufferBytes, bufferSamples := s.window.usage()
	oldest := 0.0
	for i := range s.window.pending.len() {
		oldest = max(oldest, now.Sub(s.window.pending.at(i).at).Seconds())
	}
	cfg := s.cadence.settings
	estimated, budget := s.ordinarySize()
	overBudget := s.limitedRounds != d.limitedRounds || (!s.cadence.realtime && estimated > budget)
	if overBudget && !d.capacityWarning {
		logger.WarnContext(ctx, "普通上报容量不足，请检查上报间隔与采集间隔",
			"estimated_report_bytes", estimated, "report_budget_bytes", budget, "batch_limited_rounds", s.limitedRounds)
	}
	d.limitedRounds = s.limitedRounds
	d.capacityWarning = overBudget
	logger.LogAttrs(ctx, slog.LevelInfo, "Telemetry status",
		slog.Uint64("batch_limited_rounds", s.limitedRounds),
		slog.Int("estimated_report_bytes", estimated), slog.Int("report_budget_bytes", budget),
		slog.Float64("frame_wait_seconds", remaining(s.frameSlots[s.nextSlot])),
		slog.Uint64("acknowledged_batches", s.window.acknowledgedBatches), slog.Uint64("acknowledged_sample_bytes", s.window.acknowledgedBytes),
		slog.String("mode", mode), slog.Uint64("collection_seconds", cfg.CollectionSeconds),
		slog.Uint64("http_report_seconds", cfg.HttpReportSeconds), slog.Uint64("wss_report_seconds", cfg.WssReportSeconds),
		slog.Bool("demand_enabled", s.lease.current.Enabled), slog.Bool("management_connected", s.lease.connected),
		slog.Float64("lease_remaining_seconds", remaining(s.lease.expires)),
		slog.Time("last_fast_completed", d.collected[0]), slog.Time("last_full_completed", d.collected[1]),
		slog.Time("last_ip_completed", d.collected[2]), slog.Time("last_traffic_save_completed", d.collected[3]),
		slog.Bool("fast_error", d.failed[0]), slog.Bool("full_error", d.failed[1]),
		slog.Bool("ip_error", d.failed[2]), slog.Bool("traffic_save_error", d.failed[3]),
		slog.Time("last_tcp_probe_completed", d.collected[4]), slog.Bool("tcp_probe_error", d.failed[4]),
		slog.Time("last_send_started", d.send), slog.Time("last_receipt_accepted", d.accepted), slog.Bool("last_send_error", d.sendFailed),
		slog.Int("pending_samples", s.window.pending.len()), slog.Int("pending_sample_bytes", s.window.pending.bytes),
		slog.Int("inflight_samples", inflightCount), slog.Int("inflight_sample_bytes", inflightBytes),
		slog.Uint64("dropped_limit", s.window.droppedLimit), slog.Uint64("dropped_expired", s.window.droppedExpired),
		slog.Uint64("retry_samples", s.window.retried), slog.Uint64("acknowledged_samples", s.window.acknowledged),
		slog.Uint64("dropped_oversized", s.window.droppedOversized), slog.Uint64("dropped_unsupported", s.window.droppedUnsupported), slog.String("last_send_error_code", d.lastError),
		slog.Int("buffer_bytes", bufferBytes), slog.Int("buffer_samples", bufferSamples), slog.Float64("oldest_pending_seconds", oldest), slog.Uint64("refusals", s.retry.refusals),
		slog.Float64("base_wait_seconds", remaining(s.retry.earliest(true))),
		slog.Float64("realtime_wait_seconds", remaining(s.retry.earliest(false))))
}

func (s *telemetrySchedule) diagnosticMode() string {
	mode := "ordinary"
	switch {
	case s.retry.blocked:
		mode = "blocked"
	case s.retry.unsupported:
		mode = "unsupported"
	case s.retry.degraded:
		mode = "degraded"
	case s.cadence.realtime:
		mode = "realtime"
	}
	return mode
}

// Published by the scheduler. The management writer never waits on collection,
// the telemetry sender, or receipt backoff, and never reads mutable queue data.
type heartbeatDiagnostics struct {
	value            v1.TelemetryDiagnostics
	oldest, nextBase time.Time
}

func (d *telemetryLogState) snapshot(s *telemetrySchedule) *heartbeatDiagnostics {
	stamp := func(t time.Time) *uint64 {
		if t.Unix() <= 0 {
			return nil
		}
		value := uint64(t.Unix())
		return &value
	}
	bytes, count := s.window.usage()
	maxBytes, maxCount := s.window.limits()
	estimated, budget := s.ordinarySize()
	var saved time.Time
	var failed bool
	if s.ledger != nil {
		saved, failed = s.ledger.CheckpointStatus()
	}
	sample := &heartbeatDiagnostics{nextBase: s.retry.earliest(true), value: v1.TelemetryDiagnostics{
		Mode: s.diagnosticMode(), FastAt: stamp(d.collected[0]), FullAt: stamp(d.collected[1]),
		IpAt: stamp(d.collected[2]), TrafficSaveAt: stamp(saved), ProbeAt: stamp(d.collected[4]),
		FastError: d.failed[0], FullError: d.failed[1], IpError: d.failed[2], TrafficSaveError: failed || d.failed[3], ProbeError: d.failed[4],
		SendAt: stamp(d.send), AcceptedAt: stamp(d.accepted), SendError: d.lastError,
		PendingSamples: uint64(s.window.pending.len()), PendingBytes: uint64(s.window.pending.bytes),
		DroppedLimit: s.window.droppedLimit, DroppedExpired: s.window.droppedExpired, DroppedOversized: s.window.droppedOversized,
		DroppedUnsupported: s.window.droppedUnsupported, RetryBatches: s.window.retryBatches, RetrySamples: s.window.retried, AcknowledgedSamples: s.window.acknowledged,
		BufferBytes: uint64(bytes), BufferSamples: uint64(count), BufferLimitBytes: uint64(maxBytes), BufferLimitSamples: uint64(maxCount),
		EstimatedReportBytes: uint64(estimated), ReportBudgetBytes: uint64(budget), LimitedRounds: s.limitedRounds, Refusals: s.retry.refusals,
	}}
	if s.active != nil {
		sample.value.InflightSamples = uint64(len(s.active.flight.samples))
	}
	for i := range s.window.pending.len() {
		at := s.window.pending.at(i).at
		if sample.oldest.IsZero() || at.Before(sample.oldest) {
			sample.oldest = at
		}
	}
	return sample
}

func (d *heartbeatDiagnostics) report(now time.Time) *v1.TelemetryDiagnostics {
	if d == nil {
		return nil
	}
	value := d.value
	if !d.oldest.IsZero() && now.After(d.oldest) {
		value.OldestPendingSeconds = uint64(now.Sub(d.oldest) / time.Second)
	}
	if d.nextBase.After(now) {
		value.BaseWaitSeconds = uint64((d.nextBase.Sub(now) + time.Second - 1) / time.Second)
	}
	return &value
}
