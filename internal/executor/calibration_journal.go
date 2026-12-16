package executor

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

const calibrationErrorsFile = "calibration-errors.json"

// LegacyCalibrationError is shared by the old Panel wire format and the
// tasks.json format understood by the rollback binary.
func LegacyCalibrationError(code string) string {
	switch code {
	case "traffic_cycle_changed":
		return "traffic_period_changed"
	case "traffic_calibration_limit", "traffic_ledger_unavailable":
		return "traffic_unavailable"
	}
	return code
}

func sameCalibration(a, b *v1.TrafficCalibration) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.PeriodStart.Equal(b.PeriodStart) && a.RXBytes == b.RXBytes && a.TXBytes == b.TXBytes
}

func cloneNodeReply(r v1.TaskReply) v1.TaskReply {
	if r.Inspection != nil {
		i := *r.Inspection
		r.Inspection = &i
	}
	if r.TrafficCalibration != nil {
		c := *r.TrafficCalibration
		r.TrafficCalibration = &c
	}
	if r.TrafficBefore != nil {
		c := *r.TrafficBefore
		r.TrafficBefore = &c
	}
	return r
}

func (item *entry) projectRefusal() {
	if code := LegacyCalibrationError(item.Reply.ErrorCode); code != item.Reply.ErrorCode {
		item.refusal, item.Reply.ErrorCode = item.Reply.ErrorCode, code
	}
}

// Bind optional diagnostics to the entire legacy entry, including the
// idempotency key. Stale data cannot supply a result or authorize a replay.
func (item entry) refusalID(key string) (string, error) {
	raw, err := json.Marshal(struct {
		Key   string
		Entry entry
	}{key, item})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func (e *Executor) restoreRefusals() error {
	var details map[string]string
	err := e.store.Read(calibrationErrorsFile, &details)
	if err != nil && !errors.Is(err, os.ErrNotExist) || len(details) > journalCapacity {
		slog.Warn("Ignoring invalid calibration diagnostics")
		details = nil
	}
	migrate := false
	for key, item := range e.journal {
		if item.Calibration == nil || item.Reply.State != "failed" {
			continue
		}
		item.projectRefusal()
		if item.refusal != "" {
			// Early builds persisted the negotiated code directly.
			migrate = true
		} else if len(details) > 0 {
			id, err := item.refusalID(key)
			if err != nil {
				return err
			}
			if code := details[id]; code != item.Reply.ErrorCode && LegacyCalibrationError(code) == item.Reply.ErrorCode {
				item.refusal = code
			}
		}
		e.journal[key] = item
	}
	if migrate {
		e.saveRefusals()
		if err := e.persistNodeResult(); err != nil {
			return fmt.Errorf("persist rollback-compatible tasks.json: %w", err)
		}
	}
	return nil
}

// Write diagnostics first. An interrupted write leaves only unreferenced
// detail. Failure must never prevent persisting the authoritative refusal.
func (e *Executor) saveRefusals() {
	details := make(map[string]string)
	for key, item := range e.journal {
		if item.refusal != "" {
			id, err := item.refusalID(key)
			if err != nil {
				slog.Warn("Cannot encode calibration diagnostics")
				return
			}
			details[id] = item.refusal
		}
	}
	if err := e.store.Write(calibrationErrorsFile, details); err != nil {
		slog.Warn("Cannot persist calibration diagnostics")
	}
}
