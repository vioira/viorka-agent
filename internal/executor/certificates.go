package executor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	managed "github.com/vioira/viorka-agent/internal/runtime"
	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

// The connection serializes certificate and engine work. Only the digest and
// bounded public observations enter the journal, never the transport material.
func (e *Executor) ExecuteCertificate(ctx context.Context, d v1.TaskDispatch) (v1.TaskReply, error) {
	if err := d.ValidateCertificateDispatch(time.Now()); err != nil {
		return v1.TaskReply{}, err
	}
	ctx, cancel := context.WithDeadline(ctx, d.DeadlineAt)
	defer cancel()
	reply := v1.TaskReply{TaskID: d.TaskID, ResourceID: d.ResourceID, Attempt: *d.Attempt, State: "succeeded"}
	runtime := managed.NewManaged(e.Logger)
	if d.Operation == v1.CertificateInspectOperation {
		reply.CertificateInspectResult, reply.ErrorCode = runtime.InspectCertificate(ctx, d.ResourceID, d.CertificateInspect.ProbeHandshakes)
		if reply.ErrorCode != "" {
			reply.State = "failed"
			reply.CertificateInspectResult = &v1.CertificateInspectResult{Certificates: []*v1.CertificateInspection{}}
		}
		return reply, nil
	}
	journal, err := readJournal(e.store, "certificate-tasks.json", validCertificateEntry)
	if err != nil {
		return v1.TaskReply{}, err
	}
	data, err := json.Marshal(d.CertificateSync)
	if err != nil {
		return v1.TaskReply{}, err
	}
	digest := sha256.Sum256(data)
	hash := hex.EncodeToString(digest[:])
	if old, ok := journal[d.IdempotencyKey]; ok {
		if old.TaskID != d.TaskID || old.ResourceID != d.ResourceID || old.Operation != d.Operation || old.Hash != hash || !old.Deadline.Equal(d.DeadlineAt) {
			return v1.TaskReply{}, errors.New("certificate idempotency conflict")
		}
		if result := old.Reply.CertificateSyncResult; result != nil && !matchesCertificateTargets(result, d.CertificateSync) {
			return v1.TaskReply{}, errors.New("certificate-tasks.json: result does not match the recorded command")
		}
		reply = old.Reply
		reply.Attempt = *d.Attempt
		if reply.State == "running" {
			reply.State, reply.ErrorCode = "failed", "cert_result_unknown"
			reply.CertificateSyncResult = &v1.CertificateSyncResult{CertificateID: d.ResourceID, ErrorCode: reply.ErrorCode, Engines: []*v1.CertificateSyncEngineResult{}}
		}
		return reply, nil
	}
	for key, item := range journal {
		if item.TaskID == d.TaskID {
			return v1.TaskReply{}, errors.New("task id reused with different idempotency key")
		}
		if time.Since(item.Deadline) > 24*time.Hour {
			delete(journal, key)
		}
	}
	if len(journal) >= journalCapacity {
		return v1.TaskReply{}, errors.New("certificate journal full")
	}
	reply.State = "running"
	item := engineEntry{TaskID: d.TaskID, ResourceID: d.ResourceID, Operation: d.Operation, Hash: hash, Deadline: d.DeadlineAt, Reply: reply}
	journal[d.IdempotencyKey] = item
	if err = e.store.Write("certificate-tasks.json", journal); err != nil {
		return v1.TaskReply{}, err
	}
	reply.CertificateSyncResult = runtime.SyncCertificate(ctx, d.CertificateSync)
	reply.ErrorCode = reply.CertificateSyncResult.ErrorCode
	switch {
	case reply.ErrorCode == "":
		reply.State = "succeeded"
	case reply.CertificateSyncResult.RolledBack:
		reply.State = "rolled_back"
	default:
		reply.State = "failed"
	}
	item.Reply = reply
	journal[d.IdempotencyKey] = item
	if err = e.store.Write("certificate-tasks.json", journal); err != nil {
		return v1.TaskReply{}, err
	}
	return reply, nil
}

// SyncCertificate visits targets in command order and may stop at the first failure.
func matchesCertificateTargets(result *v1.CertificateSyncResult, command *v1.CertificateSyncCommand) bool {
	if result.StagedVersion != 0 && result.StagedVersion != command.Version || len(result.Engines) > len(command.Engines) ||
		result.ErrorCode == "" && len(result.Engines) != len(command.Engines) {
		return false
	}
	for i, engine := range result.Engines {
		target := command.Engines[i]
		if engine.EngineID != target.EngineID || engine.Name != target.Name || engine.Revision != target.ExpectedRevision {
			return false
		}
	}
	return true
}
