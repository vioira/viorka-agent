package state

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

func TestTrafficResetUsesAppliedShanghaiSchedule(t *testing.T) {
	ledger := trafficTestLedger(t)
	observe := func(at time.Time, n uint64) *v1.TelemetryTraffic {
		t.Helper()
		v, err := ledger.Observe(at, "11111111-1111-4111-8111-111111111111", strings.Repeat("a", 64), trafficTestInterface(n, 2*n))
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	start := time.Date(2026, 12, 29, 16, 0, 0, 0, time.UTC)
	end := time.Date(2027, 1, 29, 16, 0, 0, 0, time.UTC)
	observe(start.Add(-time.Minute), 100)
	observe(start.Add(-30*time.Second), 120)
	settings := v1.DefaultTrafficSettings()
	settings.Timezone, settings.ResetDay = "Asia/Shanghai", 30
	if err := ledger.Configure(settings); err != nil {
		t.Fatal(err)
	}
	before := observe(start.Add(-time.Second), 130)
	if !before.PeriodEnd.Equal(start) || *before.RXBytes != 30 || *before.TXBytes != 60 {
		t.Fatalf("settings change lost in-period usage or kept the UTC deadline: %+v", before)
	}
	reset := observe(start, 140)
	if !reset.MonthStart.Equal(start) || !reset.PeriodEnd.Equal(end) || *reset.RXBytes != 0 || *reset.TXBytes != 0 || len(reset.Quality) != 0 {
		t.Fatalf("exact reset: %+v", reset)
	}
	observe(start.Add(time.Minute), 200)
	jan := observe(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), 240)
	if !jan.MonthStart.Equal(start) || !jan.PeriodEnd.Equal(end) || *jan.RXBytes != 100 || *jan.TXBytes != 200 || len(jan.Quality) != 0 {
		t.Fatalf("unexpected UTC month rollover: %+v", jan)
	}
	next := observe(end.Add(time.Second), 300)
	if !next.MonthStart.Equal(end) || !next.PeriodEnd.Equal(time.Date(2027, 2, 27, 16, 0, 0, 0, time.UTC)) ||
		*next.RXBytes != 0 || *next.TXBytes != 0 || !slices.Contains(next.Quality, "boundary_estimated") {
		t.Fatalf("unobserved reset before short month: %+v", next)
	}
}

func TestTrafficRestoreShortTransitionPeriod(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const boot = "11111111-1111-4111-8111-111111111111"
	filter := strings.Repeat("a", 64)
	settings := v1.DefaultTrafficSettings()
	settings.Timezone, settings.ResetDay = "Asia/Shanghai", 30
	utcMonth := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	at := utcMonth.Add(time.Hour)
	start, end := settings.Period(at)
	ledger, err := OpenTrafficLedger(store, "https://panel.test", "node")
	if err != nil {
		t.Fatal(err)
	}
	// The previous Agent pinned the start to the old UTC reset even though
	// the persisted settings and end already matched the new schedule.
	snapshot := TrafficSnapshot{
		FormatVersion: 1, PanelURL: "https://panel.test", NodeID: "node", BootID: boot,
		MonthStart: utcMonth, PeriodEnd: end.Format(time.RFC3339), Cycle: &settings,
		SampledAt: at, SavedAt: at, FilterRevision: filter, Interfaces: trafficTestInterface(1000, 2000),
		RX: 400, TX: 550, Quality: []string{"boundary_estimated"},
	}
	if err := ledger.Restore(snapshot); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 2; i++ {
		if err := ledger.Configure(settings); err != nil {
			t.Fatal(err)
		}
		when := at.Add(time.Duration(i) * time.Minute)
		delta := uint64(i * 10)
		v, err := ledger.Observe(when, boot, filter, trafficTestInterface(1000+delta, 2000+delta))
		if err != nil || !v.MonthStart.Equal(start) || !v.PeriodEnd.Equal(end) ||
			*v.RXBytes != 400+delta || *v.TXBytes != 550+delta || !slices.Equal(v.Quality, snapshot.Quality) {
			t.Fatalf("observation %d after transition: %+v, %v", i, v, err)
		}
		if err := ledger.Save(t.Context(), when, true); err != nil {
			t.Fatal(err)
		}
		ledger, err = OpenTrafficLedger(store, "https://panel.test", "node")
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestTrafficLaterStartDoesNotChargeEarlierUsage(t *testing.T) {
	ledger := trafficTestLedger(t)
	const boot = "11111111-1111-4111-8111-111111111111"
	filter := strings.Repeat("a", 64)
	at := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	observe := func(at time.Time, rx uint64) *v1.TelemetryTraffic {
		t.Helper()
		v, err := ledger.Observe(at, boot, filter, trafficTestInterface(rx, 2*rx))
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	observe(at.Add(-48*time.Hour), 10)
	observe(at, 300)
	flow := v1.DefaultTrafficSettings()
	flow.Timezone, flow.ResetDay, flow.ResetHour, flow.ResetMinute = "Asia/Shanghai", 30, 3, 45
	if err := ledger.Configure(flow); err != nil {
		t.Fatal(err)
	}
	// The old aggregate spans the new start. Only the latest delta can be
	// attributed to the new period without guessing.
	v := observe(at.Add(time.Minute), 320)
	if !v.MonthStart.Equal(time.Date(2026, 12, 29, 19, 45, 0, 0, time.UTC)) ||
		*v.RXBytes != 20 || *v.TXBytes != 40 || !slices.Contains(v.Quality, "boundary_estimated") {
		t.Fatalf("included traffic before the new start or lost an in-period delta: %+v", v)
	}
	flow.QuotaBytes, flow.BillingMode = "5000", "inbound"
	if err := ledger.Configure(flow); err != nil {
		t.Fatal(err)
	}
	after := observe(at.Add(2*time.Minute), 350)
	if !after.MonthStart.Equal(v.MonthStart) || !after.PeriodEnd.Equal(v.PeriodEnd) ||
		*after.RXBytes != 50 || *after.TXBytes != 100 || !slices.Equal(v.Quality, after.Quality) {
		t.Fatalf("unrelated settings changed accounting: %+v", after)
	}
	// The previous reading is an exact baseline for this new reset time.
	flow.Timezone, flow.ResetDay, flow.ResetHour, flow.ResetMinute = "UTC", 31, 0, 2
	if err := ledger.Configure(flow); err != nil {
		t.Fatal(err)
	}
	exact := observe(at.Add(3*time.Minute), 360)
	if !exact.MonthStart.Equal(at.Add(2*time.Minute)) || *exact.RXBytes != 10 || *exact.TXBytes != 20 || len(exact.Quality) != 0 {
		t.Fatalf("marked a fully observed period as incomplete: %+v", exact)
	}
}

func TestProbeCheckpointAtCycleBoundaryRetriesAfterOneMinute(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	l, err := OpenTrafficLedger(store, "https://panel.test", "node")
	if err != nil {
		t.Fatal(err)
	}
	l.EnableProbeCheckpoints()
	settings := v1.DefaultTrafficSettings()
	settings.ResetHour = 12
	if err := l.Configure(settings); err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 11, 1, 11, 58, 0, 0, time.UTC)
	diskErr := errors.New("disk full")
	calls := 0
	l.write = func(name string, v any) error {
		calls++
		if calls == 2 {
			return diskErr
		}
		return store.Write(name, v)
	}
	for minute := range 4 {
		at := start.Add(time.Duration(minute) * time.Minute)
		if _, err = l.Observe(at, "11111111-1111-4111-8111-111111111111", strings.Repeat("a", 64), trafficTestInterface(uint64(minute), 0)); err != nil {
			t.Fatal(err)
		}
		if saved, failed := l.CheckpointStatus(); minute == 0 && (!saved.IsZero() || failed) {
			t.Fatal("observation is not a checkpoint", saved, failed)
		}
		err = l.Save(t.Context(), at, false)
		want := start
		if minute == 3 {
			want = at
		}
		if saved, failed := l.CheckpointStatus(); !saved.Equal(want) || failed != (minute == 2) {
			t.Fatalf("minute %d: checkpoint %v, failed %v", minute, saved, failed)
		}
		if minute == 2 && !errors.Is(err, diskErr) || minute != 2 && err != nil {
			t.Fatalf("minute %d, writes %d, error %v", minute, calls, err)
		}
	}
	restored, err := OpenTrafficLedger(store, "https://panel.test", "node")
	if err != nil {
		t.Fatal(err)
	}
	if saved, failed := restored.CheckpointStatus(); !saved.Equal(start.Add(3*time.Minute)) || failed {
		t.Fatal("missing restored checkpoint", saved, failed)
	}
	s, _, err := store.readTrafficFile()
	if err != nil || calls != 3 || s.RX != 1 || s.Daily[0].RXBytes != "3" {
		t.Fatalf("writes %d, snapshot %+v, error %v", calls, s, err)
	}
}

func TestTrafficCalibrationDurableIdempotencyAndCycleChange(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	l, err := OpenTrafficLedger(store, "https://panel.test", "node")
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)
	boot := "11111111-1111-4111-8111-111111111111"
	filter := strings.Repeat("a", 64)
	if _, err = l.Observe(at, boot, filter, trafficTestInterface(100, 200)); err != nil {
		t.Fatal(err)
	}
	c := v1.TrafficCalibration{PeriodStart: trafficMonth(at), RXBytes: "1000", TXBytes: "2000"}
	original := l.write
	l.write = func(string, any) error { return errors.New("disk unavailable") }
	if l.Calibrate(context.Background(), "once", c, at) == nil {
		t.Fatal("write failure hidden")
	}
	l.write = original
	if _, err = l.Observe(at.Add(time.Second), boot, filter, trafficTestInterface(110, 220)); err != nil {
		t.Fatal(err)
	}
	if err = l.Calibrate(context.Background(), "once", c, at.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	restored, err := OpenTrafficLedger(store, "https://panel.test", "node")
	if err != nil {
		t.Fatal(err)
	}
	if err = restored.Calibrate(context.Background(), "once", c, at.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	snapshot, _ := restored.Snapshot()
	if snapshot.RX != 1010 || snapshot.TX != 2020 {
		t.Fatal("retry reset incremental traffic", snapshot)
	}
	conflict := c
	conflict.RXBytes = "999"
	if restored.Calibrate(context.Background(), "once", conflict, at.Add(3*time.Second)) == nil {
		t.Fatal("conflict accepted")
	}
	settings := v1.DefaultTrafficSettings()
	settings.ResetDay = 15
	if err = restored.Configure(settings); err != nil {
		t.Fatal(err)
	}
	p := restored.period(at)
	wantStart, wantEnd := settings.Period(at)
	if !p.start.Equal(wantStart) || !p.end.Equal(wantEnd) {
		t.Fatal("old schedule still active", p)
	}
	if err := restored.Calibrate(t.Context(), "stale", c, at.Add(4*time.Second)); !errors.Is(err, ErrTrafficPeriod) {
		t.Fatal("accepted a new calibration for the previous start", err)
	}
	// Until the next observation, a retained receipt proves the earlier
	// commit. Equivalent offsets must match after restart.
	retryAt := at.Add(5 * time.Second)
	replay := c
	replay.PeriodStart = c.PeriodStart.In(time.FixedZone("UTC+8", 8*3600))
	receipt, err := restored.CalibrationReceipt(t.Context(), "once", replay, retryAt)
	if err != nil || receipt == nil || receipt.RXBytes != "0" || receipt.TXBytes != "0" {
		t.Fatal("lost retained receipt", receipt, err)
	}
	if _, err := restored.CalibrationReceipt(t.Context(), "once", conflict, retryAt); err == nil {
		t.Fatal("changed target matched receipt")
	}
	v, err := restored.Observe(retryAt, boot, filter, trafficTestInterface(120, 240))
	if err != nil || !v.MonthStart.Equal(wantStart) || *v.RXBytes != 1020 || *v.TXBytes != 2040 {
		t.Fatal("lost calibrated totals on period extension", v, err)
	}
	if _, err := restored.CalibrationReceipt(t.Context(), "once", replay, retryAt); !errors.Is(err, ErrTrafficLedgerUnavailable) {
		t.Fatal("manufactured receipt in new cycle", err)
	}
	next := wantEnd.Add(time.Second)
	v, err = restored.Observe(next, boot, filter, trafficTestInterface(500, 900))
	if err != nil || *v.RXBytes != 0 || !v.MonthStart.Equal(wantEnd) || v.PeriodEnd.Day() != 15 {
		t.Fatal(v, err)
	}
	if restored.Calibrate(context.Background(), "old", c, next) == nil {
		t.Fatal("expired calibration accepted")
	}
}

func TestCalibrationResolvesOnlyPriorMonthlyGaps(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	l, err := OpenTrafficLedger(store, "https://panel.test", "node")
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC().Truncate(24 * time.Hour)
	observe := func(i int, n uint64) *v1.TelemetryTraffic {
		v, err := l.Observe(at.Add(time.Duration(i)*time.Second), "11111111-1111-4111-8111-111111111111", strings.Repeat("a", 64), trafficTestInterface(n, n))
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	observe(0, 1000)
	before := observe(1, 100)
	if !slices.Contains(before.Quality, "counter_reset") {
		t.Fatal(before)
	}
	cal := v1.TrafficCalibration{PeriodStart: before.MonthStart, RXBytes: "60", TXBytes: "70"}
	if err := l.Calibrate(t.Context(), "key", cal, at.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	after := observe(3, 101)
	if len(after.Quality) != 0 || *after.RXBytes != 61 || *after.TXBytes != 71 {
		t.Fatal(after)
	}
	snap, _ := l.Snapshot()
	if snap.Daily[0].Quality&v1.DailyTrafficPartial == 0 {
		t.Fatal("calibration changed daily coverage")
	}
	observe(4, 50)
	if err := l.Calibrate(t.Context(), "key", cal, at.Add(5*time.Second)); err != nil {
		t.Fatal(err)
	}
	if v := observe(6, 51); !slices.Contains(v.Quality, "counter_reset") || *v.RXBytes != 62 {
		t.Fatal(v)
	}
}
