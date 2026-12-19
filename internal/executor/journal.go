package executor

import (
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/vioira/viorka-agent/internal/state"
	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

const journalCapacity = 1000

// Validate the entire file before replay, pruning or any new side effect.
// Only a missing journal means there are no recorded tasks.
func readJournal[T any](store *state.Store, name string, valid func(T) bool) (map[string]T, error) {
	var items map[string]T
	err := store.Read(name, &items)
	if errors.Is(err, os.ErrNotExist) {
		return make(map[string]T), nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", name, err)
	}
	if items == nil {
		return nil, fmt.Errorf("%s: expected a task journal object, got null", name)
	}
	if len(items) > journalCapacity {
		return nil, fmt.Errorf("%s: journal capacity exceeded", name)
	}
	for key, item := range items {
		if key == "" || len(key) > 128 || !valid(item) {
			return nil, fmt.Errorf("%s: invalid task journal entry", name)
		}
	}
	return items, nil
}

func validJournalReply(task, resource string, deadline time.Time, r v1.TaskReply) bool {
	return task != "" && len(task) <= 128 && resource != "" && len(resource) <= 128 && !deadline.IsZero() &&
		r.TaskID == task && r.ResourceID == resource && r.Attempt > 0 &&
		r.AgentUpdate == nil && r.UpdateDiagnostic == nil && r.CertificateInspectResult == nil
}

func (e *Executor) validNodeEntry(item entry) bool {
	r, target := item.Reply, item.Calibration
	if !validJournalReply(item.TaskID, e.node, item.Deadline, r) || r.Engine != nil || r.CertificateSyncResult != nil {
		return false
	}
	if target == nil {
		if r.TrafficCalibration != nil || r.TrafficBefore != nil {
			return false
		}
		if r.State == "failed" {
			return r.Inspection == nil && (r.ErrorCode == "inspection_failed" || r.ErrorCode == "deadline_exceeded")
		}
		i := r.Inspection
		return r.State == "succeeded" && r.ErrorCode == "" && i != nil &&
			i.OS != "" && len(i.OS) <= 64 && i.Arch != "" && len(i.Arch) <= 64 && i.Hostname != "" && len(i.Hostname) <= 255
	}
	if target.Validate() != nil || r.Inspection != nil {
		return false
	}
	if r.State == "succeeded" {
		return r.ErrorCode == "" && sameCalibration(r.TrafficCalibration, target) &&
			r.TrafficBefore != nil && r.TrafficBefore.Validate() == nil && r.TrafficBefore.PeriodStart.Equal(target.PeriodStart)
	}
	if r.TrafficCalibration != nil || r.TrafficBefore != nil {
		return false
	}
	return r.State == "running" && r.ErrorCode == "" ||
		r.State == "failed" && (r.ErrorCode == "traffic_period_changed" || r.ErrorCode == "traffic_unavailable" || r.ErrorCode == "deadline_exceeded" ||
			r.ErrorCode == "traffic_ledger_unavailable" || r.ErrorCode == "traffic_cycle_changed" || r.ErrorCode == "traffic_calibration_limit")
}

func (item engineEntry) validIntent() bool {
	r := item.Reply
	return validJournalReply(item.TaskID, item.ResourceID, item.Deadline, r) && v1.ValidEngineReleaseDigest(item.Hash) &&
		r.Inspection == nil && r.TrafficCalibration == nil && r.TrafficBefore == nil
}

func validEngineEntry(item engineEntry) bool {
	r := item.Reply
	if !item.validIntent() || !v1.EngineOperation(item.Operation) || r.CertificateSyncResult != nil {
		return false
	}
	if r.State == "running" {
		return r.ErrorCode == "" && r.Engine == nil && v1.ValidEngineDiagnostic(item.interruptedDiagnostic())
	}
	result := r.Engine
	if result == nil || (item.Operation == v1.EngineSingboxAdmissionOperation && r.State == "succeeded") != (result.SingboxAdmission != nil) || result.ErrorCode != r.ErrorCode || !v1.ValidEngineDiagnostic(result.Diagnostic) ||
		v1.EngineMinimumVersion(result.Name) == "" || result.Version == "" || len(result.Version) > 64 || result.Revision > 1<<53-1 {
		return false
	}
	switch result.Status {
	case "not_installed", "installed", "running", "stopped":
	case "degraded", "unknown":
		if r.State != "failed" {
			return false
		}
	default:
		return false
	}
	if r.State == "failed" {
		return v1.EngineErrorCode(r.ErrorCode)
	}
	if r.State != "succeeded" || r.ErrorCode != "" || result.Diagnostic != nil {
		return false
	}
	switch item.Operation {
	case "engine.install", "engine.upgrade":
		return result.Status == "installed" || result.Status == "running" || result.Status == "stopped"
	case "engine.apply":
		return result.Status == "running" || result.Status == "stopped"
	case "engine.start":
		return result.Status == "running"
	case "engine.stop":
		return result.Status == "stopped"
	case "engine.uninstall":
		return result.Status == "not_installed"
	case v1.EngineUserOperation:
		return result.UserState != nil
	case v1.EngineSingboxAdmissionOperation:
		// Inspections are never journaled. Only replay a verified mutation.
		a := result.SingboxAdmission
		return result.Name == "sing-box" && (result.Status == "running" || result.Status == "stopped") &&
			result.Revision != 0 && a.Valid() && (a.State == "applied" || a.State == "cleanup_pending" || a.State == "meter_pending") &&
			result.Configuration == nil && result.Recovery == nil && result.RecoveryRevision == nil && result.InstalledRevision == nil &&
			result.SingboxUsers == nil && result.UserState == nil && result.UserPage == nil && result.RelayProbe == nil
	case v1.EngineSingboxUserOperation:
		return v1.ValidSingboxBatchResult(result.SingboxUsers)
	default:
		return true
	}
}

func validCertificateEntry(item engineEntry) bool {
	r := item.Reply
	if !item.validIntent() || item.Operation != v1.CertificateSyncOperation || !v1.ValidCertificateID(item.ResourceID) || r.Engine != nil {
		return false
	}
	if r.State == "running" {
		return r.ErrorCode == "" && r.CertificateSyncResult == nil
	}
	result := r.CertificateSyncResult
	if result == nil || result.CertificateID != item.ResourceID || result.ErrorCode != r.ErrorCode ||
		result.RolledBack != (r.State == "rolled_back") || result.Engines == nil || len(result.Engines) > 2 {
		return false
	}
	rolledBack := false
	for _, engine := range result.Engines {
		if engine == nil || engine.EngineID == "" || engine.Name != "sing-box" && engine.Name != "xray" || engine.Revision == 0 {
			return false
		}
		if r.State == "succeeded" && (!engine.Applied || engine.RolledBack || engine.ErrorCode != "" || engine.Status != "running" && engine.Status != "stopped") {
			return false
		}
		rolledBack = rolledBack || engine.RolledBack
	}
	switch r.State {
	case "succeeded":
		return r.ErrorCode == "" && result.StagedVersion > 0 &&
			(len(result.Engines) == 0 && result.ActiveVersion == 0 || len(result.Engines) > 0 && result.ActiveVersion == result.StagedVersion)
	case "rolled_back":
		return result.StagedVersion > 0 && rolledBack && v1.CertificateErrorCode(r.ErrorCode)
	case "failed":
		return v1.CertificateErrorCode(r.ErrorCode)
	default:
		return false
	}
}
