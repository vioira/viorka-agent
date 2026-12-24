//go:build !windows

package updater

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/vioira/viorka-agent/internal/network"
	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

func testReceipt() receipt {
	return receipt{Task: "task-1", Node: "node-1", Deadline: time.Now().UTC().Add(time.Minute), Target: v1.AgentUpdate{Version: "v2.0.0", SHA256: strings.Repeat("a", 64)}}
}
func TestUpdateReceiptReplay(t *testing.T) {
	dir := t.TempDir()
	r := testReceipt()
	attempt := uint64(1)
	d := v1.TaskDispatch{TaskID: r.Task, Operation: v1.AgentUpdateOperation, AgentUpdate: &r.Target, Attempt: &attempt, ResourceKind: "node", ResourceID: r.Node, DeadlineAt: r.Deadline, IdempotencyKey: "manual-key"}
	for i := 0; i < 2; i++ {
		got, err := updateReply(dir, r.Node, "1.0.0", d)
		if err != nil || got.State != "accepted" {
			t.Fatal(got, err)
		}
	}
	d.AgentUpdate = &v1.AgentUpdate{Version: "v3.0.0", SHA256: r.Target.SHA256}
	if _, err := updateReply(dir, r.Node, "1.0.0", d); err == nil {
		t.Fatal("mismatched target accepted")
	}
	d.AgentUpdate = &r.Target
	for _, phase := range []string{"update_rolled_back", "update_rollback_failed", "healthy"} {
		if err := r.save(dir, phase); err != nil {
			t.Fatal(err)
		}
		got, err := updateReply(dir, r.Node, "2.0.0", d)
		if err != nil || got.AgentUpdate == nil || *got.AgentUpdate != r.Target {
			t.Fatal(got, err)
		}
		if phase == "healthy" && got.State != "succeeded" || phase != "healthy" && (got.State != "failed" || got.ErrorCode != phase) {
			t.Fatal(got)
		}
	}
}

func TestOfflineUpdateAfterManualSwitch(t *testing.T) {
	for _, delivery := range []*v1.UpdateDelivery{nil, {}} {
		dir := t.TempDir()
		r := testReceipt()
		r.Delivery, r.Attempt = delivery, 2
		r.Deadline = time.Now().UTC().Add(-time.Minute)
		if err := r.save(dir, "healthy"); err != nil {
			t.Fatal(err)
		}
		d := v1.TaskDispatch{TaskID: r.Task, Operation: v1.AgentUpdateOperation, AgentUpdate: &r.Target, UpdateDelivery: delivery,
			Attempt: &r.Attempt, ResourceKind: "node", ResourceID: r.Node, DeadlineAt: r.Deadline, IdempotencyKey: "key"}
		for _, version := range []string{"2.0.0", "3.0.0", "1.0.0", "v2.0.0"} {
			got, err := updateReply(dir, r.Node, version, d)
			if err != nil || got.TaskID != r.Task || got.ResourceID != r.Node || got.Attempt != r.Attempt || got.AgentUpdate == nil || *got.AgentUpdate != r.Target {
				t.Fatalf("running %s: %+v %v", version, got, err)
			}
			if strings.TrimPrefix(version, "v") == "2.0.0" {
				if got.State != "succeeded" || got.ErrorCode != "" || got.UpdateDiagnostic != nil {
					t.Fatal("matching version", got)
				}
			} else if got.State != "failed" || got.ErrorCode != "update_failed" ||
				(delivery == nil) != (got.UpdateDiagnostic == nil) ||
				got.UpdateDiagnostic != nil && (!got.UpdateDiagnostic.Valid() || got.UpdateDiagnostic.Reason != "version") {
				t.Fatal("manual version change", got)
			}
		}
		if saved, err := readReceipt(dir); err != nil || saved.Phase != "healthy" || saved.Target != r.Target {
			t.Fatal("historical result changed", saved, err)
		}
	}
}

func TestSignedCandidate(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	oldKey := releasePublicKey
	t.Cleanup(func() { releasePublicKey = oldKey })
	releasePublicKey = base64.StdEncoding.EncodeToString(der)
	r := testReceipt()
	asset := "viorka-agent-linux-" + runtime.GOARCH
	binary := "#!/bin/sh\ncase \"$1\" in version) echo 'viorka-agent 2.0.0 (linux/" + runtime.GOARCH + ")';; update-supervisor) echo agent.update.v1;; config-check) exit 0;; *) exit 1;; esac\n"
	digest := sha256.Sum256([]byte(binary))
	r.Target.SHA256 = hex.EncodeToString(digest[:])
	signature := string(ed25519.Sign(priv, []byte(r.Target.Version+"\n"+asset+"\n"+r.Target.SHA256+"\n")))
	for _, scenario := range []string{"ok", "via proxy", "proxy unavailable", "bad signature", "bad binary", "missing update support"} {
		t.Run(scenario, func(t *testing.T) {
			dir := t.TempDir()
			candidate := r
			body, sig := binary, signature
			if scenario == "missing update support" {
				body = strings.Replace(body, "echo agent.update.v1", "exit 1", 1)
				sum := sha256.Sum256([]byte(body))
				candidate.Target.SHA256 = hex.EncodeToString(sum[:])
				sig = string(ed25519.Sign(priv, []byte(candidate.Target.Version+"\n"+asset+"\n"+candidate.Target.SHA256+"\n")))
			}
			if scenario == "via proxy" || scenario == "proxy unavailable" {
				candidate.Delivery = &v1.UpdateDelivery{Proxy: "https://mirror.example.com/github"}
			}
			client := &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
				if candidate.Delivery != nil && !strings.HasPrefix(req.URL.String(), candidate.Delivery.Proxy+"/https://github.com/vioira/viorka-agent/releases/download/"+r.Target.Version+"/"+asset) {
					t.Fatalf("unexpected proxy request %s", req.URL)
				}
				if scenario == "proxy unavailable" {
					return &http.Response{StatusCode: 502, Body: io.NopCloser(strings.NewReader(""))}, nil
				}
				b := body
				if strings.HasSuffix(req.URL.Path, ".sig") {
					b = sig
					if scenario == "bad signature" {
						b = strings.Repeat("x", 64)
					}
				} else if scenario == "bad binary" {
					b += "changed"
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(b))}, nil
			})}
			err := prepareAsset(context.Background(), dir, candidate, client)
			if scenario == "proxy unavailable" {
				var failure preparationFailure
				if !errors.As(err, &failure) || failure.detail.Stage != "download_signature" || failure.detail.HttpStatus == nil || *failure.detail.HttpStatus != 502 {
					t.Fatal(err)
				}
			}
			if (err == nil) != (scenario == "ok" || scenario == "via proxy") {
				t.Fatal(err)
			}
			_, err = os.Stat(filepath.Join(dir, ".agent-next"))
			if (err == nil) != (scenario == "ok" || scenario == "via proxy") {
				t.Fatal("unverified file staged", err)
			}
		})
	}
}
func TestContainerCandidateRequiresContainerSupport(t *testing.T) {
	t.Setenv("VIORKA_CONTAINER_UPDATE", "1")
	bin := filepath.Join(t.TempDir(), "viorka-agent")
	for _, tc := range []struct {
		script string
		ok     bool
	}{
		{"echo agent.update.v1", false},
		{"echo container.update.v1; exit 2", false},
		{"[ \"$1 $2\" = 'update-supervisor --container' ] && echo container.update.v1", true},
	} {
		if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+tc.script+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
		if supportsSupervisor(t.Context(), bin) != tc.ok {
			t.Fatal("unexpected support for", tc.script)
		}
	}
}

func TestActivationRecovery(t *testing.T) {
	for _, scenario := range []string{"healthy", "startup failure", "interrupted trial", "interrupted restore", "rollback failure"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			r := testReceipt()
			s := supervisor{dir: dir}
			defer func() { s.worker.stop() }()
			// Distinct binaries must each be started in the expected phase.
			workerFor := func(phase string) []byte {
				return []byte("#!/bin/sh\n[ \"$VIORKA_UPDATE_PHASE\" = " + phase + " ] || exit 2\necho $$ > .agent-ready\nexec sleep 60\n")
			}
			bad := []byte("#!/bin/sh\nexit 1\n")
			current := workerFor("restoring")
			if scenario == "rollback failure" {
				current = bad
			}
			active := filepath.Join(dir, "viorka-agent")
			if err := os.WriteFile(active, current, 0700); err != nil {
				t.Fatal(err)
			}
			next := bad
			if scenario == "healthy" {
				next = workerFor("trial")
			}
			if err := os.WriteFile(filepath.Join(dir, ".agent-next"), next, 0700); err != nil {
				t.Fatal(err)
			}
			var err error
			switch scenario {
			case "interrupted trial", "interrupted restore":
				phase := "trial"
				if err := os.Link(active, active+".previous"); err != nil {
					t.Fatal(err)
				}
				if scenario == "interrupted trial" {
					if err := os.Rename(filepath.Join(dir, ".agent-next"), active); err != nil {
						t.Fatal(err)
					}
				} else {
					// The old binary was linked back just before power loss.
					// Recovery must verify it again, even outside the window.
					phase = "restoring"
					r.Deadline = time.Now().UTC().Add(-time.Minute)
					r.Diagnostic = &v1.UpdateDiagnostic{Stage: "activate", Reason: "start"}
				}
				if err := r.save(dir, phase); err != nil {
					t.Fatal(err)
				}
				saved, readErr := readReceipt(dir)
				if readErr != nil || saved.Phase != phase {
					t.Fatal(saved, readErr)
				}
				err = s.recover(ctx, saved)
			default:
				err = s.activate(ctx, r)
			}
			if (err != nil) != (scenario == "rollback failure") {
				t.Fatal(err)
			}
			got, err := readReceipt(dir)
			if err != nil {
				t.Fatal(err)
			}
			want := "update_rolled_back"
			if scenario == "healthy" {
				want = "healthy"
			} else if scenario == "rollback failure" {
				want = "update_rollback_failed"
			}
			if got.Phase != want {
				t.Fatalf("phase %q, want %q", got.Phase, want)
			}
			if scenario == "interrupted restore" && (got.Diagnostic == nil || *got.Diagnostic != *r.Diagnostic) {
				t.Fatal("lost the original reason for rollback", got)
			}
			expected := current
			if scenario == "healthy" {
				expected = next
			}
			if b, err := os.ReadFile(active); err != nil || !bytes.Equal(b, expected) {
				t.Fatal("unexpected installed binary", err)
			}
			if b, err := os.ReadFile(active + ".previous"); err != nil || !bytes.Equal(b, current) {
				t.Fatal("previous binary was overwritten", err)
			}
			if _, err := os.Lstat(active + ".link"); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("leftover recovery link", err)
			}
		})
	}
}

func TestProxyFailureReceipt(t *testing.T) {
	dir := t.TempDir()
	r := testReceipt()
	attempt := uint64(1)
	d := v1.TaskDispatch{TaskID: r.Task, Operation: v1.AgentUpdateOperation, AgentUpdate: &r.Target, UpdateDelivery: &v1.UpdateDelivery{Proxy: "https://mirror.example.com/releases"}, Attempt: &attempt, ResourceID: r.Node, ResourceKind: "node", DeadlineAt: r.Deadline, IdempotencyKey: "upgrade"}
	if reply, err := updateReply(dir, r.Node, "1.0.0", d); err != nil || reply.State != "accepted" {
		t.Fatal(reply, err)
	}
	saved, err := readReceipt(dir)
	if err != nil || saved.Delivery == nil || saved.Delivery.Proxy != d.UpdateDelivery.Proxy {
		t.Fatal(saved, err)
	}
	diagnostic := downloadFailure("download_binary", assetHTTPError(502))
	saved.Diagnostic = diagnostic
	if err = saved.save(dir, "update_failed"); err != nil {
		t.Fatal(err)
	}
	got, err := updateReply(dir, r.Node, "1.0.0", d)
	if err != nil || got.State != "failed" || got.UpdateDiagnostic == nil || *got.UpdateDiagnostic.HttpStatus != 502 {
		t.Fatal(got, err)
	}
	d.UpdateDelivery = &v1.UpdateDelivery{}
	if _, err = updateReply(dir, r.Node, "1.0.0", d); err == nil {
		t.Fatal("changed proxy accepted on replay")
	}
}

func TestDownloadFailureReceiptStatus(t *testing.T) {
	dir := t.TempDir()
	r := testReceipt()
	for _, stage := range []string{"download_signature", "download_binary"} {
		for _, code := range []int{0, 99, 100, 502, 599, 600, 999} {
			client := &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: code, Body: http.NoBody}, nil
			})}
			err := download(t.Context(), client, "https://example.com/asset", 64, io.Discard)
			if err == nil {
				t.Fatalf("accepted response %d", code)
			}
			r.Diagnostic = downloadFailure(stage, err)
			if err := r.save(dir, "update_failed"); err != nil {
				t.Fatalf("%s %d: %v", stage, code, err)
			}
			got, err := readReceipt(dir)
			d := got.Diagnostic
			if err != nil || got.Phase != "update_failed" || d == nil || d.Stage != stage || !d.Valid() {
				t.Fatalf("%s %d: %+v, %v", stage, code, got, err)
			}
			if code >= 100 && code <= 599 {
				if d.Reason != "http" || d.HttpStatus == nil || *d.HttpStatus != uint64(code) {
					t.Fatalf("lost HTTP %d: %+v", code, d)
				}
			} else if d.Reason != "network" || d.HttpStatus != nil {
				t.Fatalf("invalid response %d: %+v", code, d)
			}
		}
	}
}

func TestLegacyDownloadFailureReceipt(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, journalName)
	r := testReceipt()
	r.Attempt, r.Delivery, r.Phase = 1, &v1.UpdateDelivery{}, "update_failed"
	code := uint64(600)
	r.Diagnostic = &v1.UpdateDiagnostic{Stage: "download_binary", Reason: "http", HttpStatus: &code}
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0600); err != nil {
		t.Fatal(err)
	}
	d := v1.TaskDispatch{TaskID: r.Task, Operation: v1.AgentUpdateOperation, AgentUpdate: &r.Target, UpdateDelivery: r.Delivery, Attempt: &r.Attempt, ResourceID: r.Node, ResourceKind: "node", DeadlineAt: r.Deadline, IdempotencyKey: "upgrade"}
	got, err := updateReply(dir, r.Node, "1.0.0", d)
	if err != nil || got.State != "failed" || got.ErrorCode != r.Phase || got.AgentUpdate == nil || *got.AgentUpdate != r.Target ||
		got.UpdateDiagnostic == nil || got.UpdateDiagnostic.Reason != "network" || !got.UpdateDiagnostic.Valid() {
		t.Fatal(got, err)
	}
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(after, b) {
		t.Fatal("legacy receipt replaced", err)
	}
}

func TestRejectInvalidUpdateReceipt(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, journalName)
	code := uint64(600)
	for _, phase := range []string{"pending", "trial", "restoring", "healthy", "update_failed", "unknown"} {
		r := testReceipt()
		r.Phase = phase
		if phase != "unknown" {
			r.Diagnostic = &v1.UpdateDiagnostic{Stage: "download_signature", Reason: "http", HttpStatus: &code}
		}
		if err := r.save(dir, phase); err == nil {
			t.Fatalf("wrote invalid receipt in %s", phase)
		}
		if phase == "update_failed" {
			r.Target.SHA256 = ""
		}
		b, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, b, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := readReceipt(dir); err == nil {
			t.Fatalf("accepted corrupt journal in %s", phase)
		}
		if after, err := os.ReadFile(path); err != nil || !bytes.Equal(after, b) {
			t.Fatal("corrupt receipt replaced", err)
		}
	}
}

func TestUpdateProxyBoundaries(t *testing.T) {
	for _, prefix := range []string{"https://user:secret@mirror.example.com", "http://mirror.example.com", "https://mirror.example.com/?key=secret", "https://127.0.0.1", "https://mirror.example.com/a/../b", "https://mirror.example.com:65536"} {
		if v1.ValidUpdateProxy(prefix) {
			t.Fatalf("invalid update proxy accepted: %s", prefix)
		}
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	redirects := proxyTransport(tr, network.NewDNS(nil), "https://mirror.example.com/prefix")
	for _, target := range []string{"127.0.0.1:443", "[::1]:443", "169.254.169.254:443"} {
		conn, err := tr.DialContext(context.Background(), "tcp", target)
		if conn != nil {
			conn.Close()
		}
		if !errors.Is(err, errUpdateAddress) {
			t.Fatal("non-public destination", target, err)
		}
	}
	for _, test := range []struct {
		url     string
		allowed bool
	}{
		{"https://mirror.example.com/file", true}, {"https://release-assets.githubusercontent.com/file", true},
		{"https://other.example.com/file", false}, {"http://mirror.example.com/file", false},
		{"https://user@mirror.example.com/file", false},
	} {
		req, err := http.NewRequest("GET", test.url, nil)
		if err != nil {
			t.Fatal(err)
		}
		if (redirects(req, nil) == nil) != test.allowed {
			t.Fatal(test.url)
		}
	}
}

func TestWaitForActivation(t *testing.T) {
	dir := t.TempDir()
	r := testReceipt()
	for _, phase := range []string{"trial", "restoring", "healthy", "update_rolled_back"} {
		if err := r.save(dir, phase); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		err := waitForActivation(ctx, dir)
		cancel()
		if phase == "trial" || phase == "restoring" {
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("published during %s: %v", phase, err)
			}
		} else if err != nil {
			t.Fatalf("%s: %v", phase, err)
		}
	}
}
