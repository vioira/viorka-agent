package probeinstall

import (
	"crypto/rand"
	"errors"
	"strings"
	"testing"

	"golang.org/x/sys/windows/registry"
)

// Exercise the real registry operations in a disposable per-user subtree.
// No SCM service or Application log is involved.
func TestProbeInstallWindowsEventSource(t *testing.T) {
	path := `Software\ViorkaTest-` + rand.Text()
	parent, exists, err := registry.CreateKey(registry.CURRENT_USER, path, registry.ALL_ACCESS)
	if err != nil || exists {
		t.Fatal("create private test key", err)
	}
	id, other := strings.Repeat("a", 32), strings.Repeat("b", 32)
	t.Cleanup(func() {
		for _, name := range []string{serviceName, serviceName + "-" + id, serviceName + "-" + other} {
			if err := registry.DeleteKey(parent, name); err != nil && !errors.Is(err, registry.ErrNotExist) {
				t.Error(err)
			}
		}
		parent.Close()
		if err := registry.DeleteKey(registry.CURRENT_USER, path); err != nil {
			t.Error(err)
		}
	})
	staged, _, err := registry.CreateKey(parent, serviceName+"-"+id, registry.WRITE)
	if err != nil {
		t.Fatal(err)
	}
	staged.Close()
	if err := cleanupSource(parent, id, false); err != nil {
		t.Fatal("recover interrupted event setup", err)
	}
	if err := createSource(parent, id); err != nil {
		t.Fatal(err)
	}
	if err := createSource(parent, other); err == nil {
		t.Fatal("overwrote existing event source")
	}
	if err := cleanupSource(parent, other, false); !errors.Is(err, errForeignSource) {
		t.Fatal("unowned source cleanup", err)
	}
	if err := cleanupSource(parent, id, false); err != nil {
		t.Fatal("recover before SCM creation", err)
	}
	if err := createSource(parent, id); err != nil {
		t.Fatal("could not reinstall", err)
	}
	// Original releases used this exact template without an owner marker.
	key, err := registry.OpenKey(parent, serviceName, registry.WRITE)
	if err != nil {
		t.Fatal(err)
	}
	if err := key.DeleteValue(sourceOwner); err != nil {
		t.Fatal(err)
	}
	key.Close()
	if err := cleanupSource(parent, "", false); !errors.Is(err, errForeignSource) {
		t.Fatal("accepted unowned legacy source", err)
	}
	if err := cleanupSource(parent, "", true); err != nil {
		t.Fatal("legacy source with verified SCM service", err)
	}
}
