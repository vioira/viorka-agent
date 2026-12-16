package state

import (
	"context"
	"errors"
	v1 "github.com/vioira/viorka-agent/protocol/v1"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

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
	if !p.start.Equal(c.PeriodStart) || p.end.Day() != 1 || p.end.Month() != 12 {
		t.Fatal("active cycle reset", p)
	}
	next := time.Date(2026, 12, 1, 0, 0, 1, 0, time.UTC)
	// Even if the wall clock has crossed the boundary, a retained receipt
	// proves the earlier commit. Equivalent offsets must match after restart.
	replay := c
	replay.PeriodStart = c.PeriodStart.In(time.FixedZone("UTC+8", 8*3600))
	receipt, err := restored.CalibrationReceipt(t.Context(), "once", replay, next)
	if err != nil || receipt == nil || receipt.RXBytes != "0" || receipt.TXBytes != "0" {
		t.Fatal("lost retained receipt", receipt, err)
	}
	if _, err := restored.CalibrationReceipt(t.Context(), "once", conflict, next); err == nil {
		t.Fatal("changed target matched receipt")
	}
	v, err := restored.Observe(next, boot, filter, trafficTestInterface(500, 900))
	if err != nil || *v.RXBytes != 0 || v.PeriodEnd.Day() != 15 {
		t.Fatal(v, err)
	}
	if _, err := restored.CalibrationReceipt(t.Context(), "once", replay, next); !errors.Is(err, ErrTrafficLedgerUnavailable) {
		t.Fatal("manufactured receipt in new cycle", err)
	}
	if restored.Calibrate(context.Background(), "old", c, next) == nil {
		t.Fatal("expired calibration accepted")
	}
}
