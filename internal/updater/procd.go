//go:build !windows

package updater

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"syscall"

	"golang.org/x/sys/unix"
)

// procd tracks the original command and the service PID across exec. A
// foreground Agent, another instance or a legacy "run" service cannot update.
func procdServiceMatches(ctx context.Context, pid int) bool {
	for _, path := range []string{"/bin/ubus", "/sbin/ubus", "/usr/bin/ubus", "/usr/sbin/ubus"} {
		if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
			continue
		}
		cmd := exec.CommandContext(ctx, path, "call", "service", "list", `{"name":"viorka-agent"}`)
		out, err := cmd.StdoutPipe()
		if err != nil || cmd.Start() != nil {
			return false
		}
		const maxSize = 64 << 10
		data, err := io.ReadAll(io.LimitReader(out, maxSize+1))
		out.Close()
		waitErr := cmd.Wait()
		return err == nil && waitErr == nil && len(data) <= maxSize && matchesProcdInstance(data, pid)
	}
	return false
}

func matchesProcdInstance(data []byte, pid int) bool {
	var services map[string]struct {
		Instances map[string]struct {
			Running bool     `json:"running"`
			PID     int      `json:"pid"`
			Command []string `json:"command"`
		} `json:"instances"`
	}
	if json.Unmarshal(data, &services) != nil || len(services) != 1 || pid <= 1 {
		return false
	}
	instances := services["viorka-agent"].Instances
	if len(instances) != 1 {
		return false
	}
	for _, instance := range instances {
		return instance.Running && instance.PID == pid && slices.Equal(instance.Command, []string{supervisorPath, "update-supervisor"})
	}
	return false
}

// Leave at least the same 1 MiB headroom as the installer for the journal,
// readiness marker and other private state, even on small writable overlays.
func updateSpace(dir string) (int64, error) {
	var fs unix.Statfs_t
	if err := unix.Statfs(dir, &fs); err != nil {
		return 0, err
	}
	return int64(fs.Bavail)*int64(fs.Bsize) - (1 << 20), nil
}

// Some flash filesystems don't implement hard links. Preserve the source
// across both atomic renames, including an interrupted rollback.
func copyProcdBinary(src, tmp string, info os.FileInfo, backup bool) error {
	required := info.Size()
	if backup {
		required *= 2 // Reserve another copy for restoration before switching.
	}
	available, err := updateSpace(filepath.Dir(tmp))
	if err != nil {
		return err
	}
	if info.Size() <= 0 || info.Size() > maxBinarySize || available < required {
		return errors.New("insufficient space for a safe Agent rollback")
	}
	in, err := os.OpenFile(src, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer in.Close()
	if opened, err := in.Stat(); err != nil || !os.SameFile(info, opened) {
		return errors.New("Agent backup source changed")
	}
	out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0700)
	if err != nil {
		return err
	}
	_, err = io.CopyN(out, in, info.Size())
	if err == nil {
		err = out.Sync()
	}
	if err = errors.Join(err, out.Close()); err != nil {
		return errors.Join(err, os.Remove(tmp))
	}
	return nil
}
