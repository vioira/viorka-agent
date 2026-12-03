package v1

import (
	"math"
	"time"
)

const TelemetryHistoryCapability = "node.telemetry.history.v1"

const (
	TelemetryHistorySeconds  = 300
	TelemetryHistoryMaxAge   = 13 * time.Hour
	TelemetryHistoryMaxBatch = 16
)

const (
	TelemetryHistoryPartial uint64 = 1 << iota
	TelemetryHistoryGap
	TelemetryHistoryMixedFilter
)

func (b TelemetryBatch) ObservationCount() int {
	return len(b.Fast) + len(b.Full) + len(b.PublicIp) + len(b.History)
}

// ValidateTelemetryHistory admits sealed, non-overlapping buckets of ordinary
// observations. Billing, live alerts and inventory use their own wire records.
func ValidateTelemetryHistory(points []*TelemetryHistoryBucket, now time.Time) error {
	if len(points) == 0 || len(points) > TelemetryHistoryMaxBatch {
		return ErrTelemetryPayload
	}
	var previous uint64
	for _, p := range points {
		if p == nil || p.Start <= previous || p.Start > math.MaxInt64/1000 || p.Start%TelemetryHistorySeconds != 0 ||
			int64(p.Start) > now.Add(-TelemetryHistorySeconds*time.Second).Unix() ||
			p.FirstSampledAt.IsZero() || p.LastSampledAt.Before(p.FirstSampledAt) ||
			p.LastSampledAt.Before(now.Add(-TelemetryHistoryMaxAge)) || p.LastSampledAt.After(now.Add(300*time.Second)) ||
			p.FirstSampledAt.Unix() < int64(p.Start) || p.LastSampledAt.Unix() >= int64(p.Start)+TelemetryHistorySeconds ||
			p.FastCount > 1024 || p.FullCount > 1024 || p.FastCount+p.FullCount == 0 || p.Quality > 7 || p.Metrics == nil {
			return ErrTelemetryPayload
		}
		previous = p.Start
		m := p.Metrics
		for _, s := range []*TelemetryHistoryStat{m.CPU, m.RamUsed, m.SwapUsed, m.NetInSpeed, m.NetOutSpeed, m.TcpCount, m.UdpCount, m.RamPercent, m.SwapPercent} {
			if !validHistoryStat(s, p.FastCount) {
				return ErrTelemetryPayload
			}
		}
		for _, s := range []*TelemetryHistoryStat{m.ProcessCount, m.Load1, m.Load5, m.Load15, m.DiskReadSpeed, m.DiskWriteSpeed, m.DiskReadIops, m.DiskWriteIops, m.DiskAwait, m.DiskUtil, m.DiskPercent} {
			if !validHistoryStat(s, p.FullCount) {
				return ErrTelemetryPayload
			}
		}
		for _, percent := range []*TelemetryHistoryStat{m.CPU, m.DiskUtil, m.RamPercent, m.SwapPercent, m.DiskPercent} {
			if percent != nil && percent.Max > 100 {
				return ErrTelemetryPayload
			}
		}
		if m.TcpCount != nil && m.TcpCount.Max > 1048576 || m.UdpCount != nil && m.UdpCount.Max > 1048576 ||
			m.ProcessCount != nil && m.ProcessCount.Max > 1048576 {
			return ErrTelemetryPayload
		}
	}
	return nil
}

func validHistoryStat(s *TelemetryHistoryStat, samples uint64) bool {
	return s == nil || s.Count > 0 && s.Count <= samples && s.Min >= 0 && s.Min <= s.Mean && s.Mean <= s.Max && s.Max <= 1e20
}
