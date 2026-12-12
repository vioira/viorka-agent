//go:build !windows

package app

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestEngineUninstallRequiresManagedConfig(t *testing.T) {
	root, other := t.TempDir(), t.TempDir()
	write := func(home string, probe bool) string {
		t.Helper()
		dir := filepath.Join(home, ".viorka-agent")
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		config := fmt.Sprintf(`{"panel_url":"https://panel.test","node_name":"node","state_dir":"private","probe_only":%t}`, probe)
		path := filepath.Join(dir, "agent.json")
		if err := os.WriteFile(path, []byte(config), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	check := func(home string, want ...string) {
		t.Helper()
		dirs, err := engineUninstallDirs(home, root)
		if err != nil || !slices.Equal(dirs, want) {
			t.Fatalf("got %v %v, want %v", dirs, err, want)
		}
	}
	check(root) // Repeat after purging the probe's files.
	write(root, true)
	check(root)
	write(other, false)
	check(other) // A foreground install must respect the system probe too.
	path := write(root, false)
	check(root, filepath.Join(root, ".viorka-agent", "private"))
	check(other, filepath.Join(other, ".viorka-agent", "private"), filepath.Join(root, ".viorka-agent", "private"))
	write(other, true)
	check(other)
	if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if dirs, err := engineUninstallDirs(root, root); err == nil || len(dirs) > 0 {
		t.Fatal("malformed configuration allowed engine cleanup")
	}
}
