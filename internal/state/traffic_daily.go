package state

import (
	"context"
	"fmt"
	v1 "github.com/vioira/viorka-agent/protocol/v1"
	"math"
	"math/bits"
	"slices"
	"strconv"
	"time"
)

const maxDailyRecords = 366

func cloneDaily(records []*v1.TelemetryDailyTraffic) []*v1.TelemetryDailyTraffic {
	out := make([]*v1.TelemetryDailyTraffic, len(records))
	for i, d := range records {
		copy := *d
		out[i] = &copy
	}
	return out
}
func dailyInterval(at time.Time, zone string) (time.Time, time.Time) {
	loc, err := time.LoadLocation(zone)
	if err != nil {
		return time.Time{}, time.Time{}
	}
	return localDailyInterval(at.In(loc))
}

func localDailyInterval(local time.Time) (time.Time, time.Time) {
	// time.Date may normalize a missing midnight into the previous day
	// or choose the second occurrence of a repeated midnight. Start with
	// the offset at the observation and check the adjacent zone changes.
	y, m, d := local.Date()
	wall := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	midnight := func(t time.Time) time.Time {
		_, offset := t.Zone()
		return wall.Add(-time.Duration(offset) * time.Second)
	}
	start := midnight(local)
	end := start.Add(24 * time.Hour)
	prev, next := local.ZoneBounds()
	if !prev.IsZero() && !prev.Before(start) {
		before := prev.Add(-time.Nanosecond)
		start = prev.UTC()
		if before.YearDay() == local.YearDay() {
			start = midnight(before)
		}
	}
	if !next.IsZero() && !next.After(end) {
		end = next.UTC()
		if next.YearDay() == local.YearDay() {
			end = midnight(next).Add(24 * time.Hour)
		}
	}
	return start, end
}
func trafficDelta(previous *TrafficSnapshot, boot, filter string, interfaces []TrafficInterface) (uint64, uint64, uint64) {
	if previous == nil {
		return 0, 0, 0
	}
	var quality uint64
	if previous.FilterRevision != filter {
		quality |= v1.DailyTrafficMixedFilter
	}
	if previous.BootID != boot {
		quality |= v1.DailyTrafficPartial
	}
	if quality != 0 {
		return 0, 0, quality
	}
	old := map[string]TrafficInterface{}
	for _, i := range previous.Interfaces {
		old[i.Name] = i
	}
	var rx, tx uint64
	for _, i := range interfaces {
		last, ok := old[i.Name]
		if !ok || last.Ifindex != i.Ifindex || i.RX < last.RX || i.TX < last.TX {
			continue
		}
		rx += i.RX - last.RX
		tx += i.TX - last.TX
	}
	return rx, tx, 0
}
func apportioned(value uint64, part, total time.Duration) uint64 {
	hi, lo := bits.Mul64(value, uint64(part))
	q, _ := bits.Div64(hi, lo, uint64(total))
	return q
}

// observeDaily runs under the ledger sampling lock. Only byte deltas enter the
// daily ledger; monthly calibration and monthly resets never participate.
func (l *TrafficLedger) observeDaily(next *TrafficSnapshot, previous *TrafficSnapshot) error {
	at := next.SampledAt.Truncate(time.Millisecond)
	rx, tx, quality := trafficDelta(previous, next.BootID, next.FilterRevision, next.Interfaces)
	var records []*v1.TelemetryDailyTraffic
	if previous != nil {
		records = previous.Daily
	}
	// Reports can precede a checkpoint. After restart a later observation must
	// not reuse a previously reported revision for different totals.
	sampleRevision := uint64(max(int64(1), at.UnixMilli()))
	from := at
	if previous != nil {
		from = previous.SampledAt.Truncate(time.Millisecond)
	}
	if len(records) == 0 || at.Sub(from) > maxDailyRecords*24*time.Hour {
		start, end := dailyInterval(at, l.settings.Timezone)
		if start.After(at) || !end.After(at) || end.Sub(start) > 26*time.Hour {
			return fmt.Errorf("invalid daily traffic interval")
		}
		if len(records) > 0 {
			quality |= v1.DailyTrafficHistoryGap
		}
		records = []*v1.TelemetryDailyTraffic{{DayStart: start, DayEnd: end, RXBytes: "0", TXBytes: "0", SampledAt: at, Revision: sampleRevision, Quality: quality}}
		next.Daily = records
		return nil
	}
	if !at.After(from) {
		next.Daily = records
		return nil
	}
	// Observations only advance the open day. Share immutable closed records;
	// receipts, persistence and exported snapshots still get private copies.
	records = slices.Clone(records)
	open := *records[len(records)-1]
	records[len(records)-1] = &open
	var loc *time.Location
	if !at.Before(open.DayEnd) {
		var err error
		loc, err = time.LoadLocation(l.settings.Timezone)
		if err != nil {
			return fmt.Errorf("daily traffic timezone: %w", err)
		}
		quality |= v1.DailyTrafficBoundaryEstimated
	}
	// Bound work under the sampling lock even with an unexpected zone
	// transition. Allow for partial days and a pinned prior timezone.
	for steps := 0; ; steps++ {
		if steps >= maxDailyRecords+3 {
			return fmt.Errorf("daily traffic interval limit exceeded")
		}
		d := records[len(records)-1]
		if !from.Before(d.DayEnd) {
			_, end := localDailyInterval(from.In(loc))
			if !end.After(from) || end.Sub(from) > 26*time.Hour {
				return fmt.Errorf("invalid daily traffic boundary")
			}
			d = &v1.TelemetryDailyTraffic{DayStart: from, DayEnd: end, RXBytes: "0", TXBytes: "0", SampledAt: from}
			records = append(records, d)
			if at.Equal(from) {
				d.Revision = sampleRevision
				break
			}
		}
		until := at
		if until.After(d.DayEnd) {
			until = d.DayEnd
		}
		partRX, partTX := rx, tx
		if until.Before(at) {
			partRX = apportioned(rx, until.Sub(from), at.Sub(from))
			partTX = apportioned(tx, until.Sub(from), at.Sub(from))
		}
		oldRX, _ := strconv.ParseUint(d.RXBytes, 10, 63)
		oldTX, _ := strconv.ParseUint(d.TXBytes, 10, 63)
		if partRX > math.MaxInt64-oldRX || partTX > math.MaxInt64-oldTX || d.Revision == math.MaxInt64 {
			return fmt.Errorf("daily traffic counter overflow")
		}
		// A restored Panel snapshot can already cover part of this interval.
		// Only add bytes when both local counter readings follow that snapshot.
		if from.Before(d.SampledAt) {
			d.Quality |= v1.DailyTrafficPartial
		} else {
			d.RXBytes = strconv.FormatUint(oldRX+partRX, 10)
			d.TXBytes = strconv.FormatUint(oldTX+partTX, 10)
		}
		if until.After(d.SampledAt) {
			d.SampledAt = until
		}
		d.Revision = max(d.Revision+1, sampleRevision)
		d.Quality |= quality
		rx -= partRX
		tx -= partTX
		from = until
		if until.Before(d.DayEnd) {
			break
		}
	}
	if len(records) > maxDailyRecords {
		records = records[len(records)-maxDailyRecords:]
		records[len(records)-1].Quality |= v1.DailyTrafficHistoryGap
	}
	next.Daily = records
	return nil
}

// PendingDaily copies the latest observed records for one transmission.
func (l *TrafficLedger) PendingDaily() ([]*v1.TelemetryDailyTraffic, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.blocked != nil {
		return nil, l.blocked
	}
	if l.snapshot == nil {
		return nil, nil
	}
	return selectDaily(l.snapshot.Daily, l.snapshot.SampledAt), nil
}

// Reports for reconciliation are offered only after the bytes, interface
// baseline and exact outbound records have survived the same checkpoint.
func (l *TrafficLedger) PendingDailyReport() ([]*v1.TelemetryDailyTraffic, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.blocked != nil {
		return nil, l.blocked
	}
	if l.writeBlocked != nil {
		return nil, l.writeBlocked
	}
	l.reportEnabled = true
	return selectDaily(l.report, time.Now()), nil
}

func selectDaily(records []*v1.TelemetryDailyTraffic, at time.Time) []*v1.TelemetryDailyTraffic {
	cutoff := at.AddDate(0, 0, -366)
	for len(records) > 0 && records[0].DayEnd.Before(cutoff) {
		records = records[1:]
	}
	if len(records) <= 16 {
		return cloneDaily(records)
	}
	out := cloneDaily(records[:15])
	return append(out, cloneDaily(records[len(records)-1:])...)
}

// AcknowledgeDaily only removes ended records with the exact acknowledged version.
// Removal is persisted by the next save. A crash before that simply replays it.
func (l *TrafficLedger) AcknowledgeDaily(acks []*v1.TelemetryDailyTrafficAck) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.snapshot == nil || len(l.snapshot.Daily) < 2 {
		return
	}
	next := cloneTraffic(*l.snapshot)
	next.Daily = slices.DeleteFunc(next.Daily, func(d *v1.TelemetryDailyTraffic) bool {
		if d.DayStart.Equal(l.snapshot.Daily[len(l.snapshot.Daily)-1].DayStart) {
			return false
		}
		for _, a := range acks {
			if a.DayStart.Equal(d.DayStart) && a.Revision == d.Revision {
				return true
			}
		}
		return false
	})
	l.snapshot = &next
	l.dirty = true
}

// ReconcileDaily consumes the last durable report. Keeping it in traffic.dat
// makes a lost receipt replay the same baseline, even after a restart.
func (l *TrafficLedger) ReconcileDaily(ctx context.Context, sent []*v1.TelemetryDailyTraffic, acks []*v1.TelemetryDailyTrafficAck) error {
	if len(sent) == 0 {
		return nil
	}
	if err := l.acquireWriter(ctx); err != nil {
		return err
	}
	defer l.releaseWriter()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.blocked != nil {
		return l.blocked
	}
	if l.writeBlocked != nil {
		return l.writeBlocked
	}
	if l.snapshot == nil || len(l.report) == 0 {
		return nil
	}
	if len(acks) != len(sent) {
		return v1.ErrTelemetryPayload
	}
	reports := make(map[int64]*v1.TelemetryDailyTraffic, len(l.report))
	for _, d := range l.report {
		reports[d.DayStart.UnixMilli()] = d
	}
	submitted := make(map[int64]*v1.TelemetryDailyTraffic, len(sent))
	for _, d := range sent {
		if d == nil {
			return v1.ErrTelemetryPayload
		}
		pinned := reports[d.DayStart.UnixMilli()]
		if pinned == nil || *pinned != *d {
			// A previous receipt already settled this report.
			return nil
		}
		submitted[d.DayStart.UnixMilli()] = d
	}
	results := make(map[int64]*v1.TelemetryDailyTrafficAck, len(acks))
	for _, ack := range acks {
		if ack == nil {
			return v1.ErrTelemetryPayload
		}
		key := ack.DayStart.UnixMilli()
		if results[key] != nil || !ack.Matches(submitted[key], true) {
			return v1.ErrTelemetryPayload
		}
		results[key] = ack
	}
	next := cloneTraffic(*l.snapshot)
	force := false
	var settled []*v1.TelemetryDailyTraffic
	keep := next.Daily[:0]
	for i, d := range next.Daily {
		key := d.DayStart.UnixMilli()
		ack := results[key]
		base := submitted[key]
		if ack != nil && ack.Conflict == "" && d.DayEnd.Equal(base.DayEnd) {
			closed := i < len(next.Daily)-1
			if ack.Correction != nil {
				if err := applyDailyCorrection(d, base, ack.Correction); err != nil {
					return err
				}
				force = true
				if closed && *d == *ack.Correction {
					settled = append(settled, d)
					continue
				}
			} else if closed && d.Revision == ack.Revision {
				continue
			}
		}
		keep = append(keep, d)
	}
	clear(next.Daily[len(keep):])
	next.Daily = keep
	if len(settled) > 0 {
		next.LastSettledDaily = settled
	}
	l.snapshot, l.report, l.dirty = &next, nil, true
	if force {
		return l.saveLocked(ctx, time.Now(), true)
	}
	return nil
}

// A correction covers the sent snapshot. Local observations collected in
// flight retain their deltas and the latest interface baseline.
func applyDailyCorrection(local, sent, canonical *v1.TelemetryDailyTraffic) error {
	result := *canonical
	result.Quality |= local.Quality
	if local.SampledAt.After(result.SampledAt) {
		result.SampledAt = local.SampledAt
	}
	overlaps := canonical.SampledAt.UnixMilli() > sent.SampledAt.UnixMilli()
	if overlaps {
		result.Quality |= v1.DailyTrafficPartial
	}
	merge := func(current, base, target string) (string, error) {
		observed, _ := v1.TrafficBytes(current)
		reported, _ := v1.TrafficBytes(base)
		corrected, _ := v1.TrafficBytes(target)
		if overlaps {
			return strconv.FormatUint(max(observed, corrected), 10), nil
		}
		if observed < reported || observed-reported > math.MaxInt64-corrected {
			return "", fmt.Errorf("daily traffic correction outside counter range")
		}
		return strconv.FormatUint(corrected+(observed-reported), 10), nil
	}
	var err error
	if result.RXBytes, err = merge(local.RXBytes, sent.RXBytes, canonical.RXBytes); err != nil {
		return err
	}
	if result.TXBytes, err = merge(local.TXBytes, sent.TXBytes, canonical.TXBytes); err != nil {
		return err
	}
	if result != *canonical {
		if canonical.Revision == math.MaxInt64 {
			return fmt.Errorf("daily traffic correction revision exhausted")
		}
		result.Revision++
	}
	result.Revision = max(local.Revision, result.Revision)
	*local = result
	return nil
}
