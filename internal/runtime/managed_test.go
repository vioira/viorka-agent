package runtime

import (
	"context"
	"errors"
	"fmt"
	v1 "github.com/vioira/viorka-agent/protocol/v1"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func installFixtureCommand(t *testing.T, c v1.EngineCommand) v1.EngineCommand {
	t.Helper()
	seed, ok := HostEnginePlatform().ReleaseFor(c.Name, c.Version)
	if !ok {
		t.Fatalf("missing release fixture for %s %s", c.Name, c.Version)
	}
	c.ReleaseSHA256 = seed.SHA256
	return c
}

func TestManagedInstallApplyAndManualStop(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	units := filepath.Join(root, "units")
	if err = os.Mkdir(units, 0700); err != nil {
		t.Fatal(err)
	}
	m := newManagedWithMockVersion()
	m.root = filepath.Join(root, "engines")
	m.units = units
	m.supported = func() bool { return true }
	m.detectExternal = func(string) bool { return false }
	m.download = func(_ context.Context, _ v1.EngineRelease, dir string, _ string) (string, error) {
		return stageBinaryFixture(dir, []byte("test executable fixture"))
	}
	var listener net.Listener
	var starts int
	var boot bool
	t.Cleanup(func() {
		if listener != nil {
			listener.Close()
		}
	})
	target, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	targetPort := uint64(target.Addr().(*net.TCPAddr).Port)
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listenPort := uint64(free.Addr().(*net.TCPAddr).Port)
	free.Close()
	m.run = func(_ context.Context, path string, args ...string) error {
		if path != systemctl() {
			return nil
		}
		switch args[0] {
		case "is-active":
			if listener == nil {
				return errors.New("inactive")
			}
		case "enable":
			boot = true
		case "disable":
			boot = false
		case "start", "restart":
			starts++
			if listener != nil {
				listener.Close()
			}
			listener, err = net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.FormatUint(listenPort, 10)))
			return err
		case "stop":
			if listener != nil {
				listener.Close()
				listener = nil
			}
		}
		return nil
	}
	m.readSupervisor = func(_ context.Context, w io.Writer, path string, args ...string) error {
		if path != systemctl() || args[0] != "show" {
			t.Fatalf("unexpected recovery supervisor operation: %v", args)
		}
		status := "inactive"
		if listener != nil {
			status = "active"
		}
		_, err := fmt.Fprintf(w, "ActiveState=%s\nFragmentPath=%s\nDropInPaths=\nNeedDaemonReload=no\n", status, m.unitPath("realm"))
		return err
	}
	ctx := context.Background()
	c := v1.EngineCommand{Name: "realm", Version: v1.EngineMinimumVersion("realm"), Revision: 1, RunIntent: "running", Services: []*v1.EngineService{}}
	result, err := m.Execute(ctx, "engine", "engine.install", installFixtureCommand(t, c))
	if err != nil || result.Status != "installed" || result.ErrorCode != "" || starts != 0 {
		t.Fatalf("install %+v %v starts=%d", result, err, starts)
	}
	startEmpty := c
	startEmpty.Revision++
	diagnosticCtx, diagnostics := TrackDiagnostics(ctx, nil)
	emptyStart, err := m.Execute(diagnosticCtx, "engine", "engine.start", startEmpty)
	if err != nil || emptyStart.ErrorCode != "engine_invalid_config" || starts != 0 || diagnostics.Result(emptyStart.ErrorCode).Message != "没有可启动的入口，请检查服务开关、流量限额和计量健康" {
		t.Fatalf("missing zero-listener diagnostic: %+v %v", emptyStart, err)
	}
	emptyCheck := c
	emptyCheck.RecoveryCheck = true
	emptyResult, err := m.Execute(ctx, "engine", "engine.inspect", emptyCheck)
	if err != nil || emptyResult.ErrorCode != "" || emptyResult.Recovery == nil || len(emptyResult.Recovery.Command.Services) != 0 || starts != 0 {
		t.Fatalf("empty installed recovery: %+v %v", emptyResult, err)
	}
	unexpected := filepath.Join(m.root, c.Name, configName(c.Name))
	if err = os.WriteFile(unexpected, []byte("unexpected"), 0600); err != nil {
		t.Fatal(err)
	}
	emptyResult, err = m.Execute(ctx, "engine", "engine.inspect", emptyCheck)
	if err != nil || emptyResult.ErrorCode != "engine_config_unavailable" || emptyResult.Recovery != nil {
		t.Fatalf("unexpected configuration treated as empty: %+v %v", emptyResult, err)
	}
	if err = os.Remove(unexpected); err != nil {
		t.Fatal(err)
	}
	c.Revision = 2
	c.Services = []*v1.EngineService{{ID: "tcp", Name: "TCP", Enabled: true, ListenHost: "127.0.0.1", ListenPort: listenPort, TargetHost: "127.0.0.1", TargetPort: targetPort}}
	result, err = m.Execute(ctx, "engine", "engine.apply", c)
	if err != nil || result.Status != "running" || result.ErrorCode != "" || !boot {
		t.Fatalf("apply %+v %v", result, err)
	}
	inspect := c
	inspect.Services = nil
	inspect.Revision = 3
	inspect.IncludeConfig = true
	readResult, readErr := m.Execute(ctx, "engine", "engine.inspect", inspect)
	if readErr != nil || readResult.ErrorCode != "" || readResult.Configuration == nil || starts != 1 || readResult.Configuration.Revision != c.Revision {
		t.Fatalf("configuration read restarted engine or lost revision: %+v %v", readResult, readErr)
	}
	probe := inspect
	probe.IncludeConfig = false
	probe.RelayProbe = &v1.RelayProbe{RuleID: "tcp", AppliedRevision: c.Revision}
	checked, err := m.Execute(ctx, "engine", "engine.inspect", probe)
	if err != nil || checked.RelayProbe == nil || checked.RelayProbe.Listen != "passed" || checked.RelayProbe.Dial != "passed" || starts != 1 {
		t.Fatalf("read-only relay probe: %+v %v", checked, err)
	}
	probe.RelayProbe.RuleID = "unknown"
	checked, err = m.Execute(ctx, "engine", "engine.inspect", probe)
	if err != nil || checked.RelayProbe != nil || checked.ErrorCode != "engine_result_unknown" {
		t.Fatal("unbound relay probe", checked, err)
	}
	// A restored Panel can have an older revision than the Agent. The
	// authenticated recovery check reads the actual managed state without
	// changing the revision, starting the process or returning native files.
	recovery := inspect
	recovery.Revision = 1
	recovery.IncludeConfig = false
	recovery.RecoveryCheck = true
	observed, readErr := m.Execute(ctx, "engine", "engine.inspect", recovery)
	if readErr != nil || observed.ErrorCode != "" || observed.Recovery == nil || observed.Recovery.Command.Revision != c.Revision || observed.Configuration != nil || starts != 1 {
		t.Fatalf("recovery inspection changed the engine or lost state: %+v %v", observed, readErr)
	}
	foreign, err := m.Execute(ctx, "other", "engine.inspect", recovery)
	if err != nil || foreign.ErrorCode != "engine_external" || foreign.Recovery != nil {
		t.Fatalf("foreign engine recovery accepted: %+v %v", foreign, err)
	}
	live := listener
	preview, err := m.Execute(ctx, "replacement-node", v1.EngineRecoverOperation, v1.EngineCommand{Name: c.Name, Version: c.Version, RunIntent: "running", Services: []*v1.EngineService{}})
	if err != nil || preview.Recovery == nil || preview.Recovery.EngineID != "engine" || preview.Status != "running" || starts != 1 || listener != live {
		t.Fatalf("recovery changed the live service: %+v %v", preview, err)
	}
	stop := c
	stop.Revision = 3
	stop.Services = nil
	stop.RunIntent = "stopped"
	result, err = m.Execute(ctx, "engine", "engine.stop", stop)
	if err != nil || result.Status != "stopped" || boot || listener != nil {
		t.Fatalf("stop %+v %v", result, err)
	}
	c.Revision = 4
	c.RunIntent = "stopped"
	c.Services[0].Name = "edited"
	result, err = m.Execute(ctx, "engine", "engine.apply", c)
	if err != nil || result.ErrorCode != "" || result.Status != "stopped" || starts != 1 || boot {
		t.Fatalf("stopped apply %+v %v starts %d", result, err, starts)
	}
	actual, err := m.state("realm")
	if err != nil || actual.Command.Revision != 4 || actual.Command.RunIntent != "stopped" {
		t.Fatal("state", err)
	}
	snapshots, err := m.RecoverySnapshots(ctx)
	if err != nil || len(snapshots) != 1 || snapshots[0].EngineID != "engine" || snapshots[0].Command.Services[0].Name != "edited" || snapshots[0].Command.Revision != 4 || snapshots[0].Command.RunIntent != "stopped" || starts != 1 {
		t.Fatal("recovery lost applied config or restarted engine", err)
	}
	// A second identity cannot take over the same managed directory.
	c.Revision = 5
	result, err = m.Execute(ctx, "other", "engine.apply", c)
	if err != nil || result.ErrorCode != "engine_external" {
		t.Fatalf("takeover %+v %v", result, err)
	}

	// Uninstall a running engine with applied services, without an empty apply first.
	start := c
	start.Services = nil
	start.RunIntent = "running"
	result, err = m.Execute(ctx, "engine", "engine.start", start)
	if err != nil || result.ErrorCode != "" || listener == nil || !boot {
		t.Fatalf("restart before uninstall: %+v %v", result, err)
	}
	start.Revision++
	result, err = m.Execute(ctx, "engine", "engine.uninstall", start)
	if err != nil || result.ErrorCode != "" || result.Status != "not_installed" || listener != nil || boot {
		t.Fatalf("uninstall with services: %+v %v", result, err)
	}
	for _, path := range []string{m.unitPath(c.Name), filepath.Join(m.root, c.Name, c.Name)} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("uninstall retained %s: %v", path, err)
		}
	}
	actual, err = m.state(c.Name)
	if err != nil || actual.Installed || len(actual.Command.Services) != 0 {
		t.Fatalf("uninstalled state: %+v %v", actual, err)
	}

}

func TestManagedInspectNotInstalled(t *testing.T) {
	for _, saved := range []bool{false, true} {
		t.Run(strconv.FormatBool(saved), func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			m := newManagedWithMockVersion()
			m.root = filepath.Join(root, "engines")
			m.units = filepath.Join(root, "units")
			m.supported = func() bool { return true }
			m.run = func(context.Context, string, ...string) error {
				t.Fatal("inspect of absent engine must not invoke supervisor")
				return nil
			}
			c := v1.EngineCommand{Name: "sing-box", Version: v1.EngineMinimumVersion("sing-box"), Revision: 2, RunIntent: "stopped"}
			if saved {
				if err := privateDirectory(filepath.Join(m.root, c.Name)); err != nil {
					t.Fatal(err)
				}
				previous := c
				previous.Revision = 1
				if err := m.save(context.Background(), c.Name, managedState{EngineID: "engine", Command: previous, Installed: false}); err != nil {
					t.Fatal(err)
				}
			}
			result, err := m.Execute(context.Background(), "engine", "engine.inspect", c)
			if err != nil || result.ErrorCode != "" || result.Status != "not_installed" {
				t.Fatalf("inspect: %+v %v", result, err)
			}
			// Inspect must not turn an absent engine into an installed one.
			actual, err := m.state(c.Name)
			if saved {
				if err != nil || actual.Installed || actual.Command.Revision != 1 {
					t.Fatalf("state changed: %+v %v", actual, err)
				}
			} else if !os.IsNotExist(err) {
				t.Fatalf("unexpected state: %+v %v", actual, err)
			} else if _, err := os.Lstat(m.root); !os.IsNotExist(err) {
				t.Fatalf("inspection created the engine directory: %v", err)
			}
			result, err = m.Execute(context.Background(), "engine", "engine.start", c)
			if err != nil || result.ErrorCode != "engine_unsupported" {
				t.Fatalf("start without installation: %+v %v", result, err)
			}
		})
	}
}

// These lifecycle fixtures substitute the process runner for all engine and
// supervisor commands. Route their version probes through the same test runner.
func newManagedWithMockVersion() *Managed {
	m := NewManaged()
	m.container, m.openrc = false, false // This fixture mocks systemd by default.
	m.checkVersion = func(ctx context.Context, path string, c v1.EngineCommand) error {
		if c.Name == "realm" {
			return m.run(ctx, path, "--version")
		}
		return m.run(ctx, path, "version")
	}
	return m
}

func TestStopConfirmsInactiveAfterFailedUnit(t *testing.T) {
	m, _, c := stoppedSingboxFixture(t)
	m.supported = func() bool { return true }
	if err := os.Chmod(m.root, 0700); err != nil {
		t.Fatal(err)
	}
	c.Services = nil
	if err := m.save(t.Context(), c.Name, managedState{EngineID: "id", Command: c, Installed: true}); err != nil {
		t.Fatal(err)
	}
	c.Revision++
	c.RunIntent = "stopped"
	mockSystemdState(m, c.Name, "failed")
	stops := 0
	m.run = func(_ context.Context, _ string, args ...string) error {
		if args[0] == "stop" {
			stops++
			if stops == 2 {
				mockSystemdState(m, c.Name, "inactive")
			}
		}
		return nil
	}
	r, err := m.Execute(t.Context(), "id", "engine.stop", c)
	if err != nil || stops != 1 || r.ErrorCode != "engine_result_unknown" || r.Status != "unknown" {
		t.Fatalf("failed state reported as stopped: %+v %v", r, err)
	}
	r, err = m.Execute(t.Context(), "id", "engine.stop", c)
	if err != nil || stops != 2 || r.ErrorCode != "" || r.Status != "stopped" {
		t.Fatalf("confirmed stop: %+v %v", r, err)
	}
}

func TestApplySaveFailureRestoresPublishedConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name, engine                 string
		renamed, running, lostStatus bool
	}{
		{"before rename", "sing-box", false, false, false},
		{"after rename", "sing-box", true, false, false},
		{"running single file", "xray", true, true, false},
		{"unconfirmed rollback", "sing-box", false, false, true},
		{"unconfirmed single file", "xray", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newManagedWithMockVersion()
			m.supported = func() bool { return true }
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			m.root, m.units = filepath.Join(root, "engines"), root
			dir := filepath.Join(m.root, tc.engine)
			if err := privateDirectory(dir); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(m.unitPath(tc.engine), m.unit(tc.engine, dir), 0644); err != nil {
				t.Fatal(err)
			}
			c := renderCommand(t, tc.engine)
			c.OutboundIpMode = v1.OutboundDualStack
			wantStatus := "stopped"
			if tc.running {
				listener, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				defer listener.Close()
				c.Services[0] = &v1.EngineService{
					ID: "local", Name: "local", Protocol: "socks5", Enabled: true,
					ListenHost: "127.0.0.1", ListenPort: uint64(listener.Addr().(*net.TCPAddr).Port),
					Username: "fixture-user", Password: "fixture-password", ShortIds: []string{},
				}
				mockSystemdState(m, c.Name, "active")
				wantStatus = "running"
			} else {
				c.Services, c.RunIntent = nil, "stopped"
				mockSystemdState(m, c.Name, "inactive")
			}
			old := managedState{EngineID: "engine", Command: c, Installed: true}
			if err := m.save(t.Context(), c.Name, old); err != nil {
				t.Fatal(err)
			}
			restarts, stops, enabled := 0, 0, tc.running
			m.run = func(_ context.Context, path string, args ...string) error {
				if path == systemctl() {
					switch args[0] {
					case "disable":
						enabled = false
					case "stop":
						stops++
						if tc.running {
							mockSystemdState(m, c.Name, "inactive")
						}
					case "restart":
						restarts++
						mockSystemdState(m, c.Name, "active")
					case "enable":
						enabled = true
					}
				}
				return nil
			}
			_, cleanup, code := m.prepareConfig(t.Context(), dir, c)
			if code != "" {
				t.Fatal(code)
			}
			if cleanup != nil {
				cleanup()
			}
			next := c
			next.Revision++
			next.OutboundIpMode = v1.OutboundIPv4Only
			injected := false
			ctx, _ := TrackDiagnostics(t.Context(), func(stage string) error {
				if stage != "persist_state" || injected {
					return nil
				}
				injected = true
				if tc.renamed {
					// Simulate a directory sync failure after publishing state.json.
					if err := m.save(t.Context(), next.Name, managedState{EngineID: "engine", Command: next, Installed: true}); err != nil {
						t.Fatal(err)
					}
				}
				if tc.lostStatus {
					m.readSupervisor = func(context.Context, io.Writer, string, ...string) error { return os.ErrPermission }
				}
				return os.ErrPermission
			})
			r, err := m.Execute(ctx, "engine", "engine.apply", next)
			wantCode, generations := "engine_io_failed", 1
			if tc.lostStatus {
				wantCode, wantStatus, generations = "engine_rollback_failed", "degraded", 2
			}
			if err != nil || !injected || r.ErrorCode != wantCode || r.Status != wantStatus || enabled != tc.running ||
				tc.running && (restarts != 2 || stops != 1) || !tc.running && restarts != 0 {
				t.Fatalf("save failure: %+v err=%v injected=%v restarts=%d stops=%d enabled=%v", r, err, injected, restarts, stops, enabled)
			}
			if st, err := m.state(c.Name); err != nil || st.Command.Revision != c.Revision || st.Command.OutboundIpMode != c.OutboundIpMode {
				t.Fatalf("previous revision not restored: %v", err)
			}
			if err := m.verifyBaseConfig(dir, old); err != nil {
				t.Fatal("previous configuration not restored", err)
			}
			if c.Name == "sing-box" {
				if dirs, err := filepath.Glob(filepath.Join(dir, ".conf-*")); err != nil || len(dirs) != generations {
					t.Fatal("unexpected retained generations", dirs, err)
				}
			} else {
				data, err := os.ReadFile(filepath.Join(dir, "pending-"+configName(c.Name)))
				if tc.lostStatus {
					expected, renderErr := m.renderManaged(dir, next, nil)
					if err != nil || renderErr != nil || string(data) != string(expected) {
						t.Fatal("lost candidate after unconfirmed rollback", err, renderErr)
					}
				} else if !os.IsNotExist(err) {
					t.Fatal("left candidate after confirmed rollback", err)
				}
			}
		})
	}
}
