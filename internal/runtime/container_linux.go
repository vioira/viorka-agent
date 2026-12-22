package runtime

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func supportsPIDFD() bool {
	fd, err := unix.PidfdOpen(os.Getpid(), 0)
	if err != nil {
		return false
	}
	defer unix.Close(fd)
	return unix.PidfdSendSignal(fd, 0, nil, 0) == nil
}

// A POSIX record lock survives exec and the kernel releases it at process exit.
// F_GETLK returns its current holder even after the installing shell or Agent
// exits. This avoids trusting stale PID files across crashes and container boots.
func containerLease(dir string, create bool) (*os.File, error) {
	path := filepath.Join(dir, ".container-process")
	flags := os.O_RDWR | unix.O_NOFOLLOW | unix.O_NONBLOCK
	if create {
		flags |= os.O_CREATE
	}
	f, err := os.OpenFile(path, flags, 0600)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || !recoveryOwned(info) || info.Mode().Perm() != 0600 || info.Sys().(*syscall.Stat_t).Nlink != 1 {
		f.Close()
		return nil, errors.New("unsafe container process lock")
	}
	return f, nil
}

func containerPID(f *os.File) (int, error) {
	lock := unix.Flock_t{Type: unix.F_WRLCK}
	if err := unix.FcntlFlock(f.Fd(), unix.F_GETLK, &lock); err != nil {
		return 0, err
	}
	if lock.Type == unix.F_UNLCK {
		return 0, ErrContainerStopped
	}
	if lock.Type != unix.F_WRLCK || lock.Pid <= 1 || lock.Start != 0 || lock.Len != 0 {
		return 0, errors.New("unexpected container process lock")
	}
	return int(lock.Pid), nil
}

func containerImage(dir, name string, pid int) error {
	return checkContainerImage(filepath.Join("/proc", strconv.Itoa(pid)), dir, name)
}

func checkContainerImage(proc, dir, name string) error {
	image, err := os.Readlink(filepath.Join(proc, "exe"))
	if err != nil {
		return err
	}
	if name == "agent" {
		name = "viorka-agent"
	}
	binary := filepath.Join(dir, name)
	if strings.TrimSuffix(image, " (deleted)") != binary {
		if name == "sing-box" && gcompatSingboxArgs(proc, image, binary, true) != nil {
			return nil
		}
		if name != "viorka-agent" || !prootAgentImage(proc, image, binary) {
			return errors.New("container process executable mismatch")
		}
	}
	if name == "viorka-agent" {
		args, err := os.ReadFile(filepath.Join(proc, "cmdline"))
		expected := strings.Join([]string{binary, "run", "--config", filepath.Join(dir, "agent.json"), ""}, "\x00")
		if err != nil || !bytes.Equal(args, []byte(expected)) {
			return errors.New("container Agent command mismatch")
		}
	}
	return nil
}

var prootLoader = regexp.MustCompile(`^/tmp/prooted-([1-9][0-9]*)-[a-zA-Z0-9]{6}$`)

// Another PRoot session sees the tracer's temporary loader in /proc/PID/exe.
// Check the tracer, detached session and first executable mapping of the
// static Agent. The host path may have a rootfs prefix, so require the exact
// device and inode even for deleted mappings.
func prootAgentImage(proc, image, binary string) bool {
	loader := prootLoader.FindStringSubmatch(strings.TrimSuffix(image, " (deleted)"))
	if loader == nil {
		return false
	}
	status, err := os.ReadFile(filepath.Join(proc, "status"))
	if err != nil || !bytes.Contains(status, []byte("\nTracerPid:\t"+loader[1]+"\n")) ||
		!bytes.Contains(status, []byte("\nNSsid:\t"+filepath.Base(proc)+"\n")) ||
		!bytes.Contains(status, []byte("\nNoNewPrivs:\t1\n")) {
		return false
	}
	tracer, err := os.ReadFile(filepath.Join(filepath.Dir(proc), loader[1], "comm"))
	if err != nil || string(tracer) != "proot\n" {
		return false
	}
	maps, err := os.Open(filepath.Join(proc, "maps"))
	if err != nil {
		return false
	}
	defer maps.Close()
	scanner := bufio.NewScanner(io.LimitReader(maps, 2<<20))
	for scanner.Scan() {
		line, deleted := strings.CutSuffix(scanner.Text(), " (deleted)")
		fields := strings.Fields(line)
		if len(fields) < 5 || len(fields[1]) != 4 {
			return false
		}
		if fields[1][2] != 'x' {
			continue
		}
		if fields[1] != "r-xp" || fields[2] != "00000000" || len(fields) < 6 ||
			!filepath.IsAbs(fields[5]) || !strings.HasSuffix(line, binary) {
			return false
		}
		// An installer swap unlinks the original directory entry. A hard
		// link retains its inode, including after rollback to the main path.
		return containerMappingMatches(binary, fields[3], fields[4]) ||
			deleted && containerMappingMatches(binary+".previous", fields[3], fields[4])
	}
	return false
}

func containerMappingMatches(path, device, inode string) bool {
	info, err := containerExecutableInfo(path)
	if err != nil {
		return false
	}
	stat := info.Sys().(*syscall.Stat_t)
	dev := uint64(stat.Dev)
	return device == fmt.Sprintf("%02x:%02x", unix.Major(dev), unix.Minor(dev)) &&
		inode == strconv.FormatUint(uint64(stat.Ino), 10)
}

func containerControl(ctx context.Context, dir, name, op string) error {
	switch op {
	case "start", "stop", "restart", "status":
	default:
		return errors.New("invalid container control operation")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	guard, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer guard.Close()
	if err := unix.Flock(int(guard.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return fmt.Errorf("container service busy: %w", err)
	}
	// Serialize operator commands with installer updates, re-enrollment and
	// uninstall. Only the local installer passes the flag while holding its lock.
	if name == "agent" && op != "status" && os.Getenv("VIORKA_INSTALLER_CONTROL") != "1" {
		if _, err := os.Lstat(filepath.Join(dir, ".install-lock")); !errors.Is(err, os.ErrNotExist) {
			return errors.New("Agent installation is busy")
		}
	}
	f, err := containerLease(dir, op == "start" || op == "restart")
	if errors.Is(err, os.ErrNotExist) {
		if op == "status" {
			return ErrContainerStopped
		}
		if op == "stop" {
			return nil
		}
	}
	if err != nil {
		return err
	}
	defer f.Close()
	pid, err := containerPID(f)
	switch {
	case err == nil:
		if err := containerImage(dir, name, pid); err != nil {
			return err
		}
		if op == "status" || op == "start" {
			return nil
		}
		if err := stopContainerProcess(ctx, f, pid); err != nil {
			return err
		}
	case !errors.Is(err, ErrContainerStopped) || op == "status":
		return err
	}
	if op == "stop" {
		return nil
	}
	err = startContainerProcess(ctx, dir, name, f)
	if err != nil && name == "agent" {
		return fmt.Errorf("%w: %w", ErrContainerAgentStart, err)
	}
	return err
}

func stopContainerProcess(ctx context.Context, f *os.File, pid int) error {
	fd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	// Pin the process before rechecking ownership so PID reuse cannot redirect TERM.
	current, err := containerPID(f)
	if errors.Is(err, ErrContainerStopped) {
		return nil
	}
	if err != nil || current != pid {
		return errors.New("container process ownership changed")
	}
	if err := unix.PidfdSendSignal(fd, unix.SIGTERM, nil, 0); err != nil && !errors.Is(err, unix.ESRCH) {
		return err
	}
	killAfter := time.Now().Add(20 * time.Second)
	for ctx.Err() == nil {
		if !killAfter.IsZero() && !time.Now().Before(killAfter) {
			if err := unix.PidfdSendSignal(fd, unix.SIGKILL, nil, 0); err != nil && !errors.Is(err, unix.ESRCH) {
				return err
			}
			killAfter = time.Time{}
		}
		poll := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
		n, err := unix.Poll(poll, 100)
		if err != nil && !errors.Is(err, unix.EINTR) {
			return err
		}
		if n > 0 && poll[0].Revents&unix.POLLIN != 0 {
			return nil
		}
	}
	return ctx.Err()
}

// Start the Agent as "run" directly. A second exec from a multithreaded
// Go process can fail before the Agent has opened its log in some containers.
func startContainerAgent(cmd *exec.Cmd) error {
	started := make(chan error, 1)
	go func() {
		// NoNewPrivs is inherited across fork/exec and cannot be undone.
		// Retire this thread with its goroutine instead of returning it to Go.
		runtime.LockOSThread()
		if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
			started <- fmt.Errorf("set no_new_privs: %w", err)
			return
		}
		started <- cmd.Start()
	}()
	return <-started
}

func startContainerProcess(ctx context.Context, dir, name string, f *os.File) error {
	env := []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C", "HOME=/root"}
	var cmd *exec.Cmd
	start := (*exec.Cmd).Start
	if name == "agent" {
		path, args, err := containerCommand(ctx, name)
		if err != nil {
			return err
		}
		if _, err := containerExecutableInfo(path); err != nil {
			return err
		}
		cmd = exec.Command(path, args...)
		start = startContainerAgent
		env = append(env, "VIORKA_CONTAINER_SERVICE=1")
	} else {
		cmd = exec.Command("/proc/self/exe", "container-exec", name)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Dir = dir
	cmd.Env = env
	cmd.ExtraFiles = []*os.File{f}
	if err := start(cmd); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	var since time.Time
	for {
		select {
		case err := <-done:
			if err == nil {
				return errors.New("container service exited during startup")
			}
			return fmt.Errorf("container service exited during startup: %w", err)
		case <-ctx.Done():
			_ = cmd.Process.Kill()
			return ctx.Err()
		case <-tick.C:
			if pid, err := containerPID(f); err == nil && pid == cmd.Process.Pid && containerImage(dir, name, pid) == nil {
				if since.IsZero() {
					since = time.Now()
				} else if time.Since(since) >= 500*time.Millisecond {
					return nil
				}
			}
		}
	}
}

// ClaimContainerAgent checks the direct child's image, session, inherited
// security setting and lease before it can read state or contact the Panel.
func ClaimContainerAgent() error {
	if err := containerImage(containerAgentDir, "agent", os.Getpid()); err != nil {
		return err
	}
	nnp, err := unix.PrctlRetInt(unix.PR_GET_NO_NEW_PRIVS, 0, 0, 0, 0)
	if err != nil {
		return fmt.Errorf("read no_new_privs: %w", err)
	}
	if nnp != 1 {
		return errors.New("container Agent requires no_new_privs")
	}
	if err := claimContainerLease(containerAgentDir); err != nil {
		return err
	}
	unix.CloseOnExec(3)
	return checkContainerAgentUnit()
}

func claimContainerLease(dir string) error {
	sid, err := unix.Getsid(0)
	if err != nil || sid != os.Getpid() || !ContainerSupported() {
		return errors.New("container service requires a detached session")
	}
	if err := checkContainerDirectory(dir); err != nil {
		return err
	}
	// Obtain and check the expected inode before taking a POSIX lock:
	// closing any descriptor to it after F_SETLK would release our lock.
	expected, err := containerLease(dir, false)
	if err != nil {
		return err
	}
	var inherited, want unix.Stat_t
	err = unix.Fstat(3, &inherited)
	if err == nil {
		err = unix.Fstat(int(expected.Fd()), &want)
	}
	expected.Close()
	if err != nil || inherited.Ino != want.Ino || inherited.Dev != want.Dev {
		return errors.New("invalid inherited container process lock")
	}
	lock := unix.Flock_t{Type: unix.F_WRLCK}
	if err := unix.FcntlFlock(3, unix.F_SETLK, &lock); err != nil {
		return err
	}
	unix.Umask(0077)
	return nil
}

// LaunchContainerService is the helper for external engines only.
func LaunchContainerService(ctx context.Context, name string) error {
	switch name {
	case "realm", "sing-box", "xray":
	default:
		return errors.New("unsupported container service")
	}
	if err := claimContainerLease(filepath.Join(managedRoot, name)); err != nil {
		return err
	}
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return err
	}
	path, args, err := containerCommand(ctx, name)
	if err != nil {
		return err
	}
	if _, err := containerExecutableInfo(path); err != nil {
		return err
	}
	env := []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C", "HOME=/"}
	return unix.Exec(path, append([]string{path}, args...), env)
}

func containerExecutableInfo(path string) (os.FileInfo, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || !recoveryOwned(info) || info.Mode().Perm()&0022 != 0 || info.Mode().Perm()&0100 == 0 {
		return nil, errors.New("unsafe container executable")
	}
	return info, nil
}
