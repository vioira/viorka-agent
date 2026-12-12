//go:build !windows

package runtime

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// Alpine gcompat execs musl with the real sing-box as an argument. Attribute
// the process only when both the loader invocation and an executable mapping
// identify our binary. During an upgrade the old image can be unlinked.
func gcompatSingboxArgs(proc, image, binary string, allowDeleted bool) []byte {
	var loader string
	switch image {
	case "/lib/ld-musl-aarch64.so.1":
		loader = "ld-linux-aarch64.so.1"
	case "/lib/ld-musl-x86_64.so.1":
		loader = "ld-linux-x86-64.so.2"
	default:
		return nil
	}
	f, err := os.Open(filepath.Join(proc, "cmdline"))
	if err != nil {
		return nil
	}
	cmd, err := io.ReadAll(io.LimitReader(f, 8193))
	f.Close()
	if err != nil || len(cmd) > 8192 {
		return nil
	}
	args := bytes.SplitN(cmd, []byte{0}, 7)
	if len(args) != 7 || string(args[0]) != loader || string(args[1]) != "--argv0" || string(args[2]) != binary ||
		string(args[3]) != "--preload" || strings.TrimSpace(string(args[4])) != "/lib/libgcompat.so.0" ||
		string(args[5]) != "--" || !bytes.HasPrefix(args[6], []byte(binary+"\x00")) {
		return nil
	}
	info, err := os.Lstat(binary)
	if err != nil || !info.Mode().IsRegular() || !recoveryOwned(info) {
		return nil
	}
	stat := info.Sys().(*syscall.Stat_t)
	dev := uint64(stat.Dev)
	device := fmt.Sprintf("%02x:%02x", unix.Major(dev), unix.Minor(dev))
	inode := strconv.FormatUint(uint64(stat.Ino), 10)
	maps, err := os.Open(filepath.Join(proc, "maps"))
	if err != nil {
		return nil
	}
	defer maps.Close()
	s := bufio.NewScanner(io.LimitReader(maps, 2<<20))
	for s.Scan() {
		line := s.Text()
		path, deleted := strings.CutSuffix(line, " (deleted)")
		fields := strings.Fields(path)
		if len(fields) != 6 || fields[5] != binary || len(fields[1]) != 4 || fields[1][2] != 'x' {
			continue
		}
		if (!deleted && fields[3] == device && fields[4] == inode) || (allowDeleted && deleted && fields[4] != "0") {
			return args[6]
		}
	}
	return nil
}
