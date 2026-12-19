package executor

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vioira/viorka-agent/internal/state"
	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

func TestReviewNullJournal(t *testing.T) {
	attempt := uint64(1)
	task := v1.TaskDispatch{TaskID: "task", IdempotencyKey: "key", Attempt: &attempt, DeadlineAt: time.Now().UTC().Add(time.Minute)}
	for _, name := range []string{"tasks.json", "engine-tasks.json", "certificate-tasks.json"} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "state")
			store, err := state.Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			if err := store.Write(name, nil); err != nil {
				t.Fatal(err)
			}
			e, err := New(store, "node")
			if name != "tasks.json" && err != nil {
				t.Fatal(err)
			}
			d := task
			switch name {
			case "engine-tasks.json":
				d.Operation, d.ResourceKind, d.ResourceID = "engine.inspect", "engine", "engine"
				d.Engine = &v1.EngineCommand{Name: "realm", Version: v1.EngineMinimumVersion("realm"), Revision: 1, RunIntent: "stopped"}
				raw, errMarshal := json.Marshal(d.Engine)
				if errMarshal != nil {
					t.Fatal(errMarshal)
				}
				hash := sha256.Sum256(raw)
				d.ConfigSHA256 = hex.EncodeToString(hash[:])
				_, err = e.ExecuteEngine(t.Context(), d)
			case "certificate-tasks.json":
				d.Operation, d.ResourceKind, d.ResourceID = v1.CertificateSyncOperation, "certificate", "cert_one"
				d.CertificateSync = &v1.CertificateSyncCommand{CertificateID: d.ResourceID, Version: 1, FullchainPem: "invalid",
					PrivkeyPem: "invalid", LeafSHA256: strings.Repeat("0", 64), Engines: []*v1.CertificateEngineTarget{}}
				_, err = e.ExecuteCertificate(t.Context(), d)
			}
			if err == nil || !strings.Contains(err.Error(), name) || !strings.Contains(err.Error(), "null") {
				t.Fatal("missing journal diagnostic", err)
			}
			raw, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil || !bytes.Equal(raw, []byte("null")) {
				t.Fatal("corrupt journal changed", err)
			}
		})
	}
}

func TestInvalidJournalEntriesAreNotReplayed(t *testing.T) {
	store, err := state.Open(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	deadline := time.Now().UTC().Add(-48 * time.Hour)
	reply := v1.TaskReply{TaskID: "task", ResourceID: "node", Attempt: 1, State: "failed", ErrorCode: "inspection_failed"}
	item := entry{TaskID: reply.TaskID, Deadline: deadline, Reply: reply}
	for name, corrupt := range map[string]func(*entry){
		"task":       func(i *entry) { i.TaskID = "another" },
		"resource":   func(i *entry) { i.Reply.ResourceID = "other" },
		"attempt":    func(i *entry) { i.Reply.Attempt = 0 },
		"deadline":   func(i *entry) { i.Deadline = time.Time{} },
		"state":      func(i *entry) { i.Reply.State = "accepted" },
		"running":    func(i *entry) { i.Reply.State, i.Reply.ErrorCode = "running", "" },
		"inspection": func(i *entry) { i.Reply.State, i.Reply.ErrorCode = "succeeded", "" },
		"error":      func(i *entry) { i.Reply.ErrorCode = "traffic_unavailable" },
		"receipt": func(i *entry) {
			i.Calibration = &v1.TrafficCalibration{PeriodStart: deadline, RXBytes: "0", TXBytes: "1"}
			i.Reply.State, i.Reply.ErrorCode, i.Reply.TrafficCalibration = "succeeded", "", i.Calibration
		},
	} {
		bad := item
		corrupt(&bad)
		if err := store.Write("tasks.json", map[string]entry{"old": bad}); err != nil {
			t.Fatal(err)
		}
		if _, err := New(store, "node"); err == nil {
			t.Errorf("accepted corrupt %s before pruning", name)
		}
	}
	managed := engineEntry{TaskID: "task", ResourceID: "engine", Operation: "engine.inspect", Hash: strings.Repeat("a", 64),
		Deadline: deadline, Reply: v1.TaskReply{TaskID: "task", ResourceID: "engine", Attempt: 1, State: "succeeded"}}
	if validEngineEntry(managed) {
		t.Fatal("engine success without a result")
	}
	managed.Reply.Engine = &v1.EngineResult{Name: "realm", Version: "2.9.6", Status: "running"}
	if !validEngineEntry(managed) {
		t.Fatal("valid engine result rejected")
	}
	managed.Hash = "bad"
	if validEngineEntry(managed) {
		t.Fatal("invalid engine digest accepted")
	}
	managed.Hash = strings.Repeat("b", 64)
	managed.Operation, managed.ResourceID, managed.Reply.ResourceID = v1.CertificateSyncOperation, "cert_one", "cert_one"
	managed.Reply.Engine = nil
	managed.Reply.State, managed.Reply.ErrorCode = "rolled_back", "cert_apply_failed"
	managed.Reply.CertificateSyncResult = &v1.CertificateSyncResult{CertificateID: "cert_one", ErrorCode: "cert_apply_failed", Engines: []*v1.CertificateSyncEngineResult{}}
	if validCertificateEntry(managed) {
		t.Fatal("rollback without confirmation")
	}
	result := managed.Reply.CertificateSyncResult
	result.RolledBack = true
	if validCertificateEntry(managed) {
		t.Fatal("rollback without any rolled back engine")
	}
	engine := &v1.CertificateSyncEngineResult{EngineID: "engine", Name: "xray", Revision: 1, Status: "stopped", RolledBack: true, ErrorCode: "cert_apply_failed"}
	result.StagedVersion, result.Engines = 2, []*v1.CertificateSyncEngineResult{engine}
	if !validCertificateEntry(managed) {
		t.Fatal("rollback receipt rejected")
	}
	managed.Reply.State, managed.Reply.ErrorCode = "succeeded", ""
	result.RolledBack, result.ErrorCode, result.ActiveVersion = false, "", 2
	if validCertificateEntry(managed) {
		t.Fatal("success with rolled-back engine")
	}
	engine.Applied, engine.RolledBack, engine.ErrorCode = true, false, ""
	if !validCertificateEntry(managed) || matchesCertificateTargets(result, &v1.CertificateSyncCommand{Version: 2}) {
		t.Fatal("certificate success must match its original targets")
	}
}

func TestSingboxAdmissionRequiresMutationReceipt(t *testing.T) {
	now := time.Now().UTC()
	p := &v1.EngineSingboxAdmissionResult{Sequence: 4, PolicySHA256: strings.Repeat("a", 64), SampledAt: now}
	item := engineEntry{TaskID: "task", ResourceID: "engine", Operation: v1.EngineSingboxAdmissionOperation,
		Hash: strings.Repeat("b", 64), Deadline: now.Add(time.Minute),
		Reply: v1.TaskReply{State: "succeeded", TaskID: "task", ResourceID: "engine", Attempt: 1, Engine: &v1.EngineResult{
			Name: "sing-box", Version: "1.14.5", Revision: 4, Status: "running", SingboxAdmission: p,
		}}}
	for state, want := range map[string]bool{"applied": true, "cleanup_pending": true, "meter_pending": true, "absent": false, "drift": false, "unprotected": false} {
		p.State = state
		if validEngineEntry(item) != want {
			t.Fatalf("unexpected journal replay eligibility for %q", state)
		}
	}
	p.State = "applied"
	item.Reply.Engine.InstalledRevision = &p.Sequence
	if validEngineEntry(item) {
		t.Fatal("admission mixed with a different operation")
	}
}
