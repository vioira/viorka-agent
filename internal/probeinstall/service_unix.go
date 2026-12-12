//go:build darwin || freebsd

package probeinstall

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/vioira/viorka-agent/internal/state"
)

const launchLabel = "com.vioira.viorka-agent"
const launchTarget = "system/" + launchLabel
const launchctl = "/bin/launchctl"
const rcScript = `#!/bin/sh
# PROVIDE: viorka_agent
# REQUIRE: NETWORKING LOGIN
# KEYWORD: shutdown

. /etc/rc.subr
name=viorka_agent
rcvar=viorka_agent_enable
load_rc_config "$name"
: ${viorka_agent_enable:=YES}
export VIORKA_PROBE_SERVICE=1
pidfile=/var/run/viorka_agent.pid
procname=/var/db/viorka-agent/viorka-agent
command=/usr/sbin/daemon
command_args="-f -p $pidfile $procname run --config /var/db/viorka-agent/agent.json"
run_rc_command "$1"
`
const launchPlist = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>Label</key><string>com.vioira.viorka-agent</string>
<key>ProgramArguments</key><array>
<string>/var/db/viorka-agent/viorka-agent</string>
<string>run</string><string>--config</string>
<string>/var/db/viorka-agent/agent.json</string>
</array>
<key>EnvironmentVariables</key><dict><key>VIORKA_PROBE_SERVICE</key><string>1</string></dict>
<key>RunAtLoad</key><true/>
<key>ExitTimeOut</key><integer>35</integer>
<key>Umask</key><integer>63</integer>
</dict></plist>
`

type unixService struct {
	path, template string
	mode           os.FileMode
	run            func(context.Context, string, ...string) (string, error)
}

func nativeInstallation(readOnly bool) (installation, error) {
	if os.Geteuid() != 0 {
		return installation{}, errors.New("probe service installation requires root")
	}
	s := unixService{"/usr/local/etc/rc.d/viorka_agent", rcScript, 0755, localCommand}
	if runtime.GOOS == "darwin" {
		s.path, s.template, s.mode = "/Library/LaunchDaemons/"+launchLabel+".plist", launchPlist, 0644
	}
	dirs := []string{"/var/db"}
	if !readOnly {
		dirs = append(dirs, filepath.Dir(s.path))
	}
	for _, dir := range dirs {
		// /var is an OS-provided symlink to /private/var on macOS.
		// A minimal FreeBSD system may have no third-party rc.d scripts yet.
		var paths []string
		for path := dir; path != "/"; path = filepath.Dir(path) {
			paths = append(paths, path)
		}
		for j := len(paths) - 1; j >= 0; j-- {
			path := paths[j]
			if path == "/var" && runtime.GOOS == "darwin" {
				if target, err := filepath.EvalSymlinks(path); err != nil || target != "/private/var" {
					return installation{}, errors.New("unexpected /var mapping")
				}
				path = "/private/var"
			}
			if runtime.GOOS == "freebsd" && (path == "/usr/local" || strings.HasPrefix(path, "/usr/local/")) {
				if err := os.Mkdir(path, 0755); err != nil && !errors.Is(err, os.ErrExist) {
					return installation{}, err
				}
			}
			info, err := os.Lstat(path)
			if err != nil {
				return installation{}, err
			}
			if !info.IsDir() || info.Sys().(*syscall.Stat_t).Uid != 0 || info.Mode().Perm()&0022 != 0 {
				return installation{}, fmt.Errorf("unsafe service directory %s", path)
			}
		}
	}
	return installation{"/var/db/viorka-agent", "viorka-agent", s}, nil
}

func localCommand(ctx context.Context, path string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL=C", "HOME=/"}
	cmd.WaitDelay = time.Second
	output, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if len(output) > 256<<10 {
		return "", errors.New("unexpected service output")
	}
	return string(output), err
}

func (s unixService) launchd() bool { return s.template == launchPlist }

func (s unixService) owned() (bool, error) {
	info, err := os.Lstat(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != s.mode || info.Size() != int64(len(s.template)) || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) || info.Sys().(*syscall.Stat_t).Nlink != 1 {
		return false, errors.New("unsafe or foreign service file")
	}
	data, err := os.ReadFile(s.path)
	if err != nil {
		return false, err
	}
	if !bytes.Equal(data, []byte(s.template)) {
		return false, errors.New("modified service file, refusing changes")
	}
	return true, nil
}

func (s unixService) launchStatus(ctx context.Context) (loaded, running bool, err error) {
	out, err := s.run(ctx, launchctl, "print", launchTarget)
	if err != nil {
		if strings.Contains(out, "Could not find service") || strings.Contains(out, "Could not find specified service") {
			return false, false, nil
		}
		return false, false, fmt.Errorf("launchctl print: %w", err)
	}
	if !strings.Contains(out, "path = "+s.path+"\n") || !strings.Contains(out, "program = /var/db/viorka-agent/viorka-agent\n") {
		return false, false, errors.New("foreign launchd job")
	}
	return true, strings.Contains(out, "state = running\n"), nil
}

func (s unixService) inspect(ctx context.Context) (bool, bool, error) {
	owned, err := s.owned()
	if err != nil {
		return false, false, err
	}
	if s.launchd() {
		loaded, running, err := s.launchStatus(ctx)
		if loaded && !owned {
			return false, false, errors.New("unexpected loaded job")
		}
		return owned, running, err
	}
	if !owned {
		return false, false, nil
	}
	_, err = s.run(ctx, s.path, "onestatus")
	var status *exec.ExitError
	if errors.As(err, &status) && status.ExitCode() == 1 {
		return true, false, nil
	}
	return true, err == nil, err
}

func (s unixService) create(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(s.path), ".viorka-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.WriteString(s.template)
	if err == nil {
		err = f.Chmod(s.mode)
	}
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Link(f.Name(), s.path)
}

func (s unixService) stop(ctx context.Context) error {
	owned, active, err := s.inspect(ctx)
	if err != nil || !owned {
		return err
	}
	if s.launchd() {
		loaded, _, err := s.launchStatus(ctx)
		if err != nil || !loaded {
			return err
		}
		if _, err = s.run(ctx, launchctl, "bootout", "system", s.path); err != nil {
			return err
		}
	} else if active {
		if _, err = s.run(ctx, s.path, "onestop"); err != nil {
			return err
		}
	}
	return waitFor(ctx, func() (bool, error) {
		if s.launchd() {
			loaded, _, err := s.launchStatus(ctx)
			if loaded || err != nil {
				return false, err
			}
			// bootout can unpublish a job before SIGTERM has finished the
			// final ledger flush. Never force the old worker to exit.
			if active {
				lock, err := state.Open("/var/db/viorka-agent/state")
				if errors.Is(err, syscall.EWOULDBLOCK) {
					return false, nil
				}
				if err != nil {
					return false, err
				}
				return true, lock.Close()
			}
			return true, nil
		}
		_, running, err := s.inspect(ctx)
		return !running, err
	})
}

func (s unixService) start(ctx context.Context) error {
	ok, err := s.owned()
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("missing probe service")
	}
	if s.launchd() {
		if _, err = s.run(ctx, launchctl, "enable", launchTarget); err == nil {
			_, err = s.run(ctx, launchctl, "bootstrap", "system", s.path)
		}
	} else {
		_, err = s.run(ctx, s.path, "start")
	}
	if err != nil {
		return err
	}
	return waitFor(ctx, func() (bool, error) {
		_, running, err := s.inspect(ctx)
		if err != nil || !running {
			return false, err
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(2 * time.Second):
		}
		_, running, err = s.inspect(ctx)
		if err == nil && !running {
			err = errors.New("probe exited during startup, check agent.log")
		}
		return running, err
	})
}

func (s unixService) remove(ctx context.Context) error {
	owned, running, err := s.inspect(ctx)
	if err != nil || !owned {
		return err
	}
	if running {
		return errors.New("probe still running")
	}
	return os.Remove(s.path)
}
