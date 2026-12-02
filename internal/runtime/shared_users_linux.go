package runtime

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// The pinned Xray creates its private listener at startup. Including kernel
// boot ID and inode change time avoids treating a reused inode as continuity.
func xrayGeneration(dir string) ([16]byte, error) {
	info, err := os.Lstat(filepath.Join(dir, "users-api.sock"))
	if err != nil || info.Mode().Type() != os.ModeSocket || info.Mode().Perm()&0077 != 0 || !recoveryOwned(info) {
		return [16]byte{}, os.ErrPermission
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return [16]byte{}, os.ErrInvalid
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return [16]byte{}, err
	}
	hash := sha256.Sum256([]byte(fmt.Sprintf("%s/%d/%d/%d/%d", boot, st.Dev, st.Ino, st.Ctim.Sec, st.Ctim.Nsec)))
	return [16]byte(hash[:16]), nil
}
