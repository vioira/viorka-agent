package executor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vioira/viorka-agent/internal/state"
	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

func TestJournalSurvivesRestartAndRejectsConflicts(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	s, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	e, err := New(s, "node")
	if err != nil {
		t.Fatal(err)
	}
	attempt := uint64(1)
	d := v1.TaskDispatch{TaskID: "task", Operation: "node.inspect", IdempotencyKey: "key", ResourceKind: "node", ResourceID: "node", Attempt: &attempt, DeadlineAt: time.Now().UTC().Add(time.Minute)}
	r, err := e.Execute(d)
	if err != nil || r.State != "succeeded" || r.Inspection.Hostname == "" {
		t.Fatal(r, err)
	}
	before, err := os.ReadFile(filepath.Join(dir, "tasks.json"))
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, err = state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	e, err = New(s, "node")
	if err != nil {
		t.Fatal(err)
	}
	attempt = 2
	again, err := e.Execute(d)
	if err != nil || again.Inspection.Hostname != r.Inspection.Hostname || again.Attempt != 2 {
		t.Fatal(again, err)
	}
	after, _ := os.ReadFile(filepath.Join(dir, "tasks.json"))
	if string(before) != string(after) {
		t.Fatal("duplicate rewrote journal")
	}
	d.TaskID = "different"
	if _, err = e.Execute(d); err == nil {
		t.Fatal("conflicting key accepted")
	}
	d.Operation = "shell.exec"
	if _, err = e.Execute(d); err == nil {
		t.Fatal("arbitrary shell accepted")
	}
}

func TestCalibrationJournalIntentAndTerminalReplay(t *testing.T) {
	store, err := state.Open(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	e, err := New(store, "node")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	attempt := uint64(1)
	d := v1.TaskDispatch{TaskID: "calibration", Operation: "traffic.calibrate", IdempotencyKey: "once", ResourceKind: "node", ResourceID: "node", Attempt: &attempt, DeadlineAt: now.Add(time.Minute), TrafficCalibration: &v1.TrafficCalibration{PeriodStart: now.Add(-time.Hour), RXBytes: "10", TXBytes: "20"}}
	e.Calibrate = func(_ context.Context, key string, c v1.TrafficCalibration, _ time.Time) (*v1.TrafficCalibration, error) {
		var disk map[string]entry
		if err := store.Read("tasks.json", &disk); err != nil {
			return nil, err
		}
		if disk[key].Reply.State != "running" {
			t.Fatal("mutation before durable intent")
		}
		return &v1.TrafficCalibration{PeriodStart: d.TrafficCalibration.PeriodStart, RXBytes: "0", TXBytes: "0"}, nil
	}
	reply, err := e.Execute(d)
	if err != nil || reply.State != "succeeded" || reply.TrafficCalibration == nil {
		t.Fatal(reply, err)
	}
	restarted, err := New(store, "node")
	if err != nil {
		t.Fatal(err)
	}
	restarted.Calibrate = func(context.Context, string, v1.TrafficCalibration, time.Time) (*v1.TrafficCalibration, error) {
		t.Fatal("completed calibration executed twice")
		return &v1.TrafficCalibration{PeriodStart: d.TrafficCalibration.PeriodStart, RXBytes: "0", TXBytes: "0"}, nil
	}
	attempt = 2
	reply, err = restarted.Execute(d)
	if err != nil || reply.Attempt != 2 || reply.State != "succeeded" {
		t.Fatal(reply, err)
	}
	changed := *d.TrafficCalibration
	changed.RXBytes = "11"
	d.TrafficCalibration = &changed
	if _, err = restarted.Execute(d); err == nil {
		t.Fatal("changed payload reused idempotency key")
	}
}

func TestReviewCalibrationLimit(t *testing.T) {
	store, err := state.Open(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ledger, err := state.OpenTrafficLedger(store, "https://panel.test", "node")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	traffic, err := ledger.Observe(now, "11111111-1111-4111-8111-111111111111", strings.Repeat("a", 64), []state.TrafficInterface{})
	if err != nil {
		t.Fatal(err)
	}
	target := v1.TrafficCalibration{PeriodStart: traffic.MonthStart, RXBytes: "10", TXBytes: "20"}
	for i := 1; i <= 64; i++ {
		if err := ledger.Calibrate(t.Context(), fmt.Sprint(i), target, now); err != nil {
			t.Fatal(i, err)
		}
	}
	if err := ledger.Calibrate(t.Context(), "64", target, now); err != nil {
		t.Fatal("replay at capacity", err)
	}
	e, err := New(store, "node")
	if err != nil {
		t.Fatal(err)
	}
	e.Calibrate = ledger.CalibrateWithReceipt
	attempt := uint64(1)
	target.RXBytes = "999"
	d := v1.TaskDispatch{TaskID: "over-limit", Operation: "traffic.calibrate", IdempotencyKey: "65", ResourceKind: "node",
		ResourceID: "node", Attempt: &attempt, DeadlineAt: now.Add(time.Minute), TrafficCalibration: &target}
	for ; attempt <= 2; attempt++ {
		reply, err := e.Execute(d)
		if err != nil || reply.State != "failed" || reply.ErrorCode != "traffic_calibration_limit" || reply.Attempt != attempt ||
			reply.TrafficCalibration != nil || reply.TrafficBefore != nil {
			t.Fatalf("attempt %d: %+v %v", attempt, reply, err)
		}
		e, err = New(store, "node")
		if err != nil {
			t.Fatal(err)
		}
		e.Calibrate = func(context.Context, string, v1.TrafficCalibration, time.Time) (*v1.TrafficCalibration, error) {
			t.Fatal("replayed rejected calibration")
			return nil, nil
		}
	}
	if s, ok := ledger.Snapshot(); !ok || s.RX != 10 || s.TX != 20 || len(s.Calibrations) != 64 {
		t.Fatal("refusal changed the ledger")
	}
}

func TestCalibrationUncertainWriteRequiresReconciliation(t *testing.T) {
	store, err := state.Open(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	e, err := New(store, "node")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	attempt := uint64(1)
	target := v1.TrafficCalibration{PeriodStart: now.Add(-time.Hour), RXBytes: "10", TXBytes: "20"}
	d := v1.TaskDispatch{TaskID: "calibration", Operation: "traffic.calibrate", IdempotencyKey: "once", ResourceKind: "node",
		ResourceID: "node", Attempt: &attempt, DeadlineAt: now.Add(time.Minute), TrafficCalibration: &target}
	before := &v1.TrafficCalibration{PeriodStart: target.PeriodStart, RXBytes: "1", TXBytes: "2"}
	diskErr := errors.New("sync failed")
	e.Calibrate = func(context.Context, string, v1.TrafficCalibration, time.Time) (*v1.TrafficCalibration, error) {
		return before, diskErr
	}
	if _, err = e.Execute(d); !errors.Is(err, diskErr) {
		t.Fatal("lost uncertain write", err)
	}
	e, err = New(store, "node")
	if err != nil {
		t.Fatal(err)
	}
	for _, failure := range []error{state.ErrTrafficLedgerUnavailable, state.ErrTrafficPeriod, state.ErrCalibrationLimit} {
		e.Calibrate = func(context.Context, string, v1.TrafficCalibration, time.Time) (*v1.TrafficCalibration, error) {
			return nil, failure
		}
		attempt++
		if reply, err := e.Execute(d); !errors.Is(err, failure) || reply.State != "" || e.journal[d.IdempotencyKey].Reply.State != "running" {
			t.Fatalf("ledger error %v settled a previously uncertain write: %+v %v", failure, reply, err)
		}
	}
	e.Calibrate = func(_ context.Context, key string, got v1.TrafficCalibration, _ time.Time) (*v1.TrafficCalibration, error) {
		if key != d.IdempotencyKey || got != target {
			t.Fatal("changed calibration identity")
		}
		return before, nil
	}
	attempt++
	if reply, err := e.Execute(d); err != nil || reply.State != "succeeded" || reply.TrafficBefore != before {
		t.Fatal(reply, err)
	}
}

func TestCalibrationRefusalReasons(t *testing.T) {
	store, err := state.Open(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ledger, err := state.OpenTrafficLedger(store, "https://panel.test", "node")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	attempt := uint64(1)
	for i, code := range []string{"traffic_ledger_unavailable", "traffic_cycle_changed"} {
		if i == 1 {
			if _, err := ledger.Observe(now, "11111111-1111-4111-8111-111111111111", strings.Repeat("a", 64), []state.TrafficInterface{}); err != nil {
				t.Fatal(err)
			}
		}
		d := v1.TaskDispatch{TaskID: code, Operation: "traffic.calibrate", IdempotencyKey: code, ResourceKind: "node", ResourceID: "node", Attempt: &attempt, DeadlineAt: now.Add(time.Minute), TrafficCalibration: &v1.TrafficCalibration{PeriodStart: now.AddDate(0, -2, 0), RXBytes: "1", TXBytes: "2"}}
		for attempt = 1; attempt <= 2; attempt++ {
			e, err := New(store, "node")
			if err != nil {
				t.Fatal(err)
			}
			if attempt == 1 {
				e.Calibrate = ledger.CalibrateWithReceipt
			}
			reply, err := e.Execute(d)
			if err != nil || reply.State != "failed" || reply.ErrorCode != code {
				t.Fatalf("expected %s, got %+v %v", code, reply, err)
			}
		}
	}
}
