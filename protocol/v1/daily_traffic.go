package v1

import (
	"math"
	"strconv"
	"time"
)

const DailyTrafficCapability = "node.traffic.daily.v1"
const DailyTrafficReconcileCapability = "node.traffic.daily.reconcile.v1"
const (
	DailyTrafficPartial           uint64 = 1 << iota
	DailyTrafficBoundaryEstimated        // legacy records only; current agents do not generate it
	DailyTrafficMixedFilter
	DailyTrafficHistoryGap
)

func (d TelemetryDailyTraffic) Validate() error {
	if d.DayStart.IsZero() || d.DayStart.Unix() < 0 || !d.DayEnd.After(d.DayStart) || d.DayEnd.Sub(d.DayStart) > 26*time.Hour || d.SampledAt.Before(d.DayStart) || d.SampledAt.After(d.DayEnd) || d.Revision == 0 || d.Revision > math.MaxInt64 || d.Quality > 15 {
		return ErrTelemetryPayload
	}
	for _, value := range []string{d.RXBytes, d.TXBytes} {
		n, err := strconv.ParseUint(value, 10, 63)
		if err != nil || strconv.FormatUint(n, 10) != value {
			return ErrTelemetryPayload
		}
	}
	return nil
}

func ValidateDailyTraffic(records []*TelemetryDailyTraffic, now time.Time) error {
	if len(records) > 16 {
		return ErrTelemetryPayload
	}
	seen := map[int64]bool{}
	for _, d := range records {
		if d == nil || d.Validate() != nil || d.SampledAt.After(now.Add(5*time.Minute)) || d.DayEnd.Before(now.AddDate(0, 0, -366)) || seen[d.DayStart.UnixMilli()] {
			return ErrTelemetryPayload
		}
		seen[d.DayStart.UnixMilli()] = true
	}
	return nil
}

// Matches binds a per-day result to the immutable report carried by this frame.
func (a *TelemetryDailyTrafficAck) Matches(d *TelemetryDailyTraffic, reconcile bool) bool {
	if a == nil || d == nil || !a.DayStart.Equal(d.DayStart) || a.Revision != d.Revision {
		return false
	}
	if a.Correction == nil {
		return a.Conflict == "" || reconcile
	}
	c := a.Correction
	if !reconcile || a.Conflict != "" || c.Validate() != nil || !c.DayStart.Equal(d.DayStart) || !c.DayEnd.Equal(d.DayEnd) || c.Revision < d.Revision || c.SampledAt.UnixMilli() < d.SampledAt.UnixMilli() || c.Quality&d.Quality != d.Quality {
		return false
	}
	oldRX, _ := TrafficBytes(d.RXBytes)
	oldTX, _ := TrafficBytes(d.TXBytes)
	rx, _ := TrafficBytes(c.RXBytes)
	tx, _ := TrafficBytes(c.TXBytes)
	return rx >= oldRX && tx >= oldTX && (rx > oldRX || tx > oldTX)
}
