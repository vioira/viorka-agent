//go:build !windows

package state

import (
	"fmt"
	"os"
	"syscall"
)

func createPrivateTemp(dir string) (*os.File, error) {
	return os.CreateTemp(dir, ".pending-")
}

func makePrivateDir(path string) error { return os.MkdirAll(path, 0700) }

func checkPrivateDir(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.IsDir() || info.Mode().Perm() != 0700 || int(stat.Uid) != os.Geteuid() {
		return fmt.Errorf("state directory must be owned by the Agent and have mode 0700")
	}
	return nil
}

func openPrivate(path string, lock bool, limit int64) (*os.File, error) {
	flags := syscall.O_RDONLY
	if lock {
		flags = syscall.O_CREAT | syscall.O_RDWR
	}
	f, err := os.OpenFile(path, flags|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0600)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err == nil {
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() > limit || st.Nlink != 1 || int(st.Uid) != os.Geteuid() {
			err = fmt.Errorf("unsafe state file %s", path)
		}
	}
	if err == nil && lock {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func publishFile(dirPath, src, dst string) error {
	if err := os.Rename(src, dst); err != nil {
		return err
	}
	dir, err := os.Open(dirPath)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
