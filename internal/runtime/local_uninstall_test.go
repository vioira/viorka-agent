package runtime

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

type stoppedOpenRC struct{}

func (stoppedOpenRC) Error() string { return "stopped" }
func (stoppedOpenRC) ExitCode() int { return 3 }

func TestUninstallLocalSelectedEngine(t *testing.T) {
	for _, manager := range []string{"systemd", "openrc"} {
		t.Run(manager, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			m := NewManaged()
			m.container = false // This fixture mocks a native init manager.
			m.hostRoot, m.root, m.units = root, filepath.Join(root, "engines"), filepath.Join(root, "units")
			m.runlevels, m.openrc = filepath.Join(root, "levels"), manager == "openrc"
			m.supported = func() bool { return true }
			for _, dir := range []string{m.units, m.runlevels} {
				if err := os.Mkdir(dir, 0700); err != nil {
					t.Fatal(err)
				}
			}
			ctx := context.Background()
			for _, name := range []string{"sing-box", "realm"} {
				dir := filepath.Join(m.root, name)
				if err := os.MkdirAll(dir, 0700); err != nil {
					t.Fatal(err)
				}
				if err := m.save(ctx, name, managedState{EngineID: name, Command: v1.EngineCommand{Name: name}, Installed: true}); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(m.unitPath(name), m.unit(name, dir), m.unitMode()); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, name), []byte("binary"), 0700); err != nil {
					t.Fatal(err)
				}
			}
			selected := "sing-box"
			calls := 0
			m.run = func(_ context.Context, _ string, args ...string) error {
				calls++
				command := strings.Join(args, " ")
				if selected == "sing-box" && strings.Contains(command, "realm") {
					t.Fatalf("changed unselected engine: %s", command)
				}
				if strings.HasSuffix(command, " status") {
					return stoppedOpenRC{}
				}
				return nil
			}
			m.readSupervisor = func(_ context.Context, out io.Writer, _ string, args ...string) error {
				unit := m.unitPath(selected)
				if _, err := os.Lstat(unit); os.IsNotExist(err) {
					_, err = fmt.Fprint(out, "LoadState=not-found\nActiveState=inactive\n")
					return err
				}
				_, err := fmt.Fprintf(out, "ActiveState=failed\nFragmentPath=%s\nDropInPaths=\nNeedDaemonReload=no\n", unit)
				return err
			}
			dir := filepath.Join(m.root, selected)
			config := filepath.Join(dir, "config.json")
			if err := os.WriteFile(config, []byte("keep"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(m.unitPath(selected), append(m.unit(selected, dir), '#'), m.unitMode()); err != nil {
				t.Fatal(err)
			}
			if m.UninstallLocal(ctx, selected, true) == nil || calls != 0 {
				t.Fatal("accepted a modified service")
			}
			if err := os.WriteFile(m.unitPath(selected), m.unit(selected, dir), m.unitMode()); err != nil {
				t.Fatal(err)
			}
			if m.openrc {
				override := filepath.Join(root, "etc", "conf.d", "viorka-engine-sing-box.default")
				if err := os.MkdirAll(filepath.Dir(override), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(override, []byte("stop() { exit 99; }"), 0600); err != nil {
					t.Fatal(err)
				}
				if m.UninstallLocal(ctx, selected, true) == nil || calls != 0 {
					t.Fatal("accepted a runlevel-specific OpenRC override")
				}
				if err := os.Remove(override); err != nil {
					t.Fatal(err)
				}
			}
			if err := m.UninstallLocal(ctx, selected, false); err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{m.unitPath(selected), filepath.Join(dir, selected)} {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatalf("left %s", path)
				}
			}
			if data, err := os.ReadFile(config); err != nil || string(data) != "keep" {
				t.Fatal("lost configuration")
			}
			if m.openrc {
				level := filepath.Join(root, "symlinked-level")
				if err := os.Mkdir(level, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(m.unitPath(selected), filepath.Join(level, "viorka-engine-"+selected)); err != nil {
					t.Fatal(err)
				}
				link := filepath.Join(m.runlevels, "custom")
				if err := os.Symlink(level, link); err != nil {
					t.Fatal(err)
				}
				if m.UninstallLocal(ctx, selected, true) == nil {
					t.Fatal("ignored residual membership in a symlinked OpenRC runlevel")
				}
				if err := os.Remove(link); err != nil {
					t.Fatal(err)
				}
			}
			// Panel uninstall can leave the rollback binary behind.
			previous := filepath.Join(dir, "previous-binary")
			if err := os.WriteFile(previous, []byte("previous"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := m.UninstallLocal(ctx, selected, false); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Lstat(previous); !os.IsNotExist(err) {
				t.Fatalf("left previous binary: %v", err)
			}
			if err := m.UninstallLocal(ctx, selected, true); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(dir); !os.IsNotExist(err) {
				t.Fatal("left purged directory")
			}
			if _, err := os.Stat(m.unitPath("realm")); err != nil {
				t.Fatal(err)
			}
			selected = "realm"
			dir = filepath.Join(m.root, selected)
			// Realm services in v0.3.4 did not yet have an admission hook.
			lines := strings.Split(string(m.unit(selected, dir)), "\n")
			var legacy []string
			for _, line := range lines {
				if !strings.Contains(line, "restore-admission realm-admission") {
					legacy = append(legacy, line)
				}
			}
			if err := os.WriteFile(m.unitPath(selected), []byte(strings.Join(legacy, "\n")), m.unitMode()); err != nil {
				t.Fatal(err)
			}
			if err := m.UninstallLocal(ctx, selected, true); err != nil {
				t.Fatal(err)
			}
		})
	}
}
