package executor

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vioira/viorka-agent/internal/state"
	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

func TestInterruptedCertificateDispatchRequiresInspection(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	store, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	e, err := New(store, "node")
	if err != nil {
		t.Fatal(err)
	}
	attempt := uint64(1)
	task := v1.TaskDispatch{TaskID: "task", ResourceKind: "certificate", ResourceID: "cert_one", Operation: v1.CertificateSyncOperation, Attempt: &attempt, DeadlineAt: time.Now().UTC().Add(time.Minute), IdempotencyKey: "key", CertificateSync: &v1.CertificateSyncCommand{CertificateID: "cert_one", Version: 1, FullchainPem: "invalid certificate fixture", PrivkeyPem: "private-material-sentinel", LeafSHA256: strings.Repeat("0", 64), Engines: []*v1.CertificateEngineTarget{}}}
	r, err := e.ExecuteCertificate(context.Background(), task)
	if err != nil || r.ErrorCode != "cert_invalid_payload" {
		t.Fatal("invalid material", r.ErrorCode, err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "certificate-tasks.json"))
	if err != nil || bytes.Contains(raw, []byte(task.CertificateSync.PrivkeyPem)) {
		t.Fatal("key persisted", err)
	}
	journal := map[string]engineEntry{}
	if err = store.Read("certificate-tasks.json", &journal); err != nil {
		t.Fatal(err)
	}
	interrupted := journal["key"]
	if _, err = e.ExecuteCertificate(t.Context(), task); err != nil {
		t.Fatal("valid terminal receipt rejected", err)
	}
	interrupted.Reply.State = "running"
	interrupted.Reply.ErrorCode = ""
	interrupted.Reply.CertificateSyncResult = nil
	journal["key"] = interrupted
	if err = store.Write("certificate-tasks.json", journal); err != nil {
		t.Fatal(err)
	}
	attempt++
	r, err = e.ExecuteCertificate(context.Background(), task)
	if err != nil || r.State != "failed" || r.ErrorCode != "cert_result_unknown" || r.Attempt != 2 {
		t.Fatalf("replayed interrupted sync: %+v %v", r, err)
	}
	changedKey := task
	changedKey.IdempotencyKey = "another"
	if _, err = e.ExecuteCertificate(t.Context(), changedKey); err == nil {
		t.Fatal("an interrupted task was accepted with a new idempotency key")
	}
	task.CertificateSync.PrivkeyPem = "different-key"
	if _, err = e.ExecuteCertificate(context.Background(), task); err == nil {
		t.Fatal("accepted idempotency conflict")
	}
}
