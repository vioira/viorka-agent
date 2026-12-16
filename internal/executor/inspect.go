package executor

import (
	"context"
	"errors"
	"fmt"
	"github.com/vioira/viorka-agent/internal/config"
	"github.com/vioira/viorka-agent/internal/platform"
	"github.com/vioira/viorka-agent/internal/state"
	v1 "github.com/vioira/viorka-agent/protocol/v1"
	"log/slog"
	"os"
	"reflect"
	"runtime"
	"time"
)

type entry struct {
	Calibration *v1.TrafficCalibration `json:"calibration,omitempty"`
	TaskID      string                 `json:"task_id"`
	Deadline    time.Time              `json:"deadline"`
	Reply       v1.TaskReply           `json:"reply"`
}
type Executor struct {
	EngineSessionLimits *config.EngineSessionLimits
	EngineProfile       string
	Logger              *slog.Logger
	Calibrate           func(context.Context, string, v1.TrafficCalibration, time.Time) (*v1.TrafficCalibration, error)
	store               *state.Store
	node                string
	journal             map[string]entry
}

func New(s *state.Store, node string) (*Executor, error) {
	e := &Executor{store: s, node: node}
	journal, err := readJournal(s, "tasks.json", e.validNodeEntry)
	if err != nil {
		return nil, err
	}
	e.journal = journal
	return e, nil
}
func (e *Executor) ValidateNodeTask(d v1.TaskDispatch) error {
	if d.Engine != nil {
		return fmt.Errorf("unexpected engine payload")
	}
	if (d.Operation != "node.inspect" && d.Operation != "traffic.calibrate") || d.ResourceKind != "node" || d.ResourceID != e.node || d.Attempt == nil || *d.Attempt == 0 || len(d.TaskID) < 1 || len(d.TaskID) > 128 || len(d.IdempotencyKey) < 1 || len(d.IdempotencyKey) > 128 || d.ConfigSHA256 != "" || d.DeadlineAt.IsZero() || d.DeadlineAt.After(time.Now().Add(10*time.Minute)) {
		return fmt.Errorf("unsupported or invalid task")
	}
	if (d.Operation == "traffic.calibrate" && (d.TrafficCalibration == nil || d.TrafficCalibration.Validate() != nil)) || (d.Operation == "node.inspect" && d.TrafficCalibration != nil) {
		return fmt.Errorf("invalid operation payload")
	}
	return nil
}

func (e *Executor) Execute(d v1.TaskDispatch) (v1.TaskReply, error) {
	return e.ExecuteContext(context.Background(), d)
}

func (e *Executor) ExecuteContext(ctx context.Context, d v1.TaskDispatch) (v1.TaskReply, error) {
	if err := e.ValidateNodeTask(d); err != nil {
		return v1.TaskReply{}, err
	}
	if err := ctx.Err(); err != nil {
		return v1.TaskReply{}, err
	}
	if old, ok := e.journal[d.IdempotencyKey]; ok {
		if old.TaskID != d.TaskID || !old.Deadline.Equal(d.DeadlineAt) || !reflect.DeepEqual(old.Calibration, d.TrafficCalibration) {
			return v1.TaskReply{}, fmt.Errorf("idempotency conflict")
		}
		r := old.Reply
		if r.State == "running" {
			return e.calibrate(ctx, d, true)
		}
		r.Attempt = *d.Attempt
		return r, nil
	}
	for key, v := range e.journal {
		if time.Since(v.Deadline) > 24*time.Hour {
			delete(e.journal, key)
		}
	}
	if len(e.journal) >= journalCapacity {
		return v1.TaskReply{}, fmt.Errorf("journal full")
	}
	if d.Operation == "traffic.calibrate" {
		return e.calibrate(ctx, d, false)
	}
	r := v1.TaskReply{TaskID: d.TaskID, Attempt: *d.Attempt, ResourceID: e.node, State: "succeeded"}
	if time.Now().After(d.DeadlineAt) {
		r.State = "failed"
		r.ErrorCode = "deadline_exceeded"
	} else {
		host, err := os.Hostname()
		if err != nil || host == "" || len(host) > 255 {
			r.State = "failed"
			r.ErrorCode = "inspection_failed"
		} else {
			r.Inspection = &v1.Inspection{OS: runtime.GOOS, Arch: platform.Arch(), Hostname: host}
		}
	}
	// node.inspect has no side effects. Persist its real result before sending it.
	e.journal[d.IdempotencyKey] = entry{TaskID: d.TaskID, Deadline: d.DeadlineAt, Reply: r}
	if err := e.store.Write("tasks.json", e.journal); err != nil {
		delete(e.journal, d.IdempotencyKey)
		return v1.TaskReply{}, err
	}
	return r, nil
}

func (e *Executor) calibrate(ctx context.Context, d v1.TaskDispatch, replay bool) (v1.TaskReply, error) {
	r := v1.TaskReply{TaskID: d.TaskID, Attempt: *d.Attempt, ResourceID: e.node, State: "running"}
	intent := entry{TaskID: d.TaskID, Deadline: d.DeadlineAt, Reply: r, Calibration: d.TrafficCalibration}
	e.journal[d.IdempotencyKey] = intent
	if err := e.store.Write("tasks.json", e.journal); err != nil {
		return v1.TaskReply{}, err
	}
	if time.Now().After(d.DeadlineAt) {
		r.State = "failed"
		r.ErrorCode = "deadline_exceeded"
	} else if e.Calibrate == nil {
		if replay {
			return v1.TaskReply{}, state.ErrTrafficLedgerUnavailable
		}
		r.State = "failed"
		r.ErrorCode = "traffic_ledger_unavailable"
	} else {
		ctx, cancel := context.WithDeadline(ctx, d.DeadlineAt)
		defer cancel()
		before, err := e.Calibrate(ctx, d.IdempotencyKey, *d.TrafficCalibration, time.Now())
		switch {
		case errors.Is(err, state.ErrTrafficPeriod):
			r.State = "failed"
			r.ErrorCode = "traffic_cycle_changed"
		case errors.Is(err, state.ErrTrafficLedgerUnavailable) && !replay:
			// An initial refusal is definitive. A running intent may already
			// have committed, so an unreadable ledger cannot settle a replay.
			r.State = "failed"
			r.ErrorCode = "traffic_ledger_unavailable"
		case errors.Is(err, state.ErrCalibrationLimit):
			r.State = "failed"
			r.ErrorCode = "traffic_calibration_limit"
		case err != nil:
			// An uncertain commit must be reconciled by key with the traffic ledger.
			return v1.TaskReply{}, fmt.Errorf("calibrate traffic: %w", err)
		default:
			if before == nil || before.Validate() != nil || !before.PeriodStart.Equal(d.TrafficCalibration.PeriodStart) {
				return v1.TaskReply{}, fmt.Errorf("missing calibration receipt")
			}
			r.State = "succeeded"
			r.TrafficCalibration = d.TrafficCalibration
			r.TrafficBefore = before
		}
	}
	e.journal[d.IdempotencyKey] = entry{TaskID: d.TaskID, Deadline: d.DeadlineAt, Reply: r, Calibration: d.TrafficCalibration}
	if err := e.store.Write("tasks.json", e.journal); err != nil {
		e.journal[d.IdempotencyKey] = intent
		return v1.TaskReply{}, err
	}
	return r, nil
}
