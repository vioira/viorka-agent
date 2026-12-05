package runtime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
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
	proc := filepath.Join("/proc", strconv.Itoa(pid))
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
		return errors.New("container process executable mismatch")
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
	return startContainerProcess(ctx, dir, name, f)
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

func startContainerProcess(ctx context.Context, dir, name string, f *os.File) error {
	cmd := exec.Command("/proc/self/exe", "container-exec", name)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Dir = dir
	cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C", "HOME=/root"}
	cmd.ExtraFiles = []*os.File{f}
	if err := cmd.Start(); err != nil {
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

// LaunchContainerService runs only in a new session with the expected lease on
// descriptor 3. The process becomes the engine itself, with no permanent helper.
func LaunchContainerService(ctx context.Context, name string) error {
	dir := containerAgentDir
	switch name {
	case "agent":
	case "realm", "sing-box", "xray":
		dir = filepath.Join(managedRoot, name)
	default:
		return errors.New("unsupported container service")
	}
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
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return err
	}
	path, args, err := containerCommand(ctx, name)
	if err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || !recoveryOwned(info) || info.Mode().Perm()&0022 != 0 || info.Mode().Perm()&0100 == 0 {
		return errors.New("unsafe container executable")
	}
	env := []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C", "HOME=/"}
	if name == "agent" {
		env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C", "HOME=/root", "VIORKA_CONTAINER_LOG=1"}
	}
	return unix.Exec(path, append([]string{path}, args...), env)
}
