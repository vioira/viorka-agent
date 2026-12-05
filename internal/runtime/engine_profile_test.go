package runtime

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

func TestSingleRunningEngineChecksSupervisor(t *testing.T) {
	m := NewManaged().WithEngineProfile("sing-box")
	m.root = t.TempDir()
	m.openrc, m.container = false, false
	if err := os.Mkdir(filepath.Join(m.root, "realm"), 0700); err != nil {
		t.Fatal(err)
	}
	// A stopped desired state is insufficient if the engine is still active.
	state := managedState{EngineID: "engine-realm", Command: v1.EngineCommand{Name: "realm", RunIntent: "stopped"}, Installed: true}
	if err := m.save(t.Context(), "realm", state); err != nil {
		t.Fatal(err)
	}
	status := "active"
	m.readSupervisor = func(_ context.Context, out io.Writer, _ string, args ...string) error {
		if len(args) < 3 || args[2] != "viorka-engine-realm.service" {
			t.Fatalf("unexpected supervisor call %v", args)
		}
		_, err := fmt.Fprintf(out, "ActiveState=%s\nFragmentPath=%s\nDropInPaths=\nNeedDaemonReload=no\n", status, m.unitPath("realm"))
		return err
	}
	if code, err := m.checkSingleRunningEngine(t.Context(), "sing-box"); code != "engine_invalid_config" || err == nil {
		t.Fatal(code, err)
	}
	status = "inactive"
	if code, err := m.checkSingleRunningEngine(t.Context(), "sing-box"); code != "" || err != nil {
		t.Fatal(code, err)
	}
}
