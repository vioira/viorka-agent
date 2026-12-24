package updater

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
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
	managed "github.com/vioira/viorka-agent/internal/runtime"
	"github.com/vioira/viorka-agent/internal/state"
	agentversion "github.com/vioira/viorka-agent/internal/version"
	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

const installDir = "/root/.viorka-agent"
const supervisorPath = installDir + "/viorka-agent-supervisor"
const journalName = ".agent-update.json"
const maxBinarySize = 128 << 20

// Installer-local probe. Older signed releases support --supported but cannot
// run behind a container supervisor, even when the installer is up to date.
const ContainerUpdateSupport = "container.update.v1"

func containerUpdate() bool { return os.Getenv("VIORKA_CONTAINER_UPDATE") == "1" }

// Set by the release build from the Ed25519 signing key's public SPKI.
var releasePublicKey string

type receipt struct {
	KeySHA256  string               `json:"key_sha256,omitempty"`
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
	if !r.Target.Valid() || r.Task == "" || len(r.Task) > 128 || r.Node == "" || len(r.Node) > 128 || r.Deadline.IsZero() ||
		r.KeySHA256 != "" && (r.Attempt == 0 || !v1.ValidEngineReleaseDigest(r.KeySHA256)) ||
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
	err = state.ReadUpdateFile(dir, journalName, &r)
	if errors.Is(err, os.ErrNotExist) {
		return r, nil
	}
	if err != nil {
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
	if os.Geteuid() != 0 || !SignedBuild() || !platform.SupportsUpdateSupervisor() {
		return false
	}
	if os.Getenv("VIORKA_SUPERVISED") != "1" {
		return DirectService()
	}
	if containerUpdate() {
		return managed.ContainerSupervisorMatches()
	}
	parent, err := os.Readlink("/proc/" + strconv.Itoa(os.Getppid()) + "/exe")
	return err == nil && parent == supervisorPath
}
func CanUpdate(ctx context.Context) bool {
	return Managed() && checkUpdateService(ctx)
}

func checkUpdateService(ctx context.Context) bool {
	bounded, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if !serviceMatches(bounded) {
		return false
	}
	// The direct service outlives the launcher. Its on-disk copy may have
	// been damaged or replaced by a legacy build since the last start.
	return !DirectService() || !platform.IsProcd() || supportsSupervisor(bounded, supervisorPath)
}

func supportsSupervisor(ctx context.Context, path string) bool {
	flag, expected := "--supported", v1.AgentUpdateCapability
	if containerUpdate() {
		flag, expected = "--container", ContainerUpdateSupport
	}
	b, err := exec.CommandContext(ctx, path, "update-supervisor", flag).Output()
	return err == nil && strings.TrimSpace(string(b)) == expected
}

// Ready reports the local PID before waiting for a supervisor decision.
// A trial or restoration may only publish state after its own commit.
func Ready(ctx context.Context) error {
	if !Managed() {
		// A candidate with missing signing metadata or an unrecognized
		// launcher must not fall through to ordinary management mode.
		if os.Getenv("VIORKA_SUPERVISED") == "1" {
			return errors.New("unverified supervised Agent")
		}
		return nil
	}
	if DirectService() {
		return state.WriteFile(installDir, ".agent-ready", os.Getpid())
	}
	bounded, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	return waitForActivation(bounded, installDir)
}

func waitForActivation(ctx context.Context, dir string) error {
	expected, err := readReceipt(dir)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Older supervisors only set VIORKA_SUPERVISED. New launchers also
	// identify the phase so a missing receipt cannot bypass the barrier.
	if phase := os.Getenv("VIORKA_UPDATE_PHASE"); phase != "" && expected.Phase != phase {
		return errors.New("missing or superseded update phase")
	}
	if err := state.WriteFile(dir, ".agent-ready", os.Getpid()); err != nil {
		return err
	}
	if expected.Phase != "trial" && expected.Phase != "restoring" {
		return nil
	}
	want := "healthy"
	if expected.Phase == "restoring" {
		want = "update_rolled_back"
	}
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
			r, err := readReceipt(dir)
			if err != nil {
				return err
			}
			if !expected.sameIntent(r) || r.Attempt != expected.Attempt || r.KeySHA256 != expected.KeySHA256 {
				return errors.New("update changed during activation")
			}
			if r.Phase == want {
				return ctx.Err()
			}
			if r.Phase != expected.Phase {
				return errors.New("update activation not committed")
			}
		}
	}
}

func UpdateReply(ctx context.Context, node string, d v1.TaskDispatch) (v1.TaskReply, error) {
	// Recheck the service before accepting a handoff on a long-lived session.
	recheck := containerUpdate() || DirectService() && platform.IsProcd()
	if !Managed() || recheck && !checkUpdateService(ctx) {
		return v1.TaskReply{}, errors.New("unsupported installation")
	}
	reply, err := updateReply(installDir, node, agentversion.Version, d)
	if err == nil && reply.State == "accepted" && containerUpdate() {
		if err := managed.NotifyContainerSupervisor(); err != nil {
			return v1.TaskReply{}, fmt.Errorf("notify container supervisor: %w", err)
		}
	}
	return reply, err
}
func updateReply(dir, node, current string, d v1.TaskDispatch) (v1.TaskReply, error) {
	var reply v1.TaskReply
	if node == "" || len(node) > 128 || d.Operation != v1.AgentUpdateOperation || d.ResourceID != node || d.ResourceKind != "node" ||
		d.CertificateSync != nil || d.CertificateInspect != nil || d.Engine != nil || d.TrafficCalibration != nil || d.ConfigSHA256 != "" ||
		d.Attempt == nil || *d.Attempt == 0 || d.TaskID == "" || len(d.TaskID) > 128 || d.IdempotencyKey == "" || len(d.IdempotencyKey) > 128 ||
		d.UpdateDelivery != nil && !v1.ValidUpdateProxy(d.UpdateDelivery.Proxy) || d.AgentUpdate == nil || !d.AgentUpdate.Valid() ||
		d.DeadlineAt.IsZero() || time.Until(d.DeadlineAt) > 11*time.Minute {
		return reply, errors.New("invalid update dispatch")
	}
	reply = v1.TaskReply{TaskID: d.TaskID, Attempt: *d.Attempt, ResourceID: node, State: "accepted"}
	r, err := readReceipt(dir)
	if err != nil {
		return reply, err
	}
	key := sha256.Sum256([]byte(d.IdempotencyKey))
	request := receipt{Attempt: *d.Attempt, KeySHA256: hex.EncodeToString(key[:]), Delivery: d.UpdateDelivery,
		Task: d.TaskID, Node: node, Target: *d.AgentUpdate, Deadline: d.DeadlineAt, Phase: "pending"}
	history, err := readUpdateHistory(dir, &r)
	if err != nil {
		return reply, err
	}
	for task, old := range history {
		if old.Node == node && old.KeySHA256 == request.KeySHA256 && task != request.Task {
			return reply, errors.New("update key reused with different task")
		}
	}
	if old, ok := history[d.TaskID]; ok {
		if !old.sameIntent(request) {
			return reply, errors.New("update identity mismatch")
		}
		if old.active() && r.Task != d.TaskID {
			return reply, errors.New("missing active update receipt")
		}
		if old.KeySHA256 == "" {
			// Bind the first matching replay of a pre-key receipt without
			// rewriting the supervisor's state machine.
			old.KeySHA256, old.Attempt = request.KeySHA256, request.Attempt
			history[old.Task] = old
			if err := history.save(dir); err != nil {
				return reply, err
			}
		}
		return old.reply(current, *d.Attempt)
	}
	if r.active() {
		return reply, errors.New("another update is active")
	}
	if !time.Now().Before(d.DeadlineAt) {
		reply.State, reply.ErrorCode, reply.AgentUpdate = "failed", "deadline_exceeded", d.AgentUpdate
		return reply, nil
	}
	if !d.AgentUpdate.NewerThan(current) {
		request.Phase = "update_failed"
		if d.UpdateDelivery != nil {
			request.Diagnostic = &v1.UpdateDiagnostic{Stage: "prepare", Reason: "version"}
		}
	}
	history[request.Task] = request
	if err := history.save(dir); err != nil {
		return reply, err
	}
	if !request.active() {
		return request.reply(current, *d.Attempt)
	}
	return reply, request.save(dir, "pending")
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
	return completedUpdate(installDir, node, task, agentversion.Version)
}

func completedUpdate(dir, node, task, version string) (*v1.TaskReply, error) {
	r, err := readReceipt(dir)
	if err != nil {
		return nil, err
	}
	if r.Task != task {
		// A more recent manual update may have superseded the requested
		// transaction while the Panel was waiting for a late receipt.
		history, err := readUpdateHistory(dir, &r)
		if err != nil {
			return nil, err
		}
		r = history[task]
	}
	if r.Task != task || r.Node != node || r.Attempt == 0 || r.Delivery == nil || r.active() {
		return nil, nil
	}
	reply, err := r.reply(version, r.Attempt)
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
	if res.ContentLength > limit {
		return errAssetTooLarge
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
	limit := int64(maxBinarySize)
	procd := platform.IsProcd()
	if procd || containerUpdate() {
		// Interrupted downloads are never reused. Reclaim the old staging
		// file before checking flash space, keeping the rollback copy intact.
		if err = os.Remove(filepath.Join(dir, ".agent-next")); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		available, err := updateSpace(dir)
		if err != nil || available <= 0 {
			return failedAt("prepare", "io")
		}
		limit = min(limit, available)
	}
	f, err := os.OpenFile(partial, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	h := sha256.New()
	if err = download(ctx, client, base, limit, io.MultiWriter(f, h)); err != nil {
		if limit < maxBinarySize && errors.Is(err, errAssetTooLarge) {
			return failedAt("download_binary", "io")
		}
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
	// A signed asset must also contain the supervisor support and public
	// key needed to identify itself as a managed worker on its next start.
	if !supportsSupervisor(ctx, f.Name()) {
		return failedAt("check_version", "invalid")
	}
	args := []string{"config-check", "--config", filepath.Join(dir, "agent.json")}
	if procd {
		args = append(args, "--require-probe-only")
	}
	if err = exec.CommandContext(ctx, f.Name(), args...).Run(); err != nil {
		return failedAt("check_config", "invalid")
	}
	return os.Rename(f.Name(), filepath.Join(dir, ".agent-next"))
}
