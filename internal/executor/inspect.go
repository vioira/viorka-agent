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
	"runtime"
	"time"
)

type entry struct {
	Calibration *v1.TrafficCalibration `json:"calibration,omitempty"`
	TaskID      string                 `json:"task_id"`
	Deadline    time.Time              `json:"deadline"`
	refusal     string                 // optional detail, never part of the rollback-compatible journal
	Reply       v1.TaskReply           `json:"reply"`
}
type Executor struct {
	EngineSessionLimits *config.EngineSessionLimits
	EngineProfile       string
	Logger              *slog.Logger
	Calibrate           func(context.Context, string, v1.TrafficCalibration, time.Time) (*v1.TrafficCalibration, error)
	CalibrationReceipt  func(context.Context, string, v1.TrafficCalibration, time.Time) (*v1.TrafficCalibration, error)
	pendingWrite        bool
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
	if err := e.restoreRefusals(); err != nil {
		return nil, err
	}
	return e, nil
}
func (e *Executor) ValidateNodeTask(d v1.TaskDispatch) error {
	if d.Engine != nil || d.AgentUpdate != nil || d.UpdateDelivery != nil || d.CertificateSync != nil || d.CertificateInspect != nil {
		return fmt.Errorf("unexpected node task payload")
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
	// A failed sync may have published the terminal receipt. Never replace it
	// with running or acknowledge it before its durability has been retried.
	if e.pendingWrite {
		if err := e.persistNodeResult(); err != nil {
			return v1.TaskReply{}, err
		}
	}
	if old, ok := e.journal[d.IdempotencyKey]; ok {
		if old.TaskID != d.TaskID || !old.Deadline.Equal(d.DeadlineAt) || !sameCalibration(old.Calibration, d.TrafficCalibration) {
			return v1.TaskReply{}, fmt.Errorf("idempotency conflict")
		}
		r := cloneNodeReply(old.Reply)
		if old.refusal != "" {
			r.ErrorCode = old.refusal
		}
		if r.State == "running" {
			return e.calibrate(ctx, d, true)
		}
		r.Attempt = *d.Attempt
		return r, nil
	}
	for key, v := range e.journal {
		if v.TaskID == d.TaskID {
			return v1.TaskReply{}, fmt.Errorf("task id reused with different idempotency key")
		}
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
	e.journal[d.IdempotencyKey] = entry{TaskID: d.TaskID, Deadline: d.DeadlineAt, Reply: cloneNodeReply(r)}
	if err := e.persistNodeResult(); err != nil {
		return v1.TaskReply{}, err
	}
	return r, nil
}

func (e *Executor) persistNodeResult() error {
	err := e.store.Write("tasks.json", e.journal)
	e.pendingWrite = err != nil
	return err
}

func (e *Executor) calibrate(ctx context.Context, d v1.TaskDispatch, replay bool) (v1.TaskReply, error) {
	r := v1.TaskReply{TaskID: d.TaskID, Attempt: *d.Attempt, ResourceID: e.node, State: "running"}
	target := *d.TrafficCalibration
	if !replay {
		e.journal[d.IdempotencyKey] = entry{TaskID: d.TaskID, Deadline: d.DeadlineAt, Reply: r, Calibration: &target}
		if err := e.store.Write("tasks.json", e.journal); err != nil {
			delete(e.journal, d.IdempotencyKey)
			return v1.TaskReply{}, err
		}
	}
	apply := e.Calibrate
	deadline := d.DeadlineAt
	expired := !time.Now().Before(deadline)
	if replay && expired {
		// A crash after committing the ledger must not manufacture a timeout.
		// Past the deadline only a previously committed receipt can settle it.
		apply = e.CalibrationReceipt
		deadline = time.Now().Add(5 * time.Second)
	}
	if expired && !replay {
		r.State = "failed"
		r.ErrorCode = "deadline_exceeded"
	} else if apply == nil {
		if replay {
			return v1.TaskReply{}, state.ErrTrafficLedgerUnavailable
		}
		r.State = "failed"
		r.ErrorCode = "traffic_ledger_unavailable"
	} else {
		ctx, cancel := context.WithDeadline(ctx, deadline)
		defer cancel()
		before, err := apply(ctx, d.IdempotencyKey, target, time.Now())
		if err != nil && (replay || before != nil) {
			// The ledger returns the previous counters once it has staged a
			// mutation. A later write error cannot prove a refusal.
			return v1.TaskReply{}, fmt.Errorf("reconcile calibration: %w", err)
		}
		switch {
		case errors.Is(err, state.ErrTrafficPeriod):
			r.State = "failed"
			r.ErrorCode = "traffic_cycle_changed"
		case errors.Is(err, state.ErrTrafficLedgerUnavailable):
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
	item := entry{TaskID: d.TaskID, Deadline: d.DeadlineAt, Reply: cloneNodeReply(r), Calibration: &target}
	item.projectRefusal()
	e.journal[d.IdempotencyKey] = item
	if item.refusal != "" {
		e.saveRefusals()
	}
	if err := e.persistNodeResult(); err != nil {
		return v1.TaskReply{}, err
	}
	return r, nil
}
