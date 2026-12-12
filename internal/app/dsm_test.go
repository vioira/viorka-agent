//go:build !windows

package app

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestDSMStop(t *testing.T) {
	for _, action := range []string{"stop", "exit", "unsafe", "regular"} {
		t.Run(action, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "control")
			if action != "regular" {
				if err := syscall.Mkfifo(path, 0600); err != nil {
					t.Fatal(err)
				}
			}
			flags := syscall.O_RDWR
			if action == "regular" {
				flags |= syscall.O_CREAT
			}
			fd, err := syscall.Open(path, flags, 0600)
			if err != nil {
				t.Fatal(err)
			}
			if action == "unsafe" {
				if err := os.Chmod(path, 0622); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			err = watchDSMStop(ctx, cancel, io.Discard, fd)
			if action == "unsafe" || action == "regular" {
				syscall.Close(fd)
				if err == nil {
					t.Fatal("accepted unsafe control descriptor")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if action == "stop" {
				if _, err := syscall.Write(fd, []byte("!")); err != nil {
					t.Fatal(err)
				}
				select {
				case <-ctx.Done():
				case <-time.After(2 * time.Second):
					t.Fatal("stop did not cancel the run context")
				}
			} else {
				cancel()
			}
			// No reader should remain in either case.
			deadline := time.Now().Add(2 * time.Second)
			for {
				w, err := syscall.Open(path, syscall.O_WRONLY|syscall.O_NONBLOCK, 0)
				if err == syscall.ENXIO {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				syscall.Close(w)
				if time.Now().After(deadline) {
					t.Fatal("DSM pipe leaked after cancellation")
				}
				time.Sleep(5 * time.Millisecond)
			}
		})
	}
}
