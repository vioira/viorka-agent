package runtime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

func bootstrapFixture(t *testing.T) (*Managed, string) {
	t.Helper()
	m, dir, _ := stoppedSingboxFixture(t)
	m.openrc, m.container = false, false
	m.supported = func() bool { return true }
	m.run = func(context.Context, string, ...string) error {
		t.Fatal("startup sync must not change service state")
		return nil
	}
	m.readSupervisor = func(_ context.Context, out io.Writer, _ string, args ...string) error {
		if args[0] != "show" {
			t.Fatalf("unexpected supervisor call: %v", args)
		}
		_, err := fmt.Fprintf(out, "ActiveState=active\nFragmentPath=%s\nDropInPaths=\nNeedDaemonReload=no\n", m.unitPath("sing-box"))
		return err
	}
	if err := os.Chmod(m.root, 0700); err != nil {
		t.Fatal(err)
	}
	c, _ := sharedSingboxFixture(t, "", "")
	c.OutboundIpMode = "ipv4_only"
	if err := m.save(t.Context(), "sing-box", managedState{EngineID: "id", Command: c, Installed: true}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.unitPath("sing-box"), m.managedUnit("sing-box", dir, true), 0644); err != nil {
		t.Fatal(err)
	}
	return m, dir
}

func assertCurrentBootstrap(t *testing.T, dir string) os.FileInfo {
	t.Helper()
	path := filepath.Join(dir, singboxBootstrap)
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0700 || !recoveryOwned(info) {
		t.Fatalf("unsafe helper: %v %v", info, err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("restore-users differs from the running Agent: %v", err)
	}
	return info
}

func TestSingboxBootstrapStartupSync(t *testing.T) {
	m, dir := bootstrapFixture(t)
	ctx := t.Context()
	before, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	// A metered installation can have no journal yet.
	if err := m.SyncSingboxBootstrap(ctx); err != nil {
		t.Fatal(err)
	}
	first := assertCurrentBootstrap(t, dir)
	if err := m.SyncSingboxBootstrap(ctx); err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(first, assertCurrentBootstrap(t, dir)) {
		t.Fatal("unchanged helper was replaced")
	}
	// A same-size stale build must be replaced atomically, including when
	// another process still has the old inode open.
	path := filepath.Join(dir, singboxBootstrap)
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteAt([]byte("old!"), 0); err != nil {
		t.Fatal(err)
	}
	if err := m.SyncSingboxBootstrap(ctx); err != nil {
		t.Fatal(err)
	}
	if os.SameFile(first, assertCurrentBootstrap(t, dir)) {
		t.Fatal("stale helper was overwritten in place")
	}
	var head [4]byte
	if _, err := f.ReadAt(head[:], 0); err != nil || string(head[:]) != "old!" {
		t.Fatal("old open image changed", err)
	}
	if after, err := os.ReadFile(filepath.Join(dir, "state.json")); err != nil || !bytes.Equal(before, after) {
		t.Fatal("startup changed the engine state", err)
	}
}

func TestSingboxBootstrapAfterMeteringDisabled(t *testing.T) {
	m, dir := bootstrapFixture(t)
	ctx := t.Context()
	state, err := m.state("sing-box")
	if err != nil {
		t.Fatal(err)
	}
	state.Command.SingboxMetering = false
	state.Command.Services = nil
	if err := m.save(ctx, "sing-box", state); err != nil {
		t.Fatal(err)
	}
	journal := singboxUserJournal{EngineID: state.EngineID, Current: singboxUserConfig{
		Generation: ".conf-current", Command: state.Command,
	}}
	if err := journal.save(ctx, dir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, singboxBootstrap), []byte("old"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := m.SyncSingboxBootstrap(ctx); err != nil {
		t.Fatal(err)
	}
	assertCurrentBootstrap(t, dir)
}

func stoppedMeteredFixture(t *testing.T) (*Managed, string, singboxUserJournal) {
	t.Helper()
	m, dir, c := stoppedSingboxFixture(t)
	m.supported = func() bool { return true }
	m.detectExternal = func(string) bool { return false }
	m.dropUserMeter = func(context.Context) error { return nil }
	if err := os.Chmod(m.root, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, c.Name), []byte("fixture"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.unitPath(c.Name), m.managedUnit(c.Name, dir, true), 0644); err != nil {
		t.Fatal(err)
	}
	c.Services, c.RunIntent, c.SingboxMetering = nil, "stopped", true
	generation, err := m.stageSingboxUsers(t.Context(), dir, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := selectSingboxLink(dir, generation); err != nil {
		t.Fatal(err)
	}
	journal := singboxUserJournal{EngineID: "engine", Serial: 7, Current: singboxUserConfig{
		Generation: generation, Command: c, Users: map[string]singboxUserRecord{
			"revoked": {Version: 3, CredentialVersion: 2, ServiceID: "service"},
		},
	}}
	if err := journal.save(t.Context(), dir); err != nil {
		t.Fatal(err)
	}
	if err := m.save(t.Context(), c.Name, managedState{EngineID: journal.EngineID, Command: c, Installed: true}); err != nil {
		t.Fatal(err)
	}
	return m, dir, journal
}

func TestAuditBootstrapLeak(t *testing.T) {
	m, dir, journal := stoppedMeteredFixture(t)
	if err := os.WriteFile(filepath.Join(dir, singboxBootstrap), []byte("unsafe mode"), 0600); err != nil {
		t.Fatal(err)
	}
	next := journal.Current.Command
	next.SingboxMetering = false
	for range 3 {
		next.Revision++
		result, err := m.Execute(t.Context(), journal.EngineID, "engine.apply", next)
		if err != nil || result.ErrorCode != "engine_io_failed" {
			t.Fatalf("expected helper failure: %+v %v", result, err)
		}
		dirs, err := filepath.Glob(filepath.Join(dir, ".conf-*"))
		if err != nil || len(dirs) != 1 || filepath.Base(dirs[0]) != journal.Current.Generation {
			t.Fatalf("lost active generation or leaked candidate: %v %v", dirs, err)
		}
		saved, err := loadSingboxUserJournal(dir, journal.EngineID)
		if err != nil || saved.Pending != nil || saved.Current.Generation != journal.Current.Generation {
			t.Fatalf("failed publish changed journal: %v", err)
		}
	}
}

func TestAuditReinstallAfterMetered(t *testing.T) {
	ctx := t.Context()
	m, dir, journal := stoppedMeteredFixture(t)
	command := journal.Current.Command
	command.SingboxMetering = false
	execute := func(op string, c v1.EngineCommand) {
		t.Helper()
		result, err := m.Execute(ctx, journal.EngineID, op, c)
		if err != nil || result.ErrorCode != "" {
			t.Fatalf("%s failed: %+v %v", op, result, err)
		}
	}
	command.Revision++
	execute("engine.uninstall", command)
	m.dropUserMeter = func(context.Context) error {
		t.Fatal("plain reinstall touched the user meter")
		return nil
	}
	m.download = func(_ context.Context, _ v1.EngineRelease, dir string, _ string) (string, error) {
		return stageBinaryFixture(dir, []byte("fixture"))
	}
	command.Revision++
	execute("engine.install", installFixtureCommand(t, command))
	if err := m.SyncSingboxBootstrap(ctx); err != nil {
		t.Fatal(err)
	}
	command.Revision++
	command.Version = "1.14.6"
	execute("engine.upgrade", mockSingboxUpgradeRelease(t, command))
	command.Revision++
	command.OutboundIpMode = "ipv4_only"
	execute("engine.apply", command)
	if snapshot, code := m.recoverySnapshot(ctx, command.Name); code != "" || snapshot == nil || snapshot.Command.Revision != command.Revision {
		t.Fatalf("ordinary configuration recovery failed: %s", code)
	}
	if _, err := os.Lstat(filepath.Join(dir, singboxBootstrap)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("plain installation synchronized an unused helper: %v", err)
	}
	saved, err := loadSingboxUserJournal(dir, journal.EngineID)
	if err != nil || saved.Serial != journal.Serial || saved.Current.Generation != "" || saved.Current.Users["revoked"] != journal.Current.Users["revoked"] {
		t.Fatalf("lost revocation or left a stale generation: %v", err)
	}
}

func TestSingboxBootstrapSyncBoundaries(t *testing.T) {
	for _, tc := range []string{"other profile", "uninstalled", "unwrapped", "plain with empty journal", "wrapped missing journal", "foreign unit", "drop-in", "unsafe mode", "symlink", "cancelled", "bad journal"} {
		t.Run(tc, func(t *testing.T) {
			m, dir := bootstrapFixture(t)
			path := filepath.Join(dir, singboxBootstrap)
			ctx := t.Context()
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			wantError := true
			if tc == "symlink" {
				must(os.WriteFile(filepath.Join(dir, "other"), []byte("old"), 0700))
				must(os.Symlink("other", path))
			} else {
				must(os.WriteFile(path, []byte("old"), 0700))
			}
			switch tc {
			case "other profile":
				m.WithEngineProfile("xray")
				wantError = false
			case "uninstalled", "unwrapped", "plain with empty journal", "wrapped missing journal":
				state, err := m.state("sing-box")
				must(err)
				state.Installed = tc != "uninstalled"
				state.Command.SingboxMetering = false
				state.Command.Services = nil
				must(m.save(ctx, "sing-box", state))
				if tc == "wrapped missing journal" {
					break
				}
				if tc == "plain with empty journal" {
					must(singboxUserJournal{EngineID: state.EngineID}.save(ctx, dir))
				}
				must(os.WriteFile(m.unitPath("sing-box"), m.unit("sing-box", dir), 0644))
				wantError = false
			case "foreign unit":
				must(os.WriteFile(m.unitPath("sing-box"), []byte(unitMarker+"other"), 0644))
			case "drop-in":
				m.readSupervisor = func(_ context.Context, w io.Writer, _ string, _ ...string) error {
					_, err := fmt.Fprintf(w, "FragmentPath=%s\nDropInPaths=/override\nNeedDaemonReload=no\n", m.unitPath("sing-box"))
					return err
				}
			case "unsafe mode":
				must(os.Chmod(path, 0755))
			case "cancelled":
				cancelled, cancel := context.WithCancel(ctx)
				cancel()
				if err := m.installSingboxBootstrap(cancelled, dir); !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
				ctx = cancelled
			case "bad journal":
				must(os.WriteFile(filepath.Join(dir, singboxUserFile), []byte("{"), 0600))
			}
			if err := m.SyncSingboxBootstrap(ctx); (err != nil) != wantError {
				t.Fatalf("sync error = %v", err)
			}
			if got, err := os.ReadFile(path); err != nil || string(got) != "old" {
				t.Fatalf("unexpected replacement: %v", err)
			}
		})
	}
}
