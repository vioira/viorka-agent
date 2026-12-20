package collector

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

func TestTelemetryStatActualFilesystemAndSymlink(t *testing.T) {
	dir := t.TempDir()
	got, err := statTelemetryFilesystem(dir)
	if err != nil {
		t.Fatal(err)
	}
	var raw syscall.Statfs_t
	if err = syscall.Statfs(dir, &raw); err != nil {
		t.Fatal(err)
	}
	var info syscall.Stat_t
	if err := syscall.Stat(dir, &info); err != nil {
		t.Fatal(err)
	}
	dev := uint64(info.Dev)
	if want := fmt.Sprintf("%d:%d", unix.Major(dev), unix.Minor(dev)); got.device != want {
		t.Fatalf("device %q, want %q", got.device, want)
	}
	if got.total != raw.Blocks*uint64(raw.Bsize) || got.used > got.total || got.available > got.total-got.used || got.identity == "" {
		t.Fatal(got)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err = os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	if _, err = statTelemetryFilesystem(link); err == nil {
		t.Fatal("followed final symlink")
	}
	file := filepath.Join(dir, "file")
	if err = os.WriteFile(file, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = statTelemetryFilesystem(file); err != errNotFilesystemDirectory {
		t.Fatal(err)
	}
}

func TestTelemetryStatWithoutDirectoryReadPermission(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0111); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0700)
	got, err := statTelemetryFilesystem(dir)
	if err != nil || got.total == 0 {
		t.Fatal(got, err)
	}
}
