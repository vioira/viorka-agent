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

func TestAuditLowResourceStart(t *testing.T) {
	for _, tc := range []string{"listeners", "xray grants", "sing-box grants"} {
		t.Run(tc, func(t *testing.T) {
			ctx := t.Context()
			m, dir, base := stoppedSingboxFixture(t)
			m.supported = func() bool { return true }
			if err := os.Chmod(m.root, 0700); err != nil {
				t.Fatal(err)
			}
			var journal *singboxUserJournal
			switch tc {
			case "listeners":
				for i := 1; i <= 8; i++ {
					s := *base.Services[0]
					s.ID, s.ListenPort = fmt.Sprintf("extra-%d", i), s.ListenPort+uint64(i)
					base.Services = append(base.Services, &s)
				}
			case "xray grants":
				base = renderCommand(t, "xray")
				base.Services[0].SharedUsers, base.Services[0].Uuid = true, ""
				dir = filepath.Join(m.root, base.Name)
				if err := os.Mkdir(dir, 0700); err != nil {
					t.Fatal(err)
				}
				mockSystemdState(m, base.Name, "inactive")
				if err := os.WriteFile(m.unitPath(base.Name), m.unit(base.Name, dir), 0644); err != nil {
					t.Fatal(err)
				}
				ledger := grantLedger{EngineID: "engine", Grants: make(map[string]v1.EngineUserChange)}
				for i := range lowResourceSharedUsers + 1 {
					id := fmt.Sprintf("g%d", i)
					ledger.Grants[id] = v1.EngineUserChange{Action: "ensure", GrantID: id, ServiceID: "service", Version: 1, Uuid: fmt.Sprintf("12345678-1234-4234-8234-%012d", i)}
				}
				if err := ledger.save(dir); err != nil {
					t.Fatal(err)
				}
			case "sing-box grants":
				var grant singboxGrant
				base, grant = sharedSingboxFixture(t, "socks5", "")
				journal = &singboxUserJournal{EngineID: "engine", Current: singboxUserConfig{Users: make(map[string]singboxUserRecord)}}
				for i := range lowResourceSharedUsers + 1 {
					g := grant
					journal.Serial++
					g.GrantID, g.Username, g.Mark = fmt.Sprintf("g%d", i), fmt.Sprintf("u%d", i), journal.Serial<<8
					record := singboxUserRecord{ServiceID: g.ServiceID, Version: 1, CredentialVersion: 1, User: &g}
					record.Meter = counterForUser(record, singboxMeterCounter{Generation: strings.Repeat("a", 32)})
					journal.Current.Users[g.GrantID] = record
				}
			}
			base.RunIntent = "stopped"
			if journal == nil {
				_, cleanup, code := m.prepareConfig(ctx, dir, base)
				if code != "" {
					t.Fatal(code)
				}
				cleanup()
			} else {
				generation, err := m.stageSingboxUsers(ctx, dir, base, journal.Current.grants())
				if err != nil {
					t.Fatal(err)
				}
				journal.Current.Command, journal.Current.Generation = base, generation
				if err := journal.save(ctx, dir); err != nil {
					t.Fatal(err)
				}
				if err := selectSingboxLink(dir, generation); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(m.unitPath(base.Name), m.managedUnit(base.Name, dir, true), 0644); err != nil {
					t.Fatal(err)
				}
			}
			state := managedState{EngineID: "engine", Command: base, Installed: true}
			if err := m.save(ctx, base.Name, state); err != nil {
				t.Fatal(err)
			}
			m.WithEngineProfile(base.Name)
			m.run = func(_ context.Context, path string, args ...string) error {
				if path == systemctl() {
					t.Fatalf("changed service state for over-budget configuration: %v", args)
				}
				return nil
			}
			start := v1.EngineCommand{Name: base.Name, Version: base.Version, Revision: base.Revision + 1, RunIntent: "running"}
			result, err := m.Execute(ctx, "engine", "engine.start", start)
			if err != nil || result.ErrorCode != "engine_invalid_config" || result.Status != "stopped" {
				t.Fatalf("over-budget start: %+v %v", result, err)
			}
			if saved, err := m.state(base.Name); err != nil || saved.Command.Revision != base.Revision || saved.Command.RunIntent != "stopped" {
				t.Fatalf("start changed saved state: %v", err)
			}
			if tc == "xray grants" {
				ledger, err := loadGrants(dir)
				if err != nil {
					t.Fatal(err)
				}
				ledger.Grants["g0"] = v1.EngineUserChange{Action: "revoke", GrantID: "g0", ServiceID: "service", Version: 2}
				if err := ledger.save(dir); err != nil {
					t.Fatal(err)
				}
				// The ledger now fits, but the native file still contains 129 users.
				result, err := m.Execute(ctx, "engine", "engine.start", start)
				if err != nil || result.ErrorCode != "engine_config_unavailable" {
					t.Fatalf("ignored stale shared configuration: %+v %v", result, err)
				}
				_, cleanup, code := m.prepareConfig(ctx, dir, base)
				if code != "" {
					t.Fatal(code)
				}
				cleanup()
				if err := m.checkStartProfile(dir, state, nil); err != nil {
					t.Fatalf("rejected 128 active grants plus a revocation: %v", err)
				}
			}
		})
	}
}
