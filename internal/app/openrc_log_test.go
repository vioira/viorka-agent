//go:build !windows

package app

import (
	"bytes"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestOpenRCLogRecoveryAndBoundedFallback(t *testing.T) {
	dir := t.TempDir()
	var stderr bytes.Buffer
	w := &openRCLog{socket: filepath.Join(dir, "sock"), fallback: filepath.Join(dir, "fallback"), stderr: &stderr}
	defer w.Close()
	for _, data := range []string{strings.Repeat("x", 256<<10), "offline\n"} {
		if _, err := w.Write([]byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := os.ReadFile(w.fallback); err != nil || string(got) != "offline\n" {
		t.Fatal("fallback did not wrap at its bound", len(got), err)
	}
	// t.TempDir may exceed Darwin's Unix socket path length.
	socketDir, err := os.MkdirTemp("/tmp", "viorka-log-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(socketDir)
	w.socket = filepath.Join(socketDir, "log")
	conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: w.socket, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	w.retry = time.Time{}
	if _, err = w.Write([]byte("recovered\n")); err != nil {
		t.Fatal(err)
	}
	conn.SetReadDeadline(time.Now().Add(time.Second))
	buf := make([]byte, 1024)
	n, _, err := conn.ReadFromUnix(buf)
	if err != nil || !strings.Contains(string(buf[:n]), "viorka-agent[") || !strings.HasSuffix(string(buf[:n]), ": recovered") || stderr.Len() != 0 {
		t.Fatal(n, err, stderr.String())
	}
}

func TestOpenRCLogUnsafeFallbackUsesStderr(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "log")
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	w := &openRCLog{fallback: path, stderr: &stderr, retry: time.Now().Add(time.Minute)}
	if _, err := w.Write([]byte("unavailable")); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != "keep" || stderr.String() != "unavailable" {
		t.Fatal(string(got), stderr.String(), err)
	}
}
