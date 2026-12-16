package executor

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vioira/viorka-agent/internal/state"
	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

func calibrationFixture(t *testing.T) (*state.Store, string, v1.TaskDispatch) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "state")
	store, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	attempt := uint64(1)
	now := time.Now().UTC()
	target := &v1.TrafficCalibration{PeriodStart: now.Add(-time.Hour), RXBytes: "123", TXBytes: "456"}
	return store, dir, v1.TaskDispatch{TaskID: "task", Operation: "traffic.calibrate", IdempotencyKey: "key", ResourceKind: "node",
		ResourceID: "node", Attempt: &attempt, DeadlineAt: now.Add(time.Minute), TrafficCalibration: target}
}

func TestRollbackCompatibleCalibrationJournal(t *testing.T) {
	for _, tc := range []struct {
		refusal        error
		detail, legacy string
	}{
		{state.ErrTrafficPeriod, "traffic_cycle_changed", "traffic_period_changed"},
		{state.ErrTrafficLedgerUnavailable, "traffic_ledger_unavailable", "traffic_unavailable"},
		{state.ErrCalibrationLimit, "traffic_calibration_limit", "traffic_unavailable"},
	} {
		t.Run(tc.detail, func(t *testing.T) {
			store, dir, d := calibrationFixture(t)
			ex, err := New(store, "node")
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			ex.Calibrate = func(context.Context, string, v1.TrafficCalibration, time.Time) (*v1.TrafficCalibration, error) {
				calls++
				return nil, tc.refusal
			}
			if r, err := ex.Execute(d); err != nil || r.ErrorCode != tc.detail || r.State != "failed" {
				t.Fatal(r, err)
			}
			var disk map[string]entry
			if err := store.Read("tasks.json", &disk); err != nil || disk["key"].Reply.ErrorCode != tc.legacy {
				t.Fatal("rollback binary cannot read result", disk, err)
			}
			path := filepath.Join(dir, "tasks.json")
			raw, err := os.ReadFile(path)
			if err != nil || bytes.Contains(raw, []byte(tc.detail)) {
				t.Fatal("extended journal leaked into rollback format", err)
			}
			checkReplay := func(want string) {
				t.Helper()
				restarted, err := New(store, "node")
				if err != nil {
					t.Fatal(err)
				}
				restarted.Calibrate = ex.Calibrate
				*d.Attempt++
				if r, err := restarted.Execute(d); err != nil || r.ErrorCode != want || r.Attempt != *d.Attempt || calls != 1 {
					t.Fatalf("want %s, calls %d, got %+v, %v", want, calls, r, err)
				}
			}
			checkReplay(tc.detail)
			if after, err := os.ReadFile(path); err != nil || !bytes.Equal(after, raw) {
				t.Fatal("terminal replay rewrote primary journal", err)
			}
			// A legacy Agent pruning and reusing a key must not inherit the
			// original task's reason, even for the same generic error.
			item := disk["key"]
			item.TaskID, item.Reply.TaskID, d.TaskID = "other", "other", "other"
			disk["key"] = item
			if err := store.Write("tasks.json", disk); err != nil {
				t.Fatal(err)
			}
			checkReplay(tc.legacy)
			// A short-lived build persisted the precise error in the main
			// journal. Opening it must restore rollback compatibility.
			item.Reply.ErrorCode = tc.detail
			disk["key"] = item
			if err := store.Write("tasks.json", disk); err != nil {
				t.Fatal(err)
			}
			checkReplay(tc.detail)
			if err := store.Read("tasks.json", &disk); err != nil || disk["key"].Reply.ErrorCode != tc.legacy {
				t.Fatal("migration did not normalize the primary journal", disk, err)
			}
			checkReplay(tc.detail)
			if err := os.WriteFile(filepath.Join(dir, calibrationErrorsFile), []byte("{"), 0600); err != nil {
				t.Fatal(err)
			}
			checkReplay(tc.legacy)
			if err := os.Remove(filepath.Join(dir, calibrationErrorsFile)); err != nil {
				t.Fatal(err)
			}
			checkReplay(tc.legacy)
		})
	}
}

func TestCalibrationIdentityAndImmutableReplay(t *testing.T) {
	store, _, d := calibrationFixture(t)
	ex, err := New(store, "node")
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	ex.Calibrate = func(_ context.Context, _ string, c v1.TrafficCalibration, _ time.Time) (*v1.TrafficCalibration, error) {
		calls++
		return &v1.TrafficCalibration{PeriodStart: c.PeriodStart, RXBytes: "1", TXBytes: "2"}, nil
	}
	r, err := ex.Execute(d)
	if err != nil || r.State != "succeeded" {
		t.Fatal(r, err)
	}
	target := *d.TrafficCalibration
	d.TrafficCalibration.RXBytes = "999"
	r.TrafficBefore.TXBytes = "999"
	if _, err := ex.Execute(d); err == nil {
		t.Fatal("mutated request changed journal identity")
	}
	d.TrafficCalibration = &target
	target.PeriodStart = target.PeriodStart.In(time.FixedZone("UTC+8", 8*3600))
	for i := 0; i < 2; i++ {
		*d.Attempt++
		r, err = ex.Execute(d)
		if err != nil || r.State != "succeeded" || r.TrafficBefore.TXBytes != "2" || r.TrafficCalibration.RXBytes != "123" || calls != 1 {
			t.Fatal("damaged receipt", r, err)
		}
		r.TrafficBefore.TXBytes, r.TrafficCalibration.RXBytes = "999", "999"
	}
	d.IdempotencyKey = "changed"
	if _, err := ex.Execute(d); err == nil || calls != 1 {
		t.Fatal("same task executed with another key")
	}
}

func TestInterruptedCalibrationAfterDeadline(t *testing.T) {
	store, _, d := calibrationFixture(t)
	ledger, err := state.OpenTrafficLedger(store, "https://panel.test", "node")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	snapshot, err := ledger.Observe(now, "11111111-1111-4111-8111-111111111111", strings.Repeat("a", 64), []state.TrafficInterface{})
	if err != nil {
		t.Fatal(err)
	}
	d.TrafficCalibration.PeriodStart = snapshot.MonthStart
	before, err := ledger.CalibrateWithReceipt(t.Context(), d.IdempotencyKey, *d.TrafficCalibration, now)
	if err != nil {
		t.Fatal(err)
	}
	other := *d.TrafficCalibration
	other.RXBytes = "777"
	if err := ledger.Calibrate(t.Context(), "later", other, now); err != nil {
		t.Fatal(err)
	}
	d.DeadlineAt = now.Add(-time.Minute)
	for _, key := range []string{"missing", "key"} {
		d.IdempotencyKey = key
		intent := entry{TaskID: d.TaskID, Deadline: d.DeadlineAt, Calibration: d.TrafficCalibration,
			Reply: v1.TaskReply{TaskID: d.TaskID, Attempt: 1, ResourceID: "node", State: "running"}}
		if err := store.Write("tasks.json", map[string]entry{key: intent}); err != nil {
			t.Fatal(err)
		}
		ex, err := New(store, "node")
		if err != nil {
			t.Fatal(err)
		}
		ex.Calibrate = func(context.Context, string, v1.TrafficCalibration, time.Time) (*v1.TrafficCalibration, error) {
			t.Fatal("expired intent executed")
			return nil, nil
		}
		ex.CalibrationReceipt = ledger.CalibrationReceipt
		*d.Attempt++
		r, err := ex.Execute(d)
		if key == "missing" {
			if !errors.Is(err, state.ErrTrafficLedgerUnavailable) || r.State != "" || ex.journal[key].Reply.State != "running" {
				t.Fatalf("unverified intent settled: %+v %v", r, err)
			}
		} else if err != nil || r.State != "succeeded" || !sameCalibration(r.TrafficBefore, before) || r.Attempt != *d.Attempt {
			t.Fatal("committed receipt lost", r, err)
		}
		if s, ok := ledger.Snapshot(); !ok || s.RX != 777 || len(s.Calibrations) != 2 {
			t.Fatal("reconciliation overwrote newer counters")
		}
	}
}

func TestCalibrationRetriesOnlyTerminalWrite(t *testing.T) {
	store, dir, d := calibrationFixture(t)
	ex, err := New(store, "node")
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	path := filepath.Join(dir, "tasks.json")
	ex.Calibrate = func(_ context.Context, _ string, c v1.TrafficCalibration, _ time.Time) (*v1.TrafficCalibration, error) {
		calls++
		if err := os.Rename(path, path+".saved"); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
		return &c, nil
	}
	for range 2 {
		if r, err := ex.Execute(d); err == nil || r.State != "" || calls != 1 {
			t.Fatal("acknowledged or repeated effect before durable result", r, err, calls)
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".saved", path); err != nil {
		t.Fatal(err)
	}
	if r, err := ex.Execute(d); err != nil || r.State != "succeeded" || calls != 1 {
		t.Fatal(r, err, calls)
	}
	restarted, err := New(store, "node")
	if err != nil || restarted.journal["key"].Reply.State != "succeeded" {
		t.Fatal("lost terminal receipt", err)
	}
}

func TestCalibrationUncertainLedgerErrorDoesNotSettleIntent(t *testing.T) {
	store, _, d := calibrationFixture(t)
	ex, err := New(store, "node")
	if err != nil {
		t.Fatal(err)
	}
	ex.Calibrate = func(_ context.Context, _ string, target v1.TrafficCalibration, _ time.Time) (*v1.TrafficCalibration, error) {
		return &target, state.ErrTrafficLedgerUnavailable
	}
	if r, err := ex.Execute(d); !errors.Is(err, state.ErrTrafficLedgerUnavailable) || r.State != "" {
		t.Fatal("staged write reported as definite refusal", r, err)
	}
	restarted, err := New(store, "node")
	if err != nil || restarted.journal[d.IdempotencyKey].Reply.State != "running" {
		t.Fatal("lost intent", err)
	}
}
