//go:build !windows

package updater

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

func updateDispatch() v1.TaskDispatch {
	r := testReceipt()
	attempt := uint64(1)
	return v1.TaskDispatch{TaskID: r.Task, Operation: v1.AgentUpdateOperation, AgentUpdate: &r.Target, UpdateDelivery: &v1.UpdateDelivery{}, Attempt: &attempt, ResourceKind: "node", ResourceID: r.Node, DeadlineAt: r.Deadline, IdempotencyKey: "first-update-key"}
}

func TestRollbackReceiptSurvivesOlderSupervisorAndLaterUpdate(t *testing.T) {
	dir := t.TempDir()
	d := updateDispatch()
	send := func(d v1.TaskDispatch) (v1.TaskReply, error) { return updateReply(dir, d.ResourceID, "1.0.0", d) }
	if r, err := send(d); err != nil || r.State != "accepted" {
		t.Fatal(r, err)
	}
	first, err := readReceipt(dir)
	if err != nil || len(first.KeySHA256) != 64 {
		t.Fatal("no durable identity", first, err)
	}
	// The old installer-owned supervisor knows nothing about key_sha256.
	first.KeySHA256 = ""
	if err := first.save(dir, "update_rolled_back"); err != nil {
		t.Fatal(err)
	}
	replay := func() {
		t.Helper()
		path := filepath.Join(dir, journalName)
		before, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if r, err := completedUpdate(dir, d.ResourceID, d.TaskID, "1.0.0"); err != nil || r == nil || r.ErrorCode != "update_rolled_back" {
			t.Fatal("lost late receipt probe", r, err)
		}
		if r, err := completedUpdate(dir, "other", d.TaskID, "1.0.0"); err != nil || r != nil {
			t.Fatal("foreign receipt", r, err)
		}
		if r, err := send(d); err != nil || r.State != "failed" || r.ErrorCode != "update_rolled_back" {
			t.Fatal("rollback receipt lost", r, err)
		}
		for name, change := range map[string]func(*v1.TaskDispatch){
			"key":      func(task *v1.TaskDispatch) { task.IdempotencyKey = "changed" },
			"task":     func(task *v1.TaskDispatch) { task.TaskID = "changed" },
			"attempt":  func(task *v1.TaskDispatch) { a := uint64(2); task.Attempt = &a },
			"deadline": func(task *v1.TaskDispatch) { task.DeadlineAt = task.DeadlineAt.Add(time.Second) },
			"delivery": func(task *v1.TaskDispatch) { task.UpdateDelivery = nil },
			"digest": func(task *v1.TaskDispatch) {
				u := *task.AgentUpdate
				u.SHA256 = strings.Repeat("b", 64)
				task.AgentUpdate = &u
			},
			"payload": func(task *v1.TaskDispatch) { task.CertificateInspect = &v1.CertificateInspectCommand{} },
		} {
			modified := d
			change(&modified)
			if r, err := send(modified); err == nil {
				t.Fatalf("accepted changed %s: %+v", name, r)
			}
		}
		if after, err := os.ReadFile(path); err != nil || !bytes.Equal(before, after) || bytes.Contains(after, []byte(d.IdempotencyKey)) {
			t.Fatal("replay modified current update or leaked key", err)
		}
	}
	replay()
	second := d
	second.TaskID, second.IdempotencyKey = "second-task", "second-key"
	if r, err := send(second); err != nil || r.State != "accepted" {
		t.Fatal(r, err)
	}
	replay()
	current, err := readReceipt(dir)
	if err != nil || current.Task != second.TaskID || current.Phase != "pending" {
		t.Fatal(current, err)
	}
	if err := current.save(dir, "update_failed"); err != nil {
		t.Fatal(err)
	}
	replay()
}

func TestUpdateRefusalAndMissingReceiptNeverReinstall(t *testing.T) {
	dir := t.TempDir()
	d := updateDispatch()
	if r, err := updateReply(dir, d.ResourceID, "2.0.0", d); err != nil || r.State != "failed" || r.ErrorCode != "update_failed" {
		t.Fatal(r, err)
	}
	if r, err := updateReply(dir, d.ResourceID, "1.0.0", d); err != nil || r.State != "failed" || r.ErrorCode != "update_failed" {
		t.Fatal("version switch turned a refusal into installation", r, err)
	}
	d.TaskID, d.IdempotencyKey = "next", "next-key"
	if r, err := updateReply(dir, d.ResourceID, "1.0.0", d); err != nil || r.State != "accepted" {
		t.Fatal(r, err)
	}
	if err := os.Remove(filepath.Join(dir, journalName)); err != nil {
		t.Fatal(err)
	}
	if _, err := updateReply(dir, d.ResourceID, "1.0.0", d); err == nil {
		t.Fatal("missing transaction recreated")
	}
	if _, err := os.Stat(filepath.Join(dir, journalName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("started new installation", err)
	}
}

func TestBoundedUpdateHistory(t *testing.T) {
	dir := t.TempDir()
	h := make(updateHistory)
	for i := 0; i < historyLimit+1; i++ {
		r := testReceipt()
		r.Phase, r.Task = "update_rolled_back", fmt.Sprint(i)
		h[r.Task] = r
	}
	if err := h.save(dir); err == nil {
		t.Fatal("unexpired receipt evicted")
	}
	old := h["0"]
	old.Deadline = time.Now().Add(-time.Minute)
	h["0"] = old
	if err := h.save(dir); err != nil {
		t.Fatal(err)
	}
	loaded, err := readUpdateHistory(dir, &receipt{})
	if err != nil || len(loaded) != historyLimit || loaded["0"].Task != "" {
		t.Fatal("invalid retained receipts", len(loaded), err)
	}
	for _, raw := range []string{"null", "{", "{\"other\":{}}"} {
		if err := os.WriteFile(filepath.Join(dir, historyName), []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := readUpdateHistory(dir, &receipt{}); err == nil {
			t.Fatal("corrupt history ignored")
		}
	}
}

func TestUpdateReceiptPrivateFileChecks(t *testing.T) {
	dir := t.TempDir()
	r := testReceipt()
	if err := r.save(dir, "pending"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, journalName)
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := readReceipt(dir); err == nil {
		t.Fatal("public receipt accepted")
	}
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, path+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path+".saved", path); err != nil {
		t.Fatal(err)
	}
	if _, err := readReceipt(dir); err == nil {
		t.Fatal("symlinked receipt accepted")
	}
}

func TestActivationRequiresMatchingSupervisorDecision(t *testing.T) {
	for _, tc := range []struct {
		start, end string
		valid      bool
	}{
		{"trial", "healthy", true}, {"restoring", "update_rolled_back", true},
		{"trial", "restoring", false}, {"trial", "update_rolled_back", false},
		{"trial", "missing", false}, {"trial", "replaced", false},
		{"restoring", "update_rollback_failed", false}, {"restoring", "healthy", false},
	} {
		t.Run(tc.start+"-"+tc.end, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			r := testReceipt()
			if err := r.save(dir, tc.start); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- waitForActivation(ctx, dir) }()
			for {
				if _, err := os.Stat(filepath.Join(dir, ".agent-ready")); err == nil {
					break
				}
				select {
				case err := <-done:
					t.Fatalf("released before marker: %v", err)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				case <-time.After(5 * time.Millisecond):
				}
			}
			var err error
			switch tc.end {
			case "missing":
				err = os.Remove(filepath.Join(dir, journalName))
			case "replaced":
				r.Task = "unrelated"
				err = r.save(dir, "healthy")
			default:
				err = r.save(dir, tc.end)
			}
			if err != nil {
				t.Fatal(err)
			}
			if err = <-done; (err == nil) != tc.valid || errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("decision %s: %v", tc.end, err)
			}
		})
	}
}

func TestActivationDeadlineAndInterruptedBackup(t *testing.T) {
	dir := t.TempDir()
	r := testReceipt()
	r.Deadline = time.Now().Add(-time.Second)
	s := supervisor{dir: dir}
	active := filepath.Join(dir, "viorka-agent")
	if err := os.WriteFile(active, []byte("original"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".agent-next"), []byte("candidate"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := s.activate(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	got, err := readReceipt(dir)
	if err != nil || got.Phase != "update_failed" || got.Diagnostic == nil || got.Diagnostic.Reason != "timeout" {
		t.Fatal(got, err)
	}
	if b, err := os.ReadFile(active); err != nil || string(b) != "original" {
		t.Fatal("switched after expiry", err)
	}
	// Recovery can start after saving the backup but before swapping.
	if err := os.Link(active, active+".previous"); err != nil {
		t.Fatal(err)
	}
	if err := linkReplace(active+".previous", active); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(active + ".link"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("stale rollback hard link", err)
	}
}

func TestSupervisedWorkerCannotBypassActivation(t *testing.T) {
	t.Setenv("VIORKA_SUPERVISED", "1")
	t.Setenv("VIORKA_UPDATE_PHASE", "trial")
	if err := Ready(t.Context()); err == nil {
		t.Fatal("unverified child entered management")
	}
	dir := t.TempDir()
	if err := waitForActivation(t.Context(), dir); err == nil {
		t.Fatal("missing trial presented as steady state")
	}
	if _, err := os.Stat(filepath.Join(dir, ".agent-ready")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("premature readiness", err)
	}
	r := testReceipt()
	if err := r.save(dir, "healthy"); err != nil {
		t.Fatal(err)
	}
	if err := waitForActivation(t.Context(), dir); err == nil {
		t.Fatal("already superseded trial marked ready")
	}
}

func TestLegacyUpgradeBindsFirstMatchingReplay(t *testing.T) {
	dir := t.TempDir()
	d := updateDispatch()
	d.UpdateDelivery = nil
	r := receipt{Task: d.TaskID, Node: d.ResourceID, Deadline: d.DeadlineAt, Target: *d.AgentUpdate}
	if err := r.save(dir, "update_rolled_back"); err != nil {
		t.Fatal(err)
	}
	if replay, err := updateReply(dir, r.Node, "1.0.0", d); err != nil || replay.ErrorCode != "update_rolled_back" {
		t.Fatal(replay, err)
	}
	*d.Attempt++
	if _, err := updateReply(dir, r.Node, "1.0.0", d); err == nil {
		t.Fatal("changed legacy attempt")
	}
	*d.Attempt--
	d.IdempotencyKey = "changed"
	if _, err := updateReply(dir, r.Node, "1.0.0", d); err == nil {
		t.Fatal("changed legacy key")
	}
}

func TestRollbackRejectsUnsafeBackup(t *testing.T) {
	dir := t.TempDir()
	r := testReceipt()
	active := filepath.Join(dir, "viorka-agent")
	if err := os.WriteFile(active, []byte("candidate"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(active, active+".previous"); err != nil {
		t.Fatal(err)
	}
	s := supervisor{dir: dir}
	if err := s.recover(t.Context(), r); err == nil {
		t.Fatal("unsafe backup installed")
	}
	got, err := readReceipt(dir)
	if err != nil || got.Phase != "update_rollback_failed" || got.Diagnostic == nil || got.Diagnostic.Stage != "rollback" {
		t.Fatal(got, err)
	}
	if b, err := os.ReadFile(active); err != nil || string(b) != "candidate" {
		t.Fatal("unsafe backup replaced active binary", err)
	}
}

func TestReadinessRequiresContinuousMatchingPID(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		mark := func(pid string) {
			t.Helper()
			if err := os.WriteFile(filepath.Join(dir, ".agent-ready"), []byte(pid), 0600); err != nil {
				t.Fatal(err)
			}
		}
		w := worker{cmd: &exec.Cmd{Process: &os.Process{Pid: 123}}, done: make(chan error)}
		result := make(chan error, 1)
		mark("123")
		go func() { result <- w.healthy(t.Context(), dir) }()
		time.Sleep(2 * time.Second)
		synctest.Wait()
		mark("456")
		time.Sleep(time.Second)
		synctest.Wait()
		mark("123")
		resumed := time.Now()
		if err := <-result; err != nil || time.Since(resumed) < 3*time.Second {
			t.Fatal("counted a discontinuous readiness interval", time.Since(resumed), err)
		}
	})
}

func TestWindowClosesWhileDrainingOldWorker(t *testing.T) {
	dir := t.TempDir()
	active := filepath.Join(dir, "viorka-agent")
	if err := os.WriteFile(active, []byte("old"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".agent-next"), []byte("new"), 0700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "sleep", "10")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	s := supervisor{dir: dir, worker: &worker{cmd: cmd, done: done}}
	defer func() { s.worker.stop() }()
	r := testReceipt()
	r.Deadline = time.Now().UTC().Add(time.Second)
	go func() {
		err := cmd.Wait()
		// Delay the exit notification as if shutdown were still flushing
		// the ledger. The activation deadline must be checked after stop.
		time.Sleep(time.Until(r.Deadline) + 10*time.Millisecond)
		done <- err
		close(done)
	}()
	if err := s.activate(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	receipt, err := readReceipt(dir)
	if err != nil || receipt.Phase != "update_failed" || receipt.Diagnostic == nil || receipt.Diagnostic.Reason != "timeout" {
		t.Fatal(receipt, err)
	}
	for _, path := range []string{active, active + ".previous"} {
		if b, err := os.ReadFile(path); err != nil || string(b) != "old" {
			t.Fatal("activated after drain", path, err)
		}
	}
}
