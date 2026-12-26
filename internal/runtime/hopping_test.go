//go:build !windows

package runtime

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

func TestHoppingListeners(t *testing.T) {
	service := &v1.EngineService{Enabled: true, Protocol: "hysteria2", ListenHost: "::", ListenPort: 443, HoppingPorts: "443,20000-30000,40000"}
	cmd := v1.EngineCommand{Name: "xray", RunIntent: "running", Services: []*v1.EngineService{service}}
	listeners, err := hoppingListeners(cmd)
	if err != nil || len(listeners) != 2 || listeners[0].Target.String() != "[::]:443" || listeners[1].Ports.Start != 40000 {
		t.Fatalf("unexpected ranges %+v: %v", listeners, err)
	}
	for _, host := range []string{"localhost", "127.0.0.1", "::1", "224.0.0.1", "fe80::1%en0"} {
		service.ListenHost = host
		if _, err = hoppingListeners(cmd); err == nil {
			t.Fatalf("accepted invalid listener %s", host)
		}
	}
	service.ListenHost = "0.0.0.0"
	service.Enabled = false
	if listeners, err = hoppingListeners(cmd); err != nil || len(listeners) != 0 {
		t.Fatal("disabled service forwarded", err)
	}
	service.Enabled = true
	cmd.RunIntent = "stopped"
	if listeners, err = hoppingListeners(cmd); err != nil || len(listeners) != 0 {
		t.Fatal("stopped service forwarded", err)
	}
}

func TestHoppingServiceHook(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		openrc, shared, failReload bool
	}{
		{name: "xray"}, {name: "sing-box", openrc: true, shared: true}, {name: "sing-box", failReload: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := NewManaged()
			m.container, m.openrc, m.units = false, tc.openrc, t.TempDir()
			dir := t.TempDir()
			unit := m.unitPath(tc.name)
			before := m.managedUnit(tc.name, dir, tc.shared)
			write := func(b []byte) {
				t.Helper()
				if err := os.WriteFile(unit, b, m.unitMode()); err != nil {
					t.Fatal(err)
				}
			}
			reloads := 0
			m.run = func(_ context.Context, _ string, args ...string) error {
				if len(args) != 1 || args[0] != "daemon-reload" {
					t.Fatalf("unexpected service call: %v", args)
				}
				reloads++
				if tc.failReload && reloads == 1 {
					return errors.New("reload failed")
				}
				return nil
			}
			write([]byte("external service"))
			if err := m.ensureHoppingHook(t.Context(), dir, tc.name); !errors.Is(err, os.ErrPermission) || hasHoppingHook(dir) {
				t.Fatal("touched external service", err)
			}
			write(before)
			err := m.ensureHoppingHook(t.Context(), dir, tc.name)
			unitData, readErr := os.ReadFile(unit)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if tc.failReload {
				if err == nil || reloads != 2 || !bytes.Equal(before, unitData) || hasHoppingHook(dir) {
					t.Fatal("failed install not rolled back", err)
				}
				return
			}
			if err != nil || !validHoppingHook(dir) || !bytes.Equal(unitData, m.managedUnit(tc.name, dir, tc.shared)) || !strings.Contains(string(unitData), filepath.Join(dir, hoppingHelper)+" hy2-hopping "+tc.name) {
				t.Fatal("missing typed pre-start hook", err)
			}
			if err = m.ensureHoppingHook(t.Context(), dir, tc.name); err != nil || reloads > 1 {
				t.Fatal("hook not idempotent", err)
			}
			if err = os.Chmod(filepath.Join(dir, hoppingHelper), 0755); err != nil {
				t.Fatal(err)
			}
			if err = m.ensureHoppingHook(t.Context(), dir, tc.name); !errors.Is(err, os.ErrPermission) {
				t.Fatal("accepted unsafe helper", err)
			}
		})
	}
}
