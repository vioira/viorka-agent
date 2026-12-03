package connection

import (
	"encoding/json"
	"math"
	"slices"
	"time"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

const (
	telemetryHistoryCapacity   = 144 // twelve hours of five-minute buckets
	telemetryHistoryRetention  = 12 * time.Hour
	telemetryHistorySettle     = time.Duration(v1.TelemetryHistorySeconds)*time.Second + telemetryRetention + 15*time.Second
	telemetrySampleHistoryKind = 3
)

type telemetryHistoryBucket struct {
	first, last, lastFast time.Time
	fast, full            uint64
	quality               uint64
	filterRevision        string
	stats                 [20]v1.TelemetryHistoryStat
}

type telemetryHistoryCache struct {
	buckets       map[uint64]*telemetryHistoryBucket
	lastFinalized uint64
}

func (h *telemetryHistoryCache) compact(sample telemetrySample) bool {
	if sample.at.Unix() <= 0 || sample.sent || sample.meterOnly || sample.kind > 1 {
		return false
	}
	start := uint64(sample.at.Truncate(v1.TelemetryHistorySeconds * time.Second).Unix())
	if start <= h.lastFinalized {
		return false
	}
	var fast v1.TelemetryFast
	var full v1.TelemetryFull
	if sample.kind == 0 {
		if json.Unmarshal(sample.raw, &fast) != nil {
			return false
		}
	} else if json.Unmarshal(sample.raw, &full) != nil {
		return false
	}
	b := h.buckets[start]
	if b == nil {
		if len(h.buckets) >= telemetryHistoryCapacity {
			oldest := start
			for at := range h.buckets {
				oldest = min(oldest, at)
			}
			if oldest == start {
				return false
			}
			delete(h.buckets, oldest)
		}
		if h.buckets == nil {
			h.buckets = make(map[uint64]*telemetryHistoryBucket)
		}
		b = &telemetryHistoryBucket{first: sample.at, last: sample.at}
		h.buckets[start] = b
	}
	if sample.at.Before(b.first) {
		b.first = sample.at
	}
	if sample.at.After(b.last) {
		b.last = sample.at
	}
	if sample.kind == 0 && b.fast < 1024 {
		b.addFast(&fast)
	} else if sample.kind == 1 && b.full < 1024 {
		b.addFull(&full)
	} else {
		b.quality |= v1.TelemetryHistoryGap
	}
	return true
}

func (b *telemetryHistoryBucket) add(i int, v float64) {
	if math.IsNaN(v) || v < 0 || v > 1e20 {
		b.quality |= v1.TelemetryHistoryPartial
		return
	}
	s := &b.stats[i]
	if s.Count == 0 {
		*s = v1.TelemetryHistoryStat{Count: 1, Min: v, Max: v, Mean: v}
		return
	}
	s.Count++
	s.Min = min(s.Min, v)
	s.Max = max(s.Max, v)
	s.Mean = min(s.Max, max(s.Min, s.Mean+(v-s.Mean)/float64(s.Count)))
}

func (b *telemetryHistoryBucket) addFast(f *v1.TelemetryFast) {
	b.fast++
	if f.SampledAt.Sub(b.lastFast) > 120*time.Second && !b.lastFast.IsZero() {
		b.quality |= v1.TelemetryHistoryGap
	}
	if f.SampledAt.After(b.lastFast) {
		b.lastFast = f.SampledAt
	}
	if len(f.Errors) != 0 {
		b.quality |= v1.TelemetryHistoryPartial
	}
	if f.CPUPercent != nil {
		b.add(0, *f.CPUPercent)
	}
	for i, value := range []*uint64{f.RamUsed, f.SwapUsed, f.TcpInuse, f.UdpInuse} {
		if value != nil {
			b.add(i+1, float64(*value))
		}
	}
	if f.RamUsed != nil && f.RamTotal != nil && *f.RamTotal > 0 {
		b.add(17, float64(*f.RamUsed)/float64(*f.RamTotal)*100)
	}
	if f.SwapUsed != nil && f.SwapTotal != nil && *f.SwapTotal > 0 {
		b.add(18, float64(*f.SwapUsed)/float64(*f.SwapTotal)*100)
	}
	if b.filterRevision != "" && b.filterRevision != f.FilterRevision {
		b.quality |= v1.TelemetryHistoryMixedFilter
		b.stats[5], b.stats[6] = v1.TelemetryHistoryStat{}, v1.TelemetryHistoryStat{}
	}
	b.filterRevision = f.FilterRevision
	if b.quality&v1.TelemetryHistoryMixedFilter != 0 || len(f.Interfaces) == 0 {
		return
	}
	var in, out float64
	for _, nic := range f.Interfaces {
		if nic.RXBytesPerSecond == nil || nic.TXBytesPerSecond == nil || slices.Contains(nic.Quality, "partial") || slices.Contains(nic.Quality, "unknown") {
			b.quality |= v1.TelemetryHistoryPartial
			return
		}
		in += *nic.RXBytesPerSecond
		out += *nic.TXBytesPerSecond
	}
	b.add(5, in)
	b.add(6, out)
}

func (b *telemetryHistoryBucket) addFull(f *v1.TelemetryFull) {
	b.full++
	if len(f.Errors) != 0 {
		b.quality |= v1.TelemetryHistoryPartial
	}
	if f.Processes != nil {
		b.add(7, float64(*f.Processes))
	}
	for i, value := range []*float64{f.Load1, f.Load5, f.Load15} {
		if value != nil {
			b.add(8+i, *value)
		}
	}
	if f.DiskUsed != nil && f.DiskAvailable != nil {
		used, available := float64(*f.DiskUsed), float64(*f.DiskAvailable)
		if used+available > 0 {
			b.add(19, used/(used+available)*100)
		}
	}
	if d := f.DiskIo; d != nil {
		if len(d.Quality) != 0 {
			b.quality |= v1.TelemetryHistoryPartial
		}
		for i, value := range []*float64{d.ReadBytesPerSecond, d.WriteBytesPerSecond, d.ReadIops, d.WriteIops, d.AwaitMs, d.UtilPercent} {
			if value != nil {
				b.add(11+i, *value)
			}
		}
	}
}

func (b *telemetryHistoryBucket) point(start uint64) *v1.TelemetryHistoryBucket {
	stat := func(i int) *v1.TelemetryHistoryStat {
		if b.stats[i].Count == 0 {
			return nil
		}
		return &b.stats[i]
	}
	quality := b.quality
	if b.first.Unix()-int64(start) >= 120 || int64(start)+v1.TelemetryHistorySeconds-b.last.Unix() > 120 {
		quality |= v1.TelemetryHistoryGap
	}
	return &v1.TelemetryHistoryBucket{Start: start, FirstSampledAt: b.first, LastSampledAt: b.last, FastCount: b.fast, FullCount: b.full, Quality: quality,
		Metrics: &v1.TelemetryHistoryMetrics{
			CPU: stat(0), RamUsed: stat(1), SwapUsed: stat(2), TcpCount: stat(3), UdpCount: stat(4), NetInSpeed: stat(5), NetOutSpeed: stat(6),
			ProcessCount: stat(7), Load1: stat(8), Load5: stat(9), Load15: stat(10), DiskReadSpeed: stat(11), DiskWriteSpeed: stat(12),
			DiskReadIops: stat(13), DiskWriteIops: stat(14), DiskAwait: stat(15), DiskUtil: stat(16),
			RamPercent: stat(17), SwapPercent: stat(18), DiskPercent: stat(19),
		},
	}
}

func (h *telemetryHistoryCache) ready(now time.Time) bool {
	cutoff := now.Add(-telemetryHistorySettle).Unix()
	for start := range h.buckets {
		if int64(start) <= cutoff {
			return true
		}
	}
	return false
}

func (h *telemetryHistoryCache) expire(now time.Time) {
	cutoff := now.Add(-telemetryHistoryRetention).Unix()
	for start := range h.buckets {
		if int64(start)+v1.TelemetryHistorySeconds < cutoff {
			delete(h.buckets, start)
		}
	}
}

func (h *telemetryHistoryCache) take(now time.Time) *telemetryFlight {
	var starts [telemetryHistoryCapacity]uint64
	ready := starts[:0]
	for start := range h.buckets {
		if int64(start) <= now.Add(-telemetryHistorySettle).Unix() {
			ready = append(ready, start)
		}
	}
	slices.Sort(ready)
	f := &telemetryFlight{}
	for _, start := range ready[:min(len(ready), v1.TelemetryHistoryMaxBatch)] {
		point := h.buckets[start].point(start)
		raw, err := json.Marshal(point)
		if err != nil || v1.ValidateTelemetryHistory([]*v1.TelemetryHistoryBucket{point}, now) != nil {
			delete(h.buckets, start)
			continue
		}
		if f.bytes+len(raw)+1 > telemetryBatchBytes-telemetryWindowReserve {
			break
		}
		h.lastFinalized = max(h.lastFinalized, start)
		f.add(telemetrySample{kind: telemetrySampleHistoryKind, sequence: start, at: point.LastSampledAt, raw: raw, features: telemetryHistoryReplay})
	}
	if len(f.samples) == 0 {
		return nil
	}
	return f
}
