//go:build !windows

package updater

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/vioira/viorka-agent/internal/platform"
	managed "github.com/vioira/viorka-agent/internal/runtime"
	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

func safeServiceFile(path string, limit int64, executable bool) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > limit {
		return false
	}
	return info.Sys().(*syscall.Stat_t).Uid == 0 && info.Mode().Perm()&0022 == 0 &&
		(!executable || info.Mode().Perm()&0100 != 0)
}

func serviceMatches(ctx context.Context) bool {
	const digest = installDir + "/.agent-service-sha256"
	if !safeServiceFile(digest, 2*sha256.Size+1, false) {
		return false
	}
	file := "/etc/init.d/viorka-agent"
	procd := platform.IsProcd()
	if containerUpdate() {
		file = installDir + "/.container-service"
		if !safeServiceFile(supervisorPath, maxBinarySize, true) || !managed.ContainerSupervisorMatches() {
			return false
		}
	} else if procd {
		pid := os.Getpid()
		if os.Getenv("VIORKA_SUPERVISED") == "1" {
			pid = os.Getppid()
		}
		if !safeServiceFile(supervisorPath, maxBinarySize, true) || !procdServiceMatches(ctx, pid) {
			return false
		}
	} else if _, err := os.Stat("/run/systemd/system"); err == nil {
		file = "/etc/systemd/system/viorka-agent.service"
		out, err := exec.CommandContext(ctx, "systemctl", "show", "--all", "viorka-agent.service", "-p", "FragmentPath", "-p", "DropInPaths").Output()
		if err != nil {
			return false
		}
		fields := strings.Fields(string(out))
		if len(fields) != 2 || !slices.Contains(fields, "FragmentPath="+file) || !slices.Contains(fields, "DropInPaths=") {
			return false
		}
	} else if _, err := os.Lstat("/etc/conf.d/viorka-agent"); !errors.Is(err, os.ErrNotExist) {
		return false
	}
	if !safeServiceFile(file, 64<<10, procd) {
		return false
	}
	expected, err := os.ReadFile(digest)
	if err != nil {
		return false
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return false
	}
	h := sha256.Sum256(b)
	return strings.TrimSpace(string(expected)) == hex.EncodeToString(h[:])
}

var workerAttributes syscall.SysProcAttr

type worker struct {
	cmd  *exec.Cmd
	done chan error
}

func startWorker(dir, phase string) (*worker, error) {
	active := filepath.Join(dir, "viorka-agent")
	if containerUpdate() && !safeServiceFile(active, maxBinarySize, true) {
		return nil, errors.New("unsafe container Agent executable")
	}
	if err := os.Remove(filepath.Join(dir, ".agent-ready")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	cmd := exec.Command(active, "run", "--config", filepath.Join(dir, "agent.json"))
	cmd.SysProcAttr = &workerAttributes
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "VIORKA_SUPERVISED=1", "VIORKA_UPDATE_PHASE="+phase)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	w := &worker{cmd: cmd, done: make(chan error, 1)}
	go func() { w.done <- cmd.Wait(); close(w.done) }()
	return w, nil
}
func (w *worker) stop() {
	if w == nil {
		return
	}
	_ = w.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-w.done:
	case <-time.After(12 * time.Second):
		_ = w.cmd.Process.Kill()
		<-w.done
	}
}
func (w *worker) healthy(ctx context.Context, dir string) error {
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	var since time.Time
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-w.done:
			return errors.New("worker exited")
		case <-tick.C:
			b, err := os.ReadFile(filepath.Join(dir, ".agent-ready"))
			if err == nil && strings.TrimSpace(string(b)) == strconv.Itoa(w.cmd.Process.Pid) {
				if since.IsZero() {
					since = time.Now()
				} else if time.Since(since) >= 3*time.Second {
					select {
					case <-w.done:
						return errors.New("worker exited")
					default:
						return ctx.Err()
					}
				}
			} else {
				since = time.Time{}
			}
		}
	}
}

// The symlink is an exclusive installer lock with a recognizable owner after power loss.
// An ordinary installer owns a directory at the same pathname.
func ownLock(dir string) error {
	lock := filepath.Join(dir, ".install-lock")
	err := os.Symlink(journalName, lock)
	if errors.Is(err, os.ErrExist) {
		if dst, e := os.Readlink(lock); e == nil && dst == journalName {
			return nil
		}
	}
	return err
}
func releaseLock(dir string) error {
	lock := filepath.Join(dir, ".install-lock")
	dst, err := os.Readlink(lock)
	if err == nil && dst == journalName {
		// Reclaim flash after an expired download or a failure before the
		// switch. Only the owner of the update lock may discard staging files.
		if platform.IsProcd() || containerUpdate() {
			for _, name := range []string{".agent-next", ".agent-next.partial"} {
				if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
					slog.Warn("Agent update staging cleanup failed", "error", err)
				}
			}
		}
		return os.Remove(lock)
	}
	return nil
}
func linkReplace(src, dst string) error {
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0100 == 0 || info.Mode().Perm()&0022 != 0 || int(info.Sys().(*syscall.Stat_t).Uid) != os.Geteuid() {
		return errors.New("unsafe Agent backup source")
	}
	tmp := dst + ".link"
	if err := os.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Link(src, tmp); err != nil {
		if !(platform.IsProcd() || containerUpdate()) || !(errors.Is(err, syscall.EOPNOTSUPP) || errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.ENOSYS) || errors.Is(err, syscall.EXDEV)) {
			return err
		}
		if err := copyProcdBinary(src, tmp, info, filepath.Base(dst) == "viorka-agent.previous"); err != nil {
			return err
		}
	}
	if err := os.Rename(tmp, dst); err != nil {
		return errors.Join(err, os.Remove(tmp))
	}
	// On restart both names may already point to the same inode. POSIX
	// rename then succeeds without consuming the temporary hard link.
	if err := os.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

type supervisor struct {
	dir    string
	worker *worker
}

func (s *supervisor) start(ctx context.Context, phase string) error {
	w, err := startWorker(s.dir, phase)
	s.worker = w
	if err == nil && phase != "pending" {
		err = w.healthy(ctx, s.dir)
	}
	return err
}
func (s *supervisor) restore(ctx context.Context, r receipt) error {
	if err := r.save(s.dir, "restoring"); err != nil {
		return err
	}
	s.worker.stop()
	err := linkReplace(filepath.Join(s.dir, "viorka-agent.previous"), filepath.Join(s.dir, "viorka-agent"))
	if err == nil {
		err = s.start(ctx, "restoring")
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		if e := r.fail(s.dir, "update_rollback_failed", "rollback", "start"); e != nil {
			return errors.Join(err, e)
		}
		return errors.Join(fmt.Errorf("restore previous Agent: %w", err), releaseLock(s.dir))
	}
	return r.save(s.dir, "update_rolled_back")
}
func (s *supervisor) apply(ctx context.Context, r receipt) error {
	if err := ownLock(s.dir); err != nil {
		return r.fail(s.dir, "update_failed", "prepare", "locked")
	}
	checked, cancel := context.WithTimeout(ctx, 5*time.Second)
	allowed := serviceMatches(checked)
	cancel()
	if !allowed {
		return r.fail(s.dir, "update_failed", "prepare", "service")
	}
	if !r.Target.NewerThan(runningVersion(s.dir)) {
		return r.fail(s.dir, "update_failed", "prepare", "version")
	}
	if !time.Now().Before(r.Deadline) {
		return r.fail(s.dir, "update_failed", "prepare", "timeout")
	}
	bounded, cancel := context.WithDeadline(ctx, r.Deadline)
	err := prepare(bounded, s.dir, r)
	cancel()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		var failure preparationFailure
		if errors.As(err, &failure) {
			r.Diagnostic = failure.detail
		} else {
			r.Diagnostic = &v1.UpdateDiagnostic{Stage: "prepare", Reason: "io"}
		}
		slog.Warn("Agent update preparation failed", "stage", r.Diagnostic.Stage, "reason", r.Diagnostic.Reason)
		return r.save(s.dir, "update_failed")
	}
	if containerUpdate() && !serviceMatches(ctx) {
		return r.fail(s.dir, "update_failed", "prepare", "service")
	}
	return s.activate(ctx, r)
}
func (s *supervisor) activate(ctx context.Context, r receipt) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !time.Now().Before(r.Deadline) {
		return r.fail(s.dir, "update_failed", "activate", "timeout")
	}
	var err error
	active := filepath.Join(s.dir, "viorka-agent")
	if err = linkReplace(active, active+".previous"); err != nil {
		slog.Warn("Agent update backup failed", "error", err)
		return r.fail(s.dir, "update_failed", "activate", "io")
	}
	if err = r.save(s.dir, "trial"); err != nil {
		return err
	}
	s.worker.stop()
	s.worker = nil
	if err := ctx.Err(); err != nil {
		return err
	}
	// Draining the old worker can consume the rest of the maintenance
	// window. It is still safe to leave the active binary untouched.
	if !time.Now().Before(r.Deadline) {
		return r.fail(s.dir, "update_failed", "activate", "timeout")
	}
	if err = os.Rename(filepath.Join(s.dir, ".agent-next"), active); err == nil {
		err = s.start(ctx, "trial")
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		r.Diagnostic = &v1.UpdateDiagnostic{Stage: "activate", Reason: "start"}
		return s.restore(ctx, r)
	}
	return r.save(s.dir, "healthy")
}
func runningVersion(dir string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	b, err := exec.CommandContext(ctx, filepath.Join(dir, "viorka-agent"), "version").Output()
	parts := strings.Fields(string(b))
	if err != nil || len(parts) != 3 {
		return ""
	}
	return parts[1]
}
func Supervise(ctx context.Context) error {
	// Linux delivers Pdeathsig when the thread that created the child exits.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if os.Geteuid() != 0 {
		return errors.New("managed supervisor requires root")
	}
	if containerUpdate() || managed.ContainerSupported() {
		if !containerUpdate() || !SignedBuild() {
			return errors.New("unverified container update supervisor")
		}
		if err := managed.ClaimContainerAgent(true); err != nil {
			return fmt.Errorf("claim container supervisor: %w", err)
		}
		if !serviceMatches(ctx) {
			return errors.New("unverified container update service")
		}
	}
	if platform.IsProcd() {
		self, err := os.Readlink("/proc/self/exe")
		if err != nil || self != supervisorPath || os.Getppid() != 1 || !platform.SupportsUpdateSupervisor() || !SignedBuild() {
			return errors.New("unverified procd update supervisor")
		}
	}
	lock, err := os.OpenFile(filepath.Join(installDir, ".supervisor-lock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	info, err := lock.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Sys().(*syscall.Stat_t).Uid != 0 || info.Sys().(*syscall.Stat_t).Nlink != 1 {
		return errors.New("unsafe supervisor lock")
	}
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return fmt.Errorf("supervisor already active: %w", err)
	}
	s := supervisor{dir: installDir}
	defer func() { s.worker.stop() }()
	if containerUpdate() {
		return s.runContainer(ctx)
	}
	// The service always starts this installer-owned binary, including after a
	// failed trial. In steady state exec leaves only the Agent at the service PID.
	for {
		r, err := readReceipt(s.dir)
		if err != nil {
			return err
		}
		switch r.Phase {
		case "pending":
			// Keep the old Agent available while the release is being prepared.
			if err = s.start(ctx, "pending"); err == nil {
				err = s.apply(ctx, r)
			}
		case "trial", "restoring":
			err = s.recover(ctx, r)
		case "", "healthy", "update_failed", "update_rolled_back", "update_rollback_failed":
			if err = releaseLock(s.dir); err != nil {
				return err
			}
			return execServiceAgent(ctx, lock)
		default:
			return fmt.Errorf("unknown update phase %q", r.Phase)
		}
		s.worker.stop()
		s.worker = nil
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
}

// A container has no init service to regain control after exec. Keep the
// independently installed launcher as the lease holder. No automatic retry on
// worker exit (in particular after permanent identity or TLS rejection).
func (s *supervisor) runContainer(ctx context.Context) error {
	wake := make(chan os.Signal, 1)
	signal.Notify(wake, syscall.SIGUSR1)
	defer signal.Stop(wake)
	for {
		r, err := readReceipt(s.dir)
		if err != nil {
			return err
		}
		switch r.Phase {
		case "":
			// The installer uses a directory. A supervisor link without its
			// receipt cannot tell us whether the active image is still on trial.
			if target, err := os.Readlink(filepath.Join(s.dir, ".install-lock")); err == nil && target == journalName {
				return errors.New("missing container update receipt")
			}
		case "pending":
			if s.worker == nil {
				// A stale deadline may fail before the old Agent is ready.
				// Only trial and restoration workers wait for a specific phase.
				s.worker, err = startWorker(s.dir, "")
				if err != nil {
					return err
				}
			}
			err = s.apply(ctx, r)
		case "trial", "restoring":
			// Never execute a possibly broken candidate before recovery.
			err = s.recover(ctx, r)
		}
		if err != nil {
			return err
		}
		if err := releaseLock(s.dir); err != nil {
			return err
		}
		if s.worker == nil {
			s.worker, err = startWorker(s.dir, "")
			if err != nil {
				return err
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-s.worker.done:
			s.worker = nil
			return err
		case <-wake:
		}
	}
}

func execServiceAgent(ctx context.Context, lock *os.File) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	active := filepath.Join(installDir, "viorka-agent")
	if err := os.Setenv("VIORKA_SUPERVISED", "service"); err != nil {
		return err
	}
	fd := lock.Fd()
	if err := os.Setenv("VIORKA_SERVICE_LOCK_FD", strconv.FormatUint(uint64(fd), 10)); err != nil {
		return err
	}
	if _, _, errno := syscall.Syscall(syscall.SYS_FCNTL, fd, syscall.F_SETFD, 0); errno != 0 {
		return errno
	}
	return syscall.Exec(active, []string{active, "run", "--config", filepath.Join(installDir, "agent.json")}, os.Environ())
}

// EnterUpdate runs after the Agent has drained collectors and closed its state
// lock. The manager keeps the same service PID and can recover after any crash.
func EnterUpdate() error {
	if !DirectService() {
		return errors.New("managed service handoff unavailable")
	}
	return syscall.Exec(supervisorPath, []string{supervisorPath, "update-supervisor"}, os.Environ())
}

func (s *supervisor) recover(ctx context.Context, r receipt) error {
	if err := ownLock(s.dir); err != nil {
		return err
	}
	if r.Diagnostic == nil {
		r.Diagnostic = &v1.UpdateDiagnostic{Stage: "activate", Reason: "interrupted"}
	}
	return s.restore(ctx, r)
}

// The service launcher passes its locked descriptor across exec. All later
// children must close it on exec, including the next transaction launcher.
var directService = adoptServiceLock()

func adoptServiceLock() bool {
	fd, err := strconv.Atoi(os.Getenv("VIORKA_SERVICE_LOCK_FD"))
	if err != nil || fd < 3 || os.Getenv("VIORKA_SUPERVISED") != "service" {
		return false
	}
	lock, err := os.Readlink("/proc/self/fd/" + strconv.Itoa(fd))
	if err != nil || lock != installDir+"/.supervisor-lock" {
		return false
	}
	syscall.CloseOnExec(fd)
	if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return false
	}
	self, err := os.Readlink("/proc/self/exe")
	if err != nil || self != installDir+"/viorka-agent" {
		return false
	}
	parent, err := os.Readlink("/proc/" + strconv.Itoa(os.Getppid()) + "/exe")
	if err != nil {
		return false
	}
	if platform.IsProcd() {
		return os.Getppid() == 1
	}
	return parent == "/sbin/supervise-daemon" || (os.Getppid() == 1 && filepath.Base(parent) == "systemd")
}
