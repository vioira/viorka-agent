package state

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/vioira/viorka-agent/internal/config"
	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

type TrafficInterface struct {
	Name    string `json:"name"`
	Ifindex uint64 `json:"ifindex"`
	RX      uint64 `json:"rx_bytes"`
	TX      uint64 `json:"tx_bytes"`
}
type TrafficSnapshot struct {
	Daily             []*v1.TelemetryDailyTraffic      `json:"daily,omitempty"`
	CalibrationBefore map[string]v1.TrafficCalibration `json:"calibration_before,omitempty"`
	Cycle             *v1.TelemetryTrafficSettings     `json:"cycle,omitempty"`
	PeriodEnd         string                           `json:"period_end,omitempty"`
	Calibrations      map[string]v1.TrafficCalibration `json:"calibrations,omitempty"`
	FormatVersion     uint64                           `json:"format_version"`
	PanelURL          string                           `json:"panel_url"`
	NodeID            string                           `json:"node_id"`
	MonthStart        time.Time                        `json:"month_start"`
	BootID            string                           `json:"boot_id"`
	FilterRevision    string                           `json:"filter_revision"`
	Interfaces        []TrafficInterface               `json:"interfaces"`
	RX                uint64                           `json:"rx_bytes"`
	TX                uint64                           `json:"tx_bytes"`
	SampledAt         time.Time                        `json:"sampled_at"`
	SavedAt           time.Time                        `json:"saved_at"`
	Quality           []string                         `json:"quality"`
	DailyReport       []*v1.TelemetryDailyTraffic      `json:"daily_report,omitempty"`
	LastSettledDaily  []*v1.TelemetryDailyTraffic      `json:"last_settled_daily,omitempty"`
}

// TrafficLedger owns only month accounting, not instantaneous rate baselines.
// Observations serialize under a short lock. Persistence copies one coherent
// snapshot and performs filesystem I/O outside the sampling lock.
type TrafficLedger struct {
	active        trafficPeriod
	mu            sync.Mutex
	writer        chan struct{}
	store         *Store
	write         func(string, any) error
	etag          string
	nextSave      time.Time
	lastSaved     time.Time // most recent verified checkpoint, independent of dirty observations
	probeOnly     bool
	dirty         bool
	panel, node   string
	snapshot      *TrafficSnapshot
	blocked       error
	writeBlocked  error // protects an unsafe or externally replaced file
	persistFailed bool
	reportEnabled bool
	retryAfter    time.Time                   // last conflicting closed day, only used to select a new durable report
	report        []*v1.TelemetryDailyTraffic // immutable until its receipt is consumed
}

func NewTrafficLedger(panel, node string) (*TrafficLedger, error) {
	if !config.ValidPanelOrigin(panel) || node == "" || len(node) > 128 {
		return nil, fmt.Errorf("invalid traffic identity")
	}
	return &TrafficLedger{writer: make(chan struct{}, 1), panel: panel, node: node}, nil
}
func trafficMonth(at time.Time) time.Time {
	at = at.UTC()
	return time.Date(at.Year(), at.Month(), 1, 0, 0, 0, 0, time.UTC)
}
func validTrafficHex(s string, length int) bool {
	if len(s) != length {
		return false
	}
	for _, c := range s {
		if !strings.ContainsRune("0123456789abcdef", c) {
			return false
		}
	}
	return true
}
func validTrafficBoot(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, c := range s {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if c != '-' {
				return false
			}
		} else if !strings.ContainsRune("0123456789abcdefABCDEF", c) {
			return false
		}
	}
	return true
}
func validateTrafficInterfaces(interfaces []TrafficInterface) error {
	if interfaces == nil || len(interfaces) > 64 {
		return fmt.Errorf("invalid traffic interface count")
	}
	names := map[string]bool{}
	indices := map[uint64]bool{}
	var rx, tx uint64
	for _, i := range interfaces {
		if i.Name == "" || len(i.Name) > 64 || names[i.Name] || i.Ifindex == 0 || i.Ifindex > math.MaxUint32 || indices[i.Ifindex] || i.RX > math.MaxInt64-rx || i.TX > math.MaxInt64-tx {
			return fmt.Errorf("invalid traffic interface")
		}
		for _, c := range i.Name {
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || strings.ContainsRune("_.:-", c)) {
				return fmt.Errorf("invalid traffic interface name")
			}
		}
		names[i.Name] = true
		indices[i.Ifindex] = true
		rx += i.RX
		tx += i.TX
	}
	return nil
}
func validateTrafficSnapshot(s TrafficSnapshot, panel, node string) error {
	if s.FormatVersion != 1 || s.PanelURL != panel || s.NodeID != node || s.SampledAt.IsZero() || s.SavedAt.IsZero() || s.SavedAt.Before(s.SampledAt) || !validTrafficPeriod(s) || !validTrafficBoot(s.BootID) || !validTrafficHex(s.FilterRevision, 64) || s.RX > math.MaxInt64 || s.TX > math.MaxInt64 {
		return fmt.Errorf("invalid traffic snapshot identity")
	}
	if len(s.Daily) > maxDailyRecords || len(s.DailyReport) > 16 || len(s.LastSettledDaily) > 16 {
		return fmt.Errorf("daily traffic capacity exceeded")
	}
	for _, records := range [][]*v1.TelemetryDailyTraffic{s.Daily, s.DailyReport, s.LastSettledDaily} {
		for i, d := range records {
			if d == nil || d.Validate() != nil || i > 0 && d.DayStart.Before(records[i-1].DayEnd) {
				return fmt.Errorf("invalid daily traffic snapshot")
			}
		}
	}
	if len(s.Calibrations) > 64 || len(s.CalibrationBefore) != len(s.Calibrations) {
		return fmt.Errorf("invalid calibration receipts")
	}
	for key, c := range s.Calibrations {
		before, ok := s.CalibrationBefore[key]
		if key == "" || len(key) > 128 || c.Validate() != nil || !c.PeriodStart.Equal(s.MonthStart) || !ok || before.Validate() != nil || !before.PeriodStart.Equal(c.PeriodStart) {
			return fmt.Errorf("invalid calibration receipt")
		}
	}
	if err := validateTrafficInterfaces(s.Interfaces); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, q := range s.Quality {
		if seen[q] {
			return fmt.Errorf("duplicate traffic quality")
		}
		seen[q] = true
		switch q {
		case "partial", "counter_reset", "identity_changed", "period_gap", "boundary_estimated", "mixed_filter":
		default:
			return fmt.Errorf("invalid traffic quality")
		}
	}
	return nil
}
func cloneTraffic(s TrafficSnapshot) TrafficSnapshot {
	s.Daily = cloneDaily(s.Daily)
	s.DailyReport = cloneDaily(s.DailyReport)
	s.LastSettledDaily = cloneDaily(s.LastSettledDaily)
	if s.Cycle != nil {
		v := *s.Cycle
		s.Cycle = &v
	}
	if s.CalibrationBefore != nil {
		m := map[string]v1.TrafficCalibration{}
		for k, v := range s.CalibrationBefore {
			m[k] = v
		}
		s.CalibrationBefore = m
	}
	if s.Calibrations != nil {
		m := map[string]v1.TrafficCalibration{}
		for k, v := range s.Calibrations {
			m[k] = v
		}
		s.Calibrations = m
	}
	s.Interfaces = append([]TrafficInterface{}, s.Interfaces...)
	s.Quality = append([]string{}, s.Quality...)
	return s
}
func (l *TrafficLedger) Restore(s TrafficSnapshot) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := validateTrafficSnapshot(s, l.panel, l.node); err != nil {
		l.blocked = err
		return err
	}
	if l.snapshot != nil || l.blocked != nil {
		return fmt.Errorf("traffic restore requires a fresh ledger")
	}
	copy := cloneTraffic(s)
	if l.active.cycle.Timezone == "" && copy.Cycle != nil {
		l.active.cycle = *copy.Cycle
	}
	l.reportEnabled = len(copy.DailyReport) > 0
	l.report = copy.DailyReport
	if len(l.report) == 0 {
		// Pre-reconciliation checkpoints already contain a durable send baseline.
		l.report = selectDaily(copy.Daily, copy.SampledAt)
	}
	l.snapshot = &copy
	return nil
}
func (l *TrafficLedger) Snapshot() (TrafficSnapshot, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.snapshot == nil || l.blocked != nil {
		return TrafficSnapshot{}, false
	}
	return cloneTraffic(*l.snapshot), true
}
func (l *TrafficLedger) unknown(at time.Time, filter string) *v1.TelemetryTraffic {
	return &v1.TelemetryTraffic{MonthStart: l.period(at).start, FilterRevision: filter, Quality: []string{"unknown"}}
}

// Both ledgers use the same validated interface deltas. A missing counter
// invalidates that interface's interval, not the other interfaces' traffic.
func interfaceDeltas(before, after []TrafficInterface) (rx, tx uint64, changed, reset bool) {
	old := make(map[string]TrafficInterface, len(before))
	for _, i := range before {
		old[i.Name] = i
	}
	changed = len(before) != len(after)
	for _, i := range after {
		last, ok := old[i.Name]
		if !ok || last.Ifindex != i.Ifindex {
			changed = true
			continue
		}
		if i.RX < last.RX || i.TX < last.TX {
			reset = true
			continue
		}
		rx += i.RX - last.RX
		tx += i.TX - last.TX
	}
	return
}

// Observe accepts complete, identity-validated interface counters. A failed
// network sample must not call Observe with an empty list as a substitute.
func (l *TrafficLedger) Observe(at time.Time, boot, filter string, interfaces []TrafficInterface) (*v1.TelemetryTraffic, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.blocked != nil {
		return l.unknown(at, filter), l.blocked
	}
	if at.IsZero() || !validTrafficBoot(boot) || !validTrafficHex(filter, 64) {
		return l.unknown(at, filter), fmt.Errorf("invalid traffic observation identity")
	}
	if err := validateTrafficInterfaces(interfaces); err != nil {
		return l.unknown(at, filter), err
	}
	period := l.period(at)
	next := TrafficSnapshot{Cycle: &period.cycle, PeriodEnd: period.end.Format(time.RFC3339), FormatVersion: 1, PanelURL: l.panel, NodeID: l.node, MonthStart: period.start, BootID: boot, FilterRevision: filter, Interfaces: append([]TrafficInterface{}, interfaces...), SampledAt: at.UTC(), SavedAt: at.UTC(), Quality: []string{}}
	quality := func(q string) {
		if !slices.Contains(next.Quality, q) {
			next.Quality = append(next.Quality, q)
		}
	}
	previous := l.snapshot
	var rx, tx, dailyQuality uint64
	if previous != nil {
		next.LastSettledDaily = previous.LastSettledDaily
		if !at.After(previous.SampledAt) {
			return l.unknown(at, filter), fmt.Errorf("traffic observation time did not advance")
		}
		// A settings change can move the start in either direction. Receipts
		// belong to one exact start, while a shorter ledger's measured bytes
		// still belong to a period extended backwards.
		sameStart := next.MonthStart.Equal(previous.MonthStart)
		crossed := previous.SampledAt.Before(next.MonthStart)
		if sameStart {
			next.Calibrations = previous.Calibrations
			next.CalibrationBefore = previous.CalibrationBefore
		}
		if !next.MonthStart.After(previous.MonthStart) {
			next.RX = previous.RX
			next.TX = previous.TX
			for _, q := range previous.Quality {
				if q != "partial" {
					quality(q)
				}
			}
		}
		if crossed && at.Sub(previous.SampledAt) > 32*24*time.Hour {
			quality("period_gap")
		} else if !sameStart && at.After(next.MonthStart) && !previous.SampledAt.Equal(next.MonthStart) {
			quality("boundary_estimated")
		}
		if previous.FilterRevision != filter {
			quality("mixed_filter")
			dailyQuality |= v1.DailyTrafficMixedFilter
		}
		if boot != previous.BootID {
			quality("identity_changed")
			dailyQuality |= v1.DailyTrafficPartial
		}
		if dailyQuality == 0 {
			var changed, reset bool
			rx, tx, changed, reset = interfaceDeltas(previous.Interfaces, interfaces)
			if changed || reset {
				dailyQuality |= v1.DailyTrafficPartial
			}
			// Only deltas wholly inside the current billing period belong
			// to it. The daily ledger is independent of this boundary.
			if !crossed {
				if changed {
					quality("identity_changed")
				}
				if reset {
					quality("counter_reset")
				}
				if rx > math.MaxInt64-next.RX || tx > math.MaxInt64-next.TX {
					l.blocked = fmt.Errorf("monthly traffic counter overflow")
					return l.unknown(at, filter), l.blocked
				}
				next.RX += rx
				next.TX += tx
			}
		}
	}
	if err := l.observeDaily(&next, previous, rx, tx, dailyQuality); err != nil {
		l.blocked = err
		return l.unknown(at, filter), err
	}
	l.snapshot = &next
	l.dirty = true
	q := append([]string{}, next.Quality...)
	if l.persistFailed {
		q = append(q, "persist_failed")
	}
	rx, tx = next.RX, next.TX
	return &v1.TelemetryTraffic{MonthStart: next.MonthStart, PeriodEnd: period.end, FilterRevision: filter, RXBytes: &rx, TXBytes: &tx, Quality: q}, nil
}
