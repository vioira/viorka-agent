package updater

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/vioira/viorka-agent/internal/config"
	"github.com/vioira/viorka-agent/internal/network"
	"github.com/vioira/viorka-agent/internal/platform"
	"github.com/vioira/viorka-agent/internal/state"
	agentversion "github.com/vioira/viorka-agent/internal/version"
	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

const installDir = "/root/.viorka-agent"
const journalName = ".agent-update.json"

// Set by the release build from the Ed25519 signing key's public SPKI.
var releasePublicKey string

type receipt struct {
	Attempt    uint64               `json:"attempt,omitempty"`
	Delivery   *v1.UpdateDelivery   `json:"delivery,omitempty"`
	Diagnostic *v1.UpdateDiagnostic `json:"diagnostic,omitempty"`
	Task       string               `json:"task"`
	Node       string               `json:"node"`
	Target     v1.AgentUpdate       `json:"target"`
	Deadline   time.Time            `json:"deadline"`
	Phase      string               `json:"phase"`
}

func (r receipt) validate() error {
	switch r.Phase {
	case "pending", "trial", "restoring", "healthy", "update_failed", "update_rolled_back", "update_rollback_failed":
	default:
		return errors.New("invalid update phase")
	}
	// Receipts from before delivery support did not store an attempt.
	if !r.Target.Valid() || r.Task == "" || len(r.Task) > 128 || r.Node == "" || r.Deadline.IsZero() ||
		r.Delivery != nil && (r.Attempt == 0 || !v1.ValidUpdateProxy(r.Delivery.Proxy)) ||
		r.Diagnostic != nil && !r.Diagnostic.Valid() {
		return errors.New("invalid update journal")
	}
	return nil
}

func (r receipt) save(dir, phase string) error {
	r.Phase = phase
	if err := r.validate(); err != nil {
		return err
	}
	return state.WriteFile(dir, journalName, r)
}
func readReceipt(dir string) (r receipt, err error) {
	b, err := os.ReadFile(filepath.Join(dir, journalName))
	if errors.Is(err, os.ErrNotExist) {
		return r, nil
	}
	if err != nil {
		return r, err
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return r, err
	}
	// Older supervisors recorded any three-digit response. Recover only
	// this terminal download failure in memory and retain the original file.
	if d := r.Diagnostic; r.Phase == "update_failed" && d != nil && d.Reason == "http" &&
		(d.Stage == "download_signature" || d.Stage == "download_binary") &&
		d.HttpStatus != nil && *d.HttpStatus <= 999 && !d.Valid() {
		r.Diagnostic = downloadFailure(d.Stage, assetHTTPError(*d.HttpStatus))
	}
	return r, r.validate()
}
func publicKey() (ed25519.PublicKey, error) {
	b, err := base64.StdEncoding.DecodeString(releasePublicKey)
	if err != nil {
		return nil, err
	}
	key, err := x509.ParsePKIXPublicKey(b)
	if err != nil {
		return nil, err
	}
	k, ok := key.(ed25519.PublicKey)
	if !ok {
		return nil, errors.New("invalid release key")
	}
	return k, nil
}
func SignedBuild() bool { _, err := publicKey(); return err == nil }

func DirectService() bool { return directService }

func Managed() bool {
	if runtime.GOOS != "linux" || os.Geteuid() != 0 || !SignedBuild() || platform.ProbeOnly() {
		return false
	}
	if os.Getenv("VIORKA_SUPERVISED") != "1" {
		return DirectService()
	}
	parent, err := os.Readlink("/proc/" + strconv.Itoa(os.Getppid()) + "/exe")
	return err == nil && parent == installDir+"/viorka-agent-supervisor"
}
func CanUpdate(ctx context.Context) bool {
	if !Managed() {
		return false
	}
	bounded, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	return serviceMatches(bounded)
}
func Ready() error {
	if !Managed() {
		return nil
	}
	return state.WriteFile(installDir, ".agent-ready", os.Getpid())
}

// WaitForActivation follows Ready: a trial worker must report readiness to
// its supervisor before it can wait to publish persistent engine helpers.
func WaitForActivation(ctx context.Context) error {
	if !Managed() || DirectService() {
		return nil
	}
	bounded, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	return waitForActivation(bounded, installDir)
}

func waitForActivation(ctx context.Context, dir string) error {
	for {
		r, err := readReceipt(dir)
		if err != nil || r.Phase != "trial" && r.Phase != "restoring" {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func UpdateReply(node string, d v1.TaskDispatch) (v1.TaskReply, error) {
	if !Managed() {
		return v1.TaskReply{}, errors.New("unsupported installation")
	}
	return updateReply(installDir, node, agentversion.Version, d)
}
func updateReply(dir, node, current string, d v1.TaskDispatch) (v1.TaskReply, error) {
	var reply v1.TaskReply
	if d.UpdateDelivery != nil && !v1.ValidUpdateProxy(d.UpdateDelivery.Proxy) || d.Operation != v1.AgentUpdateOperation || d.Engine != nil || d.TrafficCalibration != nil || d.ConfigSHA256 != "" || d.ResourceID != node || d.ResourceKind != "node" || d.Attempt == nil || *d.Attempt == 0 || d.TaskID == "" || len(d.TaskID) > 128 || d.IdempotencyKey == "" || len(d.IdempotencyKey) > 128 || d.AgentUpdate == nil || !d.AgentUpdate.Valid() || d.DeadlineAt.IsZero() || time.Until(d.DeadlineAt) > 11*time.Minute {
		return reply, errors.New("invalid update dispatch")
	}
	reply = v1.TaskReply{TaskID: d.TaskID, Attempt: *d.Attempt, ResourceID: node, State: "accepted"}
	r, err := readReceipt(dir)
	if err != nil {
		return reply, err
	}
	if r.Task == d.TaskID {
		if (r.Attempt != 0 && r.Attempt != *d.Attempt) || !sameDelivery(r.Delivery, d.UpdateDelivery) || r.Node != node || r.Target != *d.AgentUpdate || !r.Deadline.Equal(d.DeadlineAt) {
			return reply, errors.New("update identity mismatch")
		}
		return r.reply(current, *d.Attempt)
	}
	if r.Phase == "pending" || r.Phase == "trial" || r.Phase == "restoring" {
		return reply, errors.New("another update is active")
	}
	if time.Now().After(d.DeadlineAt) || !d.AgentUpdate.NewerThan(current) {
		reply.State = "failed"
		reply.ErrorCode = "update_failed"
		if time.Now().After(d.DeadlineAt) {
			reply.ErrorCode = "deadline_exceeded"
		} else if d.UpdateDelivery != nil {
			reply.UpdateDiagnostic = &v1.UpdateDiagnostic{Stage: "prepare", Reason: "version"}
		}
		reply.AgentUpdate = d.AgentUpdate
		return reply, nil
	}
	r = receipt{Attempt: *d.Attempt, Delivery: d.UpdateDelivery, Task: d.TaskID, Node: node, Target: *d.AgentUpdate, Deadline: d.DeadlineAt}
	return reply, r.save(dir, "pending")
}

func (r receipt) reply(current string, attempt uint64) (v1.TaskReply, error) {
	reply := v1.TaskReply{TaskID: r.Task, Attempt: attempt, ResourceID: r.Node, State: "accepted"}
	switch r.Phase {
	case "pending", "trial", "restoring":
		return reply, nil
	case "healthy":
		// The trial succeeded, but a local switch may have superseded it
		// before delivery. Preserve the receipt and attest only the running build.
		if strings.TrimPrefix(current, "v") != strings.TrimPrefix(r.Target.Version, "v") {
			reply.State, reply.ErrorCode = "failed", "update_failed"
			if r.Delivery != nil {
				reply.UpdateDiagnostic = &v1.UpdateDiagnostic{Stage: "check_version", Reason: "version"}
			}
		} else {
			reply.State = "succeeded"
		}
	case "update_failed", "update_rolled_back", "update_rollback_failed":
		reply.State = "failed"
		reply.ErrorCode = r.Phase
		if r.Delivery != nil {
			reply.UpdateDiagnostic = r.Diagnostic
		}
	default:
		return reply, errors.New("invalid update phase")
	}
	reply.AgentUpdate = &r.Target
	return reply, nil
}
func sameDelivery(a, b *v1.UpdateDelivery) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// CompletedUpdate only reads the journal. A disappearing receipt must never
// turn a completion check into a new installation.
func CompletedUpdate(node, task string) (*v1.TaskReply, error) {
	r, err := readReceipt(installDir)
	if err != nil {
		return nil, err
	}
	if r.Task != task || r.Node != node || r.Attempt == 0 || r.Delivery == nil {
		return nil, nil
	}
	reply, err := r.reply(agentversion.Version, r.Attempt)
	if err != nil || reply.State == "accepted" {
		return nil, err
	}
	return &reply, nil
}

func download(ctx context.Context, client *http.Client, url string, limit int64, out io.Writer) error {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return err
	}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return assetHTTPError(res.StatusCode)
	}
	n, err := io.Copy(out, io.LimitReader(res.Body, limit+1))
	if err != nil {
		return err
	}
	if n > limit {
		return errAssetTooLarge
	}
	return nil
}
func prepare(ctx context.Context, dir string, r receipt) error {
	cfg, err := config.LoadFile(filepath.Join(dir, "agent.json"))
	if err != nil {
		return err
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	dns := network.NewDNS(cfg.DNSFallbackServers)
	transport.DialContext = dns.DialContext
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, CheckRedirect: releaseRedirect}
	if r.Delivery != nil && r.Delivery.Proxy != "" {
		client.CheckRedirect = proxyTransport(transport, dns, r.Delivery.Proxy)
	}
	return prepareAsset(ctx, dir, r, client)
}
func releaseRedirect(req *http.Request, via []*http.Request) error {
	if len(via) > 3 || req.URL.Scheme != "https" || req.URL.User != nil || req.URL.Host != "release-assets.githubusercontent.com" {
		return errUpdateRedirect
	}
	return nil
}
func prepareAsset(ctx context.Context, dir string, r receipt, client *http.Client) error {
	key, err := publicKey()
	if err != nil {
		return err
	}
	asset := "viorka-agent-linux-" + runtime.GOARCH
	base := "https://github.com/vioira/viorka-agent/releases/download/" + r.Target.Version + "/" + asset
	if r.Delivery != nil && r.Delivery.Proxy != "" {
		base = r.Delivery.Proxy + "/" + base
	}
	var sig strings.Builder
	if err = download(ctx, client, base+".sig", ed25519.SignatureSize, &sig); err != nil {
		return preparationFailure{downloadFailure("download_signature", err)}
	}
	manifest := r.Target.Version + "\n" + asset + "\n" + r.Target.SHA256 + "\n"
	if !ed25519.Verify(key, []byte(manifest), []byte(sig.String())) {
		return failedAt("verify_signature", "invalid")
	}
	// One partial per installation bounds leftover downloads after a power loss.
	partial := filepath.Join(dir, ".agent-next.partial")
	if err = os.Remove(partial); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(partial, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	h := sha256.New()
	if err = download(ctx, client, base, 128<<20, io.MultiWriter(f, h)); err != nil {
		return preparationFailure{downloadFailure("download_binary", err)}
	}
	if hex.EncodeToString(h.Sum(nil)) != r.Target.SHA256 {
		return failedAt("verify_digest", "invalid")
	}
	if err = f.Chmod(0700); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	b, err := exec.CommandContext(ctx, f.Name(), "version").Output()
	if err != nil || strings.TrimSpace(string(b)) != "viorka-agent "+strings.TrimPrefix(r.Target.Version, "v")+" (linux/"+runtime.GOARCH+")" {
		return failedAt("check_version", "invalid")
	}
	if err = exec.CommandContext(ctx, f.Name(), "config-check", "--config", filepath.Join(dir, "agent.json")).Run(); err != nil {
		return failedAt("check_config", "invalid")
	}
	return os.Rename(f.Name(), filepath.Join(dir, ".agent-next"))
}
