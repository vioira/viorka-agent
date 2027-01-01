package state

import (
	"context"
	"errors"
	v1 "github.com/vioira/viorka-agent/protocol/v1"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func BenchmarkTrafficObservationWithBacklog(b *testing.B) {
	l, err := NewTrafficLedger("https://panel.test", "node")
	if err != nil {
		b.Fatal(err)
	}
	at := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	boot := "11111111-1111-4111-8111-111111111111"
	filter := strings.Repeat("a", 64)
	interfaces := trafficTestInterface(100, 200)
	for i := maxDailyRecords - 1; i >= 0; i-- {
		if _, err := l.Observe(at.AddDate(0, 0, -i), boot, filter, interfaces); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportAllocs()
	for b.Loop() {
		at = at.Add(time.Millisecond)
		interfaces[0].RX++
		if _, err := l.Observe(at, boot, filter, interfaces); err != nil {
			b.Fatal(err)
		}
	}
}

func TestProbeCheckpointsAcrossDaysAndCalibration(t *testing.T) {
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
	midnight := time.Now().UTC().Truncate(24 * time.Hour)
	observe := func(minute int, rx uint64) {
		t.Helper()
		_, err := l.Observe(midnight.Add(time.Duration(minute)*time.Minute), "11111111-1111-4111-8111-111111111111", strings.Repeat("a", 64), trafficTestInterface(rx, 0))
		if err != nil {
			t.Fatal(err)
		}
	}
	report := func(n int) []*v1.TelemetryDailyTraffic {
		t.Helper()
		records, err := l.PendingDailyReport()
		if err != nil || len(records) != n {
			t.Fatalf("wanted %d durable records, got %v, %v", n, records, err)
		}
		return records
	}
	ctx := t.Context()
	observe(-2, 100)
	report(0)
	if err := l.Save(ctx, midnight.Add(-2*time.Minute), false); err != nil {
		t.Fatal(err)
	}
	sent := report(1)
	ack := &v1.TelemetryDailyTrafficAck{DayStart: sent[0].DayStart, Revision: sent[0].Revision}
	if err := l.ReconcileDaily(ctx, sent, []*v1.TelemetryDailyTrafficAck{ack}); err != nil {
		t.Fatal(err)
	}
	observe(-1, 150)
	if err := l.Save(ctx, midnight.Add(-time.Minute), false); err != nil {
		t.Fatal(err)
	}
	report(0) // no new report before the next durable checkpoint
	observe(0, 200)
	if err := l.Save(ctx, midnight, false); err != nil {
		t.Fatal(err)
	}
	sent = report(2)
	if sent[0].RXBytes != "100" || sent[1].RXBytes != "0" {
		t.Fatal("missed midnight checkpoint", sent)
	}
	observe(1, 300)
	target := v1.TrafficCalibration{PeriodStart: trafficMonth(midnight), RXBytes: "500", TXBytes: "0"}
	at := midnight.Add(time.Minute)
	if err := l.Calibrate(ctx, "once", target, at); err != nil {
		t.Fatal(err)
	}
	l, err = OpenTrafficLedger(store, "https://panel.test", "node")
	if err != nil {
		t.Fatal(err)
	}
	l.EnableProbeCheckpoints()
	snapshot, ok := l.Snapshot()
	if !ok || snapshot.RX != 500 || snapshot.Daily[1].RXBytes != "100" || snapshot.Calibrations["once"] != target {
		t.Fatal("calibration did not force a checkpoint", snapshot)
	}
	observe(2, 350)
	if err := l.Calibrate(ctx, "once", target, at.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	snapshot, _, err = store.readTrafficFile()
	if err != nil || snapshot.RX != 550 || snapshot.Daily[1].RXBytes != "150" {
		t.Fatal("calibration replay lost incremental bytes", snapshot, err)
	}
}

func TestDailyTrafficBoundaryRestartCalibrationAndAck(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ledger, err := OpenTrafficLedger(store, "https://panel.test", "node")
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 10, 31, 23, 59, 50, 0, time.UTC)
	observe := func(at time.Time, rx, tx uint64) {
		t.Helper()
		if _, err := ledger.Observe(at, "11111111-1111-4111-8111-111111111111", strings.Repeat("a", 64), trafficTestInterface(rx, tx)); err != nil {
			t.Fatal(err)
		}
	}
	observe(at, 100, 200)
	observe(at.Add(20*time.Second), 300, 600)
	snapshot, _ := ledger.Snapshot()
	if len(snapshot.Daily) != 2 || snapshot.Daily[0].Quality != 0 || snapshot.Daily[0].RXBytes != "0" || snapshot.Daily[1].RXBytes != "200" || snapshot.Daily[1].TXBytes != "400" {
		t.Fatalf("bad day assignment: %+v", snapshot.Daily)
	}
	if err = ledger.Save(context.Background(), at.Add(20*time.Second), true); err != nil {
		t.Fatal(err)
	}
	ledger, err = OpenTrafficLedger(store, "https://panel.test", "node")
	if err != nil {
		t.Fatal(err)
	}
	if err = ledger.Calibrate(context.Background(), "calibration", v1.TrafficCalibration{PeriodStart: snapshot.MonthStart, RXBytes: "9000", TXBytes: "8000"}, at.Add(21*time.Second)); err != nil {
		t.Fatal(err)
	}
	observe(at.Add(30*time.Second), 400, 800)
	snapshot, _ = ledger.Snapshot()
	if snapshot.Daily[1].RXBytes != "300" || snapshot.Daily[1].TXBytes != "600" {
		t.Fatal("calibration changed daily totals")
	}
	current := *snapshot.Daily[1]
	ended := snapshot.Daily[0]
	ledger.AcknowledgeDaily([]*v1.TelemetryDailyTrafficAck{{DayStart: ended.DayStart, Revision: ended.Revision - 1}})
	snapshot, _ = ledger.Snapshot()
	if len(snapshot.Daily) != 2 {
		t.Fatal("stale acknowledgement deleted pending day")
	}
	ledger.AcknowledgeDaily([]*v1.TelemetryDailyTrafficAck{{DayStart: ended.DayStart, Revision: ended.Revision}})
	if err = ledger.Save(context.Background(), at.Add(31*time.Second), true); err != nil {
		t.Fatal(err)
	}
	ledger, err = OpenTrafficLedger(store, "https://panel.test", "node")
	if err != nil {
		t.Fatal(err)
	}
	snapshot, _ = ledger.Snapshot()
	if len(snapshot.Daily) != 1 || *snapshot.Daily[0] != current {
		t.Fatal("acknowledgement restart", snapshot.Daily)
	}
}

func TestDailyTrafficTimezoneAndDST(t *testing.T) {
	for _, tc := range []struct {
		date  string
		hours time.Duration
	}{{"2026-03-08T12:00:00Z", 23}, {"2026-11-01T12:00:00Z", 25}} {
		at, _ := time.Parse(time.RFC3339, tc.date)
		start, end := dailyInterval(at, "America/New_York")
		if end.Sub(start) != tc.hours*time.Hour {
			t.Fatal(start, end)
		}
	}
	l := trafficTestLedger(t)
	at := time.Date(2026, 11, 12, 23, 59, 50, 0, time.UTC)
	boot := "11111111-1111-4111-8111-111111111111"
	filter := strings.Repeat("a", 64)
	if _, err := l.Observe(at, boot, filter, trafficTestInterface(100, 200)); err != nil {
		t.Fatal(err)
	}
	settings := v1.DefaultTrafficSettings()
	settings.Timezone = "Asia/Shanghai"
	if err := l.Configure(settings); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Observe(at.Add(20*time.Second), boot, filter, trafficTestInterface(300, 600)); err != nil {
		t.Fatal(err)
	}
	snap, _ := l.Snapshot()
	if len(snap.Daily) != 2 || !snap.Daily[0].DayEnd.Equal(snap.Daily[1].DayStart) || snap.Daily[1].DayEnd.Sub(snap.Daily[1].DayStart) != 16*time.Hour {
		t.Fatal(snap.Daily)
	}
}

func TestDailyTrafficMidnightDST(t *testing.T) {
	// Santiago skips 00:00 on September 6. Havana repeats 00:00 on
	// November 1. Each midnight transition must yield one contiguous day.
	for _, tc := range []struct {
		zone, start string
		hours       time.Duration
	}{
		{"America/Santiago", "2026-09-05T04:00:00Z", 24},
		{"America/Santiago", "2026-09-06T04:00:00Z", 23},
		{"America/Havana", "2020-11-01T04:00:00Z", 25},
		{"Pacific/Apia", "2011-12-29T10:00:00Z", 24}, // December 30 skipped entirely
	} {
		start, err := time.Parse(time.RFC3339, tc.start)
		if err != nil {
			t.Fatal(err)
		}
		end := start.Add(tc.hours * time.Hour)
		for _, at := range []time.Time{start, start.Add(time.Hour), end.Add(-time.Millisecond)} {
			first, last := dailyInterval(at, tc.zone)
			if !first.Equal(start) || !last.Equal(end) {
				t.Fatalf("%s at %v: got [%v, %v), want [%v, %v)", tc.zone, at, first, last, start, end)
			}
		}
	}
}

func TestDailyTrafficSantiagoRollover(t *testing.T) {
	settings := v1.DefaultTrafficSettings()
	settings.Timezone = "America/Santiago"
	l := trafficTestLedger(t)
	if err := l.Configure(settings); err != nil {
		t.Fatal(err)
	}
	observe := func(at time.Time, rx, tx uint64) {
		t.Helper()
		if _, err := l.Observe(at, "11111111-1111-4111-8111-111111111111", strings.Repeat("a", 64), trafficTestInterface(rx, tx)); err != nil {
			t.Fatal(err)
		}
	}
	boundary := time.Date(2026, 9, 6, 4, 0, 0, 0, time.UTC)
	observe(boundary.Add(-time.Hour-time.Second), 0, 0)
	observe(boundary.Add(-time.Hour), 1, 2)
	snapshot, ok := l.Snapshot()
	if !ok || len(snapshot.Daily) != 1 || !snapshot.Daily[0].DayEnd.Equal(boundary) {
		t.Fatalf("premature day rollover: %v", snapshot.Daily)
	}
	observe(boundary, 10, 20)
	snapshot, ok = l.Snapshot()
	if !ok || len(snapshot.Daily) != 2 || snapshot.Daily[1].Validate() != nil || snapshot.Daily[1].RXBytes != "0" {
		t.Fatalf("invalid day at exact boundary: %v", snapshot.Daily)
	}
	// Resume after the short Sunday, a full Monday and one hour on Tuesday.
	// The complete observed delta belongs to the interval containing the sample.
	l = trafficTestLedger(t)
	if err := l.Configure(settings); err != nil {
		t.Fatal(err)
	}
	if err := l.Restore(snapshot); err != nil {
		t.Fatal(err)
	}
	observe(boundary.Add(48*time.Hour), 491, 982)
	snapshot, ok = l.Snapshot()
	if !ok || len(snapshot.Daily) != 3 {
		t.Fatalf("missing days: %v", snapshot.Daily)
	}
	for i, want := range [][2]string{{"10", "20"}, {"0", "0"}, {"481", "962"}} {
		d := snapshot.Daily[i]
		if d.Validate() != nil || d.RXBytes != want[0] || d.TXBytes != want[1] || d.Quality&v1.DailyTrafficBoundaryEstimated != 0 ||
			i > 0 && snapshot.Daily[i-1].DayEnd.After(d.DayStart) {
			t.Fatalf("day %d: %+v, want %v", i, d, want)
		}
	}
}

func TestDailyTrafficHistoryLimit(t *testing.T) {
	l := trafficTestLedger(t)
	at := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	observe := func(rx uint64, want int, gap bool) {
		t.Helper()
		if _, err := l.Observe(at, "11111111-1111-4111-8111-111111111111", strings.Repeat("a", 64), trafficTestInterface(rx, 0)); err != nil {
			t.Fatal(err)
		}
		snapshot, ok := l.Snapshot()
		if !ok || len(snapshot.Daily) != want {
			t.Fatalf("got %d days, want %d", len(snapshot.Daily), want)
		}
		open := snapshot.Daily[want-1]
		if open.Validate() != nil || !open.SampledAt.Equal(at) || (open.Quality&v1.DailyTrafficHistoryGap != 0) != gap {
			t.Fatalf("invalid open day: %+v", open)
		}
	}
	observe(0, 1, false)
	// A gap of exactly 366 days retains both samples without inventing days.
	at = at.Add(maxDailyRecords * 24 * time.Hour)
	observe(1000, 2, false)
	at = at.Add(maxDailyRecords*24*time.Hour + time.Second)
	observe(2000, 1, true)
	// Fill the history with real observations and force one eviction.
	for i := 1; i <= maxDailyRecords; i++ {
		at = at.Add(24 * time.Hour)
		observe(2000+uint64(i), min(i+1, maxDailyRecords), i == maxDailyRecords)
	}
	snapshot, _ := l.Snapshot()
	if !snapshot.Daily[0].DayStart.Equal(at.Truncate(24*time.Hour).AddDate(0, 0, 1-maxDailyRecords)) {
		t.Fatalf("unexpected oldest day: %v", snapshot.Daily[0].DayStart)
	}
}

func TestDailyReportsLatestObservationAcrossWriteFailureAndRestart(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	l, err := OpenTrafficLedger(store, "https://panel.test", "node")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	observe := func(seconds int) {
		t.Helper()
		_, err := l.Observe(start.Add(time.Duration(seconds)*time.Second), "11111111-1111-4111-8111-111111111111", strings.Repeat("a", 64), trafficTestInterface(uint64(seconds), 0))
		if err != nil {
			t.Fatal(err)
		}
	}
	daily := func(want string) *v1.TelemetryDailyTraffic {
		t.Helper()
		records, err := l.PendingDaily()
		if err != nil || len(records) != 1 || records[0].RXBytes != want {
			t.Fatalf("want RX=%s, records=%v err=%v", want, records, err)
		}
		return records[0]
	}
	observe(0)
	daily("0")
	if err := l.Save(ctx, start, false); err != nil {
		t.Fatal(err)
	}
	observe(60)
	writeErr := errors.New("disk full")
	l.write = func(string, any) error { return writeErr }
	if err := l.Save(ctx, start.Add(time.Minute), false); !errors.Is(err, writeErr) {
		t.Fatal(err)
	}
	reported := daily("60")
	observe(62)
	if daily("62").Revision <= reported.Revision || reported.RXBytes != "60" {
		t.Fatal("new observation did not produce a separate, newer report")
	}
	last := daily("62")
	l, err = OpenTrafficLedger(store, "https://panel.test", "node")
	if err != nil {
		t.Fatal(err)
	}
	daily("0")
	observe(65)
	if daily("65").Revision <= last.Revision {
		t.Fatal("restoring an older checkpoint reused a reported revision")
	}
}

func TestDailyReconcileDurability(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	open := func() *TrafficLedger {
		t.Helper()
		l, err := OpenTrafficLedger(store, "https://panel.test", "ldc")
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	l := open()
	at := time.Now().UTC().Truncate(24 * time.Hour).Add(-12 * time.Hour)
	boot := "11111111-1111-4111-8111-111111111111"
	filter := strings.Repeat("a", 64)
	observe := func(sec int, rx, tx uint64) {
		t.Helper()
		if _, err := l.Observe(at.Add(time.Duration(sec)*time.Second), boot, filter, trafficTestInterface(rx, tx)); err != nil {
			t.Fatal(err)
		}
	}
	report := func() []*v1.TelemetryDailyTraffic {
		t.Helper()
		d, err := l.PendingDailyReport()
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	observe(0, 1000, 2000)
	observe(2, 1100, 2200)
	if len(report()) != 0 {
		t.Fatal("offered an unsaved baseline")
	}
	if err = l.Save(t.Context(), at.Add(2*time.Second), true); err != nil {
		t.Fatal(err)
	}
	sent := report()
	if len(sent) != 1 || sent[0].RXBytes != "100" {
		t.Fatal(sent)
	}
	canonical := *sent[0]
	canonical.RXBytes = "103"
	acks := []*v1.TelemetryDailyTrafficAck{{DayStart: canonical.DayStart, Revision: canonical.Revision, Correction: &canonical}}
	observe(5, 1102, 2210)
	if err = l.Save(t.Context(), at.Add(5*time.Second), true); err != nil {
		t.Fatal(err)
	}
	l = open() // receipt lost after Panel commit, later observations checkpointed
	if replay := report(); len(replay) != 1 || *replay[0] != *sent[0] {
		t.Fatal("changed outstanding baseline", replay)
	}
	write := l.write
	diskErr := errors.New("disk full")
	l.write = func(string, any) error { return diskErr }
	if err = l.ReconcileDaily(t.Context(), sent, acks); !errors.Is(err, diskErr) {
		t.Fatal(err)
	}
	if len(report()) != 0 {
		t.Fatal("published undurable correction")
	}
	l.write = write
	observe(6, 1103, 2211)
	if err = l.Save(t.Context(), at.Add(6*time.Second), true); err != nil {
		t.Fatal(err)
	}
	l = open()
	corrected := report()
	if len(corrected) != 1 || corrected[0].RXBytes != "106" || corrected[0].TXBytes != "211" {
		t.Fatal(corrected)
	}
	// A duplicate following a restart cannot apply the three-byte offset again.
	if err = l.ReconcileDaily(t.Context(), sent, acks); err != nil {
		t.Fatal(err)
	}
	snap, _ := l.Snapshot()
	if snap.Daily[0].RXBytes != "106" || snap.RX != 103 || snap.Interfaces[0].RX != 1103 {
		t.Fatal(snap)
	}
	// Reboot resets kernel counters; the durable baseline survives and the
	// uncertain interval is marked partial. Only new same-boot deltas accrue.
	boot = "22222222-2222-4222-8222-222222222222"
	observe(9, 1, 2)
	observe(10, 8, 4)
	snap, _ = l.Snapshot()
	if snap.Daily[0].RXBytes != "113" || snap.Daily[0].TXBytes != "213" || snap.Daily[0].Quality&v1.DailyTrafficPartial == 0 {
		t.Fatal(snap.Daily[0])
	}
}

func TestDailyReconcileClosedDayAcrossMidnight(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	l, err := OpenTrafficLedger(store, "https://panel.test", "ldc")
	if err != nil {
		t.Fatal(err)
	}
	midnight := time.Now().UTC().Truncate(24 * time.Hour)
	for i, offset := range []int{-10, -5, 5} {
		_, err = l.Observe(midnight.Add(time.Duration(offset)*time.Second), "11111111-1111-4111-8111-111111111111", strings.Repeat("a", 64), trafficTestInterface(uint64(100*i), uint64(200*i)))
		if err != nil {
			t.Fatal(err)
		}
	}
	l.PendingDailyReport()
	if err = l.Save(t.Context(), time.Now(), true); err != nil {
		t.Fatal(err)
	}
	sent, err := l.PendingDailyReport()
	if err != nil || len(sent) != 2 {
		t.Fatal(sent, err)
	}
	target := *sent[0]
	target.RXBytes = "49097001"
	target.TXBytes = "1578006"
	acks := []*v1.TelemetryDailyTrafficAck{{DayStart: target.DayStart, Revision: target.Revision, Correction: &target}, {DayStart: sent[1].DayStart, Revision: sent[1].Revision}}
	if err = l.ReconcileDaily(t.Context(), sent, acks); err != nil {
		t.Fatal(err)
	}
	disk, _, err := store.readTrafficFile()
	if err != nil || len(disk.LastSettledDaily) != 1 || *disk.LastSettledDaily[0] != target || len(disk.Daily) != 1 || *disk.Daily[0] != *sent[1] || len(disk.DailyReport) != 1 {
		t.Fatal(disk, err)
	}
	l, err = OpenTrafficLedger(store, "https://panel.test", "ldc")
	if err != nil {
		t.Fatal(err)
	}
	replay, err := l.PendingDailyReport()
	if err != nil || len(replay) != 1 || *replay[0] != *sent[1] {
		t.Fatal(replay, err)
	}
	if err = l.ReconcileDaily(t.Context(), sent, acks); err != nil {
		t.Fatal(err)
	}
	snap, _ := l.Snapshot()
	if len(snap.LastSettledDaily) != 1 || *snap.LastSettledDaily[0] != target || len(snap.Daily) != 1 {
		t.Fatal(snap)
	}
}

func TestDailyCorrectionArrivesAfterRollover(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	l, err := OpenTrafficLedger(store, "https://panel.test", "ldc")
	if err != nil {
		t.Fatal(err)
	}
	midnight := time.Now().UTC().Truncate(24 * time.Hour)
	observe := func(seconds int, rx uint64) {
		t.Helper()
		_, err := l.Observe(midnight.Add(time.Duration(seconds)*time.Second), "11111111-1111-4111-8111-111111111111", strings.Repeat("a", 64), trafficTestInterface(rx, 0))
		if err != nil {
			t.Fatal(err)
		}
	}
	observe(-10, 0)
	observe(-5, 100)
	if _, err = l.PendingDailyReport(); err != nil {
		t.Fatal(err)
	}
	if err = l.Save(t.Context(), midnight.Add(-5*time.Second), true); err != nil {
		t.Fatal(err)
	}
	sent, err := l.PendingDailyReport()
	if err != nil || len(sent) != 1 {
		t.Fatal(sent, err)
	}
	observe(0, 150) // Measure the last 50 bytes of the closed day.
	observe(5, 200)
	canonical := *sent[0]
	canonical.RXBytes = "103"
	if err = l.ReconcileDaily(t.Context(), sent, []*v1.TelemetryDailyTrafficAck{{DayStart: canonical.DayStart, Revision: canonical.Revision, Correction: &canonical}}); err != nil {
		t.Fatal(err)
	}
	disk, _, err := store.readTrafficFile()
	if err != nil || len(disk.LastSettledDaily) != 0 || len(disk.DailyReport) != 2 || disk.DailyReport[0].RXBytes != "153" || disk.DailyReport[1].RXBytes != "50" || disk.DailyReport[0].Revision <= canonical.Revision {
		t.Fatal(disk, err)
	}
}

func TestTrafficLedgersShareCounterGaps(t *testing.T) {
	const boot = "11111111-1111-4111-8111-111111111111"
	filter := strings.Repeat("a", 64)
	at := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, flag string
		second     []TrafficInterface
	}{
		{"reset", "counter_reset", []TrafficInterface{{Name: "eth1", Ifindex: 3, RX: 1, TX: 900}}},
		{"changed", "identity_changed", []TrafficInterface{{Name: "eth1", Ifindex: 4, RX: 800, TX: 900}}},
		{"disappeared", "identity_changed", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := trafficTestLedger(t)
			first := append(trafficTestInterface(100, 200), TrafficInterface{Name: "eth1", Ifindex: 3, RX: 500, TX: 600})
			if _, err := l.Observe(at, boot, filter, first); err != nil {
				t.Fatal(err)
			}
			// Two validated observations in a single wire millisecond.
			for i := 1; i <= 2; i++ {
				nics := append(trafficTestInterface(100+uint64(i*20), 200+uint64(i*30)), tc.second...)
				m, err := l.Observe(at.Add(time.Duration(i)*400*time.Microsecond), boot, filter, nics)
				if err != nil || *m.RXBytes != uint64(i*20) || *m.TXBytes != uint64(i*30) || !slices.Contains(m.Quality, tc.flag) {
					t.Fatal(m, err)
				}
				d, err := l.PendingDaily()
				if err != nil || len(d) != 1 || d[0].Quality != v1.DailyTrafficPartial || d[0].Revision != uint64(at.UnixMilli())+uint64(i) || !d[0].SampledAt.Equal(at) {
					t.Fatal(d, err)
				}
				if i == 2 && (d[0].RXBytes != "40" || d[0].TXBytes != "60") {
					t.Fatal(d[0])
				}
			}
		})
	}
}

func TestDailyReconcileRotatesOnlyAfterConfirmedConflicts(t *testing.T) {
	ctx := t.Context()
	store, err := Open(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	open := func() *TrafficLedger {
		l, err := OpenTrafficLedger(store, "https://panel.test", "node")
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	l := open()
	now := time.Now().UTC()
	start := now.Truncate(24*time.Hour).AddDate(0, 0, -33)
	for i := range 34 {
		if _, err = l.Observe(start.AddDate(0, 0, i), "11111111-1111-4111-8111-111111111111", strings.Repeat("a", 64), trafficTestInterface(uint64(i), uint64(i))); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = l.PendingDailyReport(); err != nil {
		t.Fatal(err)
	}
	for round, want := range []int{0, 15, 30, 0} {
		if err = l.Save(ctx, now, true); err != nil {
			t.Fatal(err)
		}
		sent, err := l.PendingDailyReport()
		if err != nil || len(sent) < 2 || len(sent) > 16 || !sent[0].DayStart.Equal(start.AddDate(0, 0, want)) || !sent[len(sent)-1].DayStart.Equal(start.AddDate(0, 0, 33)) {
			t.Fatalf("round %d: wrong pending batch %v %v", round, sent, err)
		}
		// Losing the receipt and restarting must preserve the exact batch.
		l = open()
		replay, err := l.PendingDailyReport()
		if err != nil || !slices.EqualFunc(sent, replay, func(a, b *v1.TelemetryDailyTraffic) bool { return *a == *b }) {
			t.Fatalf("round %d: replay changed: %v", round, err)
		}
		var acks []*v1.TelemetryDailyTrafficAck
		for _, d := range sent {
			ack := &v1.TelemetryDailyTrafficAck{DayStart: d.DayStart, Revision: d.Revision}
			if d.DayStart.Before(start.AddDate(0, 0, 30)) {
				ack.Conflict = "overlapping_interval"
			}
			acks = append(acks, ack)
		}
		if err = l.ReconcileDaily(ctx, sent, acks); err != nil {
			t.Fatal(err)
		}
	}
	snap, _ := l.Snapshot()
	if len(snap.Daily) != 31 {
		t.Fatalf("lost conflicts or failed to settle valid days: %d", len(snap.Daily))
	}
}
