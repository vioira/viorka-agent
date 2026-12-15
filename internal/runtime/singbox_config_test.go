package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

func singboxFixture(t *testing.T) (*Managed, string, v1.EngineCommand) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m := newManagedWithMockVersion()
	m.root = root
	m.units = filepath.Join(root, "units")
	dir := filepath.Join(root, "sing-box")
	for _, p := range []string{dir, m.units} {
		if err := os.Mkdir(p, 0700); err != nil {
			t.Fatal(err)
		}
	}
	m.run = func(context.Context, string, ...string) error { return nil }
	mockSystemdState(m, "sing-box", "inactive")
	c := renderCommand(t, "sing-box")
	if err := os.WriteFile(m.unitPath(c.Name), m.unit(c.Name, dir), 0644); err != nil {
		t.Fatal(err)
	}
	return m, dir, c
}

func mockSystemdState(m *Managed, name, status string) {
	m.readSupervisor = func(_ context.Context, out io.Writer, _ string, _ ...string) error {
		_, err := fmt.Fprintf(out, "ActiveState=%s\nFragmentPath=%s\nDropInPaths=\nNeedDaemonReload=no\n", status, m.unitPath(name))
		return err
	}
}

// A stopped fixture has no engine processes, including on hosts without procfs.
func stoppedSingboxFixture(t *testing.T) (*Managed, string, v1.EngineCommand) {
	t.Helper()
	m, dir, c := singboxFixture(t)
	m.hostRoot = t.TempDir()
	if err := os.Mkdir(filepath.Join(m.hostRoot, "proc"), 0700); err != nil {
		t.Fatal(err)
	}
	return m, dir, c
}

func TestSingboxFiles(t *testing.T) {
	c := renderCommand(t, "sing-box")
	second := *c.Services[0]
	second.ID = "reality-2"
	second.ListenPort++
	c.Services = append(c.Services, &second)
	files, err := renderSingboxFiles(c)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 4 {
		t.Fatal(files)
	}
	for name, data := range files {
		if !json.Valid(data) {
			t.Fatal(name)
		}
	}
	var egress struct {
		Route struct {
			Final string `json:"final"`
			Rules []struct {
				Inbound []string `json:"inbound"`
			} `json:"rules"`
		} `json:"route"`
	}
	if err := json.Unmarshal(files["00-egress.json"], &egress); err != nil {
		t.Fatal(err)
	}
	if egress.Route.Final != "sb-egress-direct" || len(egress.Route.Rules) != 0 {
		t.Fatal(egress)
	}
	c.Routing = &v1.EngineRouting{Final: "direct", Sniff: true}
	explicit, err := renderSingboxFiles(c)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(explicit["00-egress.json"], &egress); err != nil || len(egress.Route.Rules) != 1 || len(egress.Route.Rules[0].Inbound) != 2 {
		t.Fatal("explicit sniff rule missing", egress, err)
	}
	if strings.Contains(string(files["01-service.json"]), "reality-2") {
		t.Fatal("mixed services")
	}
	c.Services[1].Enabled = false
	files, err = renderSingboxFiles(c)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := files["01-reality-2.json"]; ok {
		t.Fatal("disabled service retained")
	}
	c.Services[0].ID = "../../escape"
	if _, err = renderSingboxFiles(c); err == nil {
		t.Fatal("path traversal accepted")
	}
}

func TestSingboxInitialGenerationAndRollback(t *testing.T) {
	m, dir, c := singboxFixture(t)
	unitPath := filepath.Join(m.units, "viorka-engine-sing-box.service")
	oldUnit, _ := os.ReadFile(unitPath)
	checked := false
	m.run = func(_ context.Context, path string, args ...string) error {
		if path == systemctl() || len(args) != 3 || args[0] != "check" || args[1] != "-C" {
			t.Fatal(path, args)
		}
		entries, err := os.ReadDir(args[2])
		if err != nil || len(entries) != 3 {
			t.Fatalf("stage %v %v", entries, err)
		}
		checked = true
		return nil
	}
	rollback, cleanup, code := m.prepareConfig(context.Background(), dir, c)
	if code != "" {
		t.Fatal(code)
	}
	if !checked {
		t.Fatal("not validated")
	}
	if err := inspectSingbox(dir, c); err != nil {
		t.Fatal(err)
	}
	unit, _ := os.ReadFile(unitPath)
	if !strings.Contains(string(unit), "run -C "+filepath.Join(dir, "conf.d")) {
		t.Fatal(string(unit))
	}
	if err := rollback(context.Background()); err != nil {
		t.Fatal(err)
	}
	cleanup()
	unit, _ = os.ReadFile(unitPath)
	if string(unit) != string(oldUnit) {
		t.Fatal("unit not restored")
	}
	if _, err := os.Lstat(activeConfig(dir, c.Name)); !os.IsNotExist(err) {
		t.Fatal("initial selection was not rolled back", err)
	}
	entries, _ := filepath.Glob(filepath.Join(dir, ".conf-*"))
	if len(entries) != 0 {
		t.Fatal(entries)
	}
}

func TestSingboxLegacySingleFileUnitIsRejected(t *testing.T) {
	m, dir, c := singboxFixture(t)
	path := m.unitPath(c.Name)
	old := strings.Replace(string(m.unit(c.Name, dir)), "run -C "+filepath.Join(dir, "conf.d"), "run -c "+filepath.Join(dir, "config.json"), 1)
	if err := os.WriteFile(path, []byte(old), 0644); err != nil {
		t.Fatal(err)
	}
	if _, _, code := m.prepareConfig(t.Context(), dir, c); code != "engine_external" {
		t.Fatal(code)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != old {
		t.Fatal("legacy unit changed", err)
	}
}

func TestSingboxReplacementValidationAndInspection(t *testing.T) {
	m, dir, c := singboxFixture(t)
	_, cleanup, code := m.prepareConfig(context.Background(), dir, c)
	if code != "" {
		t.Fatal(code)
	}
	cleanup()
	original, _ := singboxGeneration(dir)
	originalCommand := c
	c.Services = nil
	m.run = func(_ context.Context, path string, _ ...string) error {
		if path != systemctl() {
			return errors.New("invalid config")
		}
		return nil
	}
	_, cleanup, code = m.prepareConfig(context.Background(), dir, c)
	if code != "engine_invalid_config" {
		t.Fatal(code)
	}
	cleanup()
	active, _ := singboxGeneration(dir)
	if active != original {
		t.Fatal("validation switched configuration")
	}
	m.run = func(context.Context, string, ...string) error { return nil }
	rollback, cleanup, code := m.prepareConfig(context.Background(), dir, c)
	if code != "" {
		t.Fatal(code)
	}
	if err := inspectSingbox(dir, c); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "conf.d", "01-service.json")); !os.IsNotExist(err) {
		t.Fatal("deleted service retained")
	}
	if err := rollback(context.Background()); err != nil {
		t.Fatal(err)
	}
	cleanup()
	if err := inspectSingbox(dir, originalCommand); err != nil {
		t.Fatal("original configuration not restored", err)
	}
	// Unexpected files and links must not be silently accepted by inspection.
	if err := os.Symlink(filepath.Join(dir, "config.json"), filepath.Join(dir, "conf.d", "injected.json")); err != nil {
		t.Fatal(err)
	}
	if err := inspectSingbox(dir, c); err == nil {
		t.Fatal("extra file accepted")
	}
}

func TestStoppedSingboxInspectReportsConfigurationMismatch(t *testing.T) {
	m, dir, applied := singboxFixture(t)
	ctx := context.Background()
	m.supported = func() bool { return true }
	if err := os.Chmod(m.root, 0700); err != nil {
		t.Fatal(err)
	}
	applied.RunIntent = "stopped"
	_, cleanup, code := m.prepareConfig(ctx, dir, applied)
	if code != "" {
		t.Fatal(code)
	}
	cleanup()
	if err := m.save(ctx, applied.Name, managedState{EngineID: "engine", Command: applied, Installed: true}); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(dir, "sing-box")
	m.run = func(_ context.Context, path string, args ...string) error {
		switch {
		case path == systemctl() && len(args) == 2 && args[0] == "is-active":
			return errors.New("inactive")
		case path == binary && len(args) == 1 && args[0] == "version":
			return nil
		default:
			t.Fatalf("unexpected command during inspection: %s %v", path, args)
			return nil
		}
	}
	check := v1.EngineCommand{Name: applied.Name, Version: applied.Version, Revision: applied.Revision + 1, RunIntent: "stopped"}
	result, err := m.Execute(ctx, "engine", "engine.inspect", check)
	if err != nil || result.Status != "stopped" || result.ErrorCode != "" {
		t.Fatalf("valid stopped engine: %+v, %v", result, err)
	}

	config := filepath.Join(dir, "conf.d", "00-base.json")
	if err := os.WriteFile(config, []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	tracked, diagnostics := TrackDiagnostics(ctx, nil)
	result, err = m.Execute(tracked, "engine", "engine.inspect", check)
	if err != nil || result.Status != "stopped" || result.ErrorCode != "engine_config_unavailable" {
		t.Fatalf("changed stopped engine: %+v, %v", result, err)
	}
	d := diagnostics.Result(result.ErrorCode)
	if !v1.ValidEngineDiagnostic(d) || d.Stage != "inspect" || d.Message != "sing-box 配置文件与最后应用的配置不一致" || d.Interrupted {
		t.Fatalf("unexpected inspection diagnostic: %+v", d)
	}
}

func TestSingboxStartReportsFailureBeforeRollback(t *testing.T) {
	for _, tc := range []struct{ stage, message, operations string }{
		{"enable", "权限不足，无法完成操作", "enable,disable,stop"},
		{"start", "权限不足，无法完成操作", "enable,start,disable,stop"},
		{"health", "权限不足，无法完成操作", "enable,start,disable,stop"},
	} {
		t.Run(tc.stage, func(t *testing.T) {
			m, dir, applied := singboxFixture(t)
			m.openrc, m.supported = false, func() bool { return true }
			if err := os.Chmod(m.root, 0700); err != nil {
				t.Fatal(err)
			}
			applied.RunIntent = "stopped"
			applied.SingboxMetering = true
			generation, err := m.stageSingboxUsers(t.Context(), dir, applied, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := selectSingboxLink(dir, generation); err != nil {
				t.Fatal(err)
			}
			journal := singboxUserJournal{EngineID: "engine", Current: singboxUserConfig{Generation: generation, Command: applied}}
			if err := journal.save(t.Context(), dir); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(m.unitPath(applied.Name), m.managedUnit(applied.Name, dir, true), 0644); err != nil {
				t.Fatal(err)
			}
			if err := m.save(t.Context(), applied.Name, managedState{EngineID: "engine", Command: applied, Installed: true}); err != nil {
				t.Fatal(err)
			}
			binary := filepath.Join(dir, applied.Name)
			var operations []string
			m.run = func(_ context.Context, path string, args ...string) error {
				if path == binary && len(args) == 1 && args[0] == "version" {
					return nil
				}
				if path != systemctl() || len(args) != 2 {
					t.Fatalf("unexpected command during start: %s %v", path, args)
				}
				if args[0] == "is-active" {
					return errors.New("inactive")
				}
				operations = append(operations, args[0])
				if args[0] == tc.stage {
					return os.ErrPermission
				}
				return nil
			}
			initial := m.readSupervisor
			m.readSupervisor = func(ctx context.Context, out io.Writer, path string, args ...string) error {
				if len(operations) != 0 {
					return os.ErrPermission
				}
				return initial(ctx, out, path, args...)
			}
			ctx, diagnostics := TrackDiagnostics(t.Context(), nil)
			start := v1.EngineCommand{Name: applied.Name, Version: applied.Version, Revision: applied.Revision + 1, RunIntent: "running"}
			result, err := m.Execute(ctx, "engine", "engine.start", start)
			if err != nil || result.Status != "stopped" || result.ErrorCode != "engine_start_failed" {
				t.Fatalf("failed start: %+v, %v", result, err)
			}
			diagnostic := diagnostics.Result(result.ErrorCode)
			if diagnostic == nil || !v1.ValidEngineDiagnostic(diagnostic) || diagnostic.Stage != tc.stage || diagnostic.Message != tc.message {
				t.Fatalf("lost supervisor failure: %+v", diagnostic)
			}
			if got := strings.Join(operations, ","); got != tc.operations {
				t.Fatalf("expected rollback after supervisor failure, got %s", got)
			}
			state, err := m.state(applied.Name)
			if err != nil || state.Command.Revision != applied.Revision || state.Command.RunIntent != "stopped" {
				t.Fatalf("failed start changed the applied state: %+v, %v", state, err)
			}
		})
	}
}

func TestSingboxRejectsUnmanagedDirectoryAndEscapingLink(t *testing.T) {
	for _, kind := range []string{"directory", "link", "dangling"} {
		t.Run(kind, func(t *testing.T) {
			m, dir, c := singboxFixture(t)
			path := filepath.Join(dir, "conf.d")
			var err error
			switch kind {
			case "directory":
				err = os.Mkdir(path, 0700)
			case "link":
				err = os.Symlink("../outside", path)
			case "dangling":
				err = os.Symlink(".conf-missing", path)
			}
			if err != nil {
				t.Fatal(err)
			}
			_, _, code := m.prepareConfig(context.Background(), dir, c)
			if code != "engine_io_failed" {
				t.Fatal(code)
			}
			if _, err := os.Lstat(filepath.Join(dir, ".conf-missing")); !os.IsNotExist(err) {
				t.Fatal("inspection created directory")
			}
		})
	}
}

func TestSingboxFailedApplyRestoresPriorGeneration(t *testing.T) {
	m, dir, c := singboxFixture(t)
	c.Services = nil
	c.RunIntent = "stopped"
	_, cleanup, code := m.prepareConfig(t.Context(), dir, c)
	if code != "" {
		t.Fatal(code)
	}
	cleanup()
	previous, err := singboxGeneration(dir)
	if err != nil || previous == "" {
		t.Fatal(previous, err)
	}
	old := managedState{EngineID: "engine", Command: c, Installed: true}
	if err := m.save(context.Background(), c.Name, old); err != nil {
		t.Fatal(err)
	}
	c.Revision++
	stops := 0
	m.run = func(_ context.Context, path string, args ...string) error {
		if path == systemctl() && args[0] == "stop" {
			stops++
			if stops == 1 {
				return errors.New("stop failure")
			}
		}
		return nil
	}
	ctx, diagnostics := TrackDiagnostics(t.Context(), nil)
	r, err := m.apply(ctx, "engine", c, old, v1.EngineResult{Status: "stopped"})
	if err != nil || r.ErrorCode != "engine_start_failed" {
		t.Fatalf("%+v %v", r, err)
	}
	if diagnostic := diagnostics.Result(r.ErrorCode); diagnostic == nil || !v1.ValidEngineDiagnostic(diagnostic) || diagnostic.Stage != "stop" {
		t.Fatalf("lost supervisor failure: %+v", diagnostic)
	}
	if current, err := singboxGeneration(dir); err != nil || current != previous {
		t.Fatal("prior configuration not restored", current, err)
	}
	state, err := m.state(c.Name)
	if err != nil || state.Command.Revision != old.Command.Revision {
		t.Fatal("revision advanced on failure")
	}
}

func TestSingboxSuccessfulReplacementCleansOldGeneration(t *testing.T) {
	m, dir, c := singboxFixture(t)
	_, cleanup, code := m.prepareConfig(context.Background(), dir, c)
	if code != "" {
		t.Fatal(code)
	}
	cleanup()
	previous, _ := singboxGeneration(dir)
	c.Services = nil
	_, cleanup, code = m.prepareConfig(context.Background(), dir, c)
	if code != "" {
		t.Fatal(code)
	}
	cleanup()
	if _, err := os.Lstat(filepath.Join(dir, previous)); !os.IsNotExist(err) {
		t.Fatal("old generation retained")
	}
	if err := inspectSingbox(dir, c); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "conf.d", "00-base.json")
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if err := inspectSingbox(dir, c); err == nil {
		t.Fatal("public config accepted")
	}
}

func TestSingboxUnsafeRollbackSelectionReported(t *testing.T) {
	m, dir, c := singboxFixture(t)
	c.Services = nil
	c.RunIntent = "stopped"
	old := managedState{EngineID: "engine", Command: c, Installed: true}
	m.run = func(_ context.Context, path string, args ...string) error {
		if path == systemctl() && args[0] == "stop" {
			config := activeConfig(dir, c.Name)
			if err := os.Remove(config); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(config, 0700); err != nil {
				t.Fatal(err)
			}
			return errors.New("stop failed")
		}
		return nil
	}
	result, err := m.apply(context.Background(), "engine", c, old, v1.EngineResult{Status: "stopped"})
	if err != nil || result.ErrorCode != "engine_rollback_failed" || result.Status != "degraded" {
		t.Fatalf("%+v %v", result, err)
	}
	if info, err := os.Lstat(activeConfig(dir, c.Name)); err != nil || !info.IsDir() {
		t.Fatal("foreign configuration path changed", err)
	}
}

func TestSingboxStateWriteFailureRetainsPreviousGeneration(t *testing.T) {
	m, dir, c := singboxFixture(t)
	c.Services = nil
	c.RunIntent = "stopped"
	_, cleanup, code := m.prepareConfig(context.Background(), dir, c)
	if code != "" {
		t.Fatal(code)
	}
	cleanup()
	previous, _ := singboxGeneration(dir)
	old := managedState{EngineID: "engine", Command: c, Installed: true}
	// A non-regular state destination must reject persistence after deployment.
	if err := os.Mkdir(filepath.Join(dir, "state.json"), 0700); err != nil {
		t.Fatal(err)
	}
	c.Revision++
	result, err := m.apply(context.Background(), "engine", c, old, v1.EngineResult{Status: "stopped"})
	if err != nil || result.ErrorCode != "engine_rollback_failed" || result.Status != "degraded" {
		t.Fatalf("%+v %v", result, err)
	}
	if active, err := singboxGeneration(dir); err != nil || active != previous {
		t.Fatal("prior configuration not selected", err)
	}
	if matches, err := filepath.Glob(filepath.Join(dir, ".conf-*")); err != nil || len(matches) != 2 {
		t.Fatal("lost rollback evidence", matches, err)
	}
}

func TestSingboxSharedOutboundsAndOrderedRules(t *testing.T) {
	c := renderCommand(t, "sing-box")
	c.Outbounds = []*v1.EngineOutbound{{ID: "proxy", Name: "Proxy", Type: "socks", Server: "127.0.0.1", ServerPort: 1080, Username: "user", Password: "secret"}}
	c.Routing = &v1.EngineRouting{OutboundIds: []string{"proxy"}, Final: "reject", Sniff: true, Rules: []*v1.EngineRouteRule{
		{ID: "one", Name: "Domain and network", Enabled: true, DomainSuffix: []string{"example.com"}, Network: []string{"tcp"}, Outbound: "proxy"},
		{ID: "disabled", Name: "Disabled", Enabled: false, MatchAll: true, Outbound: "direct"},
		{ID: "two", Name: "Direct", Enabled: true, Port: []uint64{443}, Outbound: "direct"},
	}}
	files, err := renderSingboxFiles(c)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Outbounds []struct{ Tag, Type, Password string }
		Route     struct {
			Final string
			Rules []struct {
				Type, Mode, Action, Outbound string
				Rules                        []json.RawMessage
			}
		}
	}
	if err = json.Unmarshal(files["00-egress.json"], &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Outbounds) != 2 || doc.Outbounds[1].Tag != "egress-proxy" || doc.Outbounds[1].Password != "secret" {
		t.Fatal("outbound rendering failed")
	}
	if len(doc.Route.Rules) != 4 || doc.Route.Rules[0].Action != "sniff" || doc.Route.Rules[1].Type != "logical" || doc.Route.Rules[1].Mode != "and" || len(doc.Route.Rules[1].Rules) != 2 || doc.Route.Rules[1].Outbound != "egress-proxy" || doc.Route.Rules[2].Outbound != "sb-egress-direct" || doc.Route.Rules[3].Action != "reject" {
		t.Fatal("ordered routing semantics failed")
	}
}

func TestSingboxGeoRoutingRender(t *testing.T) {
	c := renderCommand(t, "sing-box")
	c.Services = append(c.Services, &v1.EngineService{ID: "disabled", Enabled: false})
	c.Routing = &v1.EngineRouting{Final: "direct", Rules: []*v1.EngineRouteRule{
		{ID: "combined", Enabled: true, Geoip: []string{"cn", "private", "cn"}, Geosite: []string{"cn", "apple@cn"}, Network: []string{"tcp"}, Outbound: "direct"},
		{ID: "private", Enabled: true, Geoip: []string{"private"}, Outbound: "reject"},
		{ID: "disabled", Geosite: []string{"google"}, Outbound: "reject"},
		{ID: "inactive", Enabled: true, Inbound: []string{"disabled"}, Geosite: []string{"openai"}, Outbound: "reject"},
		{ID: "repeat", Enabled: true, Geosite: []string{"cn"}, Outbound: "reject"},
	}}
	route := singboxEgress(c)["route"].(map[string]any)
	actual, err := json.Marshal(route["rules"])
	if err != nil {
		t.Fatal(err)
	}
	want := `[{"action":"resolve","server":"sb-egress-dns"},{"action":"route","mode":"and","outbound":"sb-egress-direct","rules":[{"network":["tcp"]},{"mode":"or","rules":[{"ip_is_private":true},{"rule_set":["geoip-cn"]}],"type":"logical"},{"rule_set":["geosite-cn","geosite-apple@cn"]}],"type":"logical"},{"action":"reject","ip_is_private":true},{"action":"reject","rule_set":["geosite-cn"]}]`
	if string(actual) != want {
		t.Fatalf("unexpected native routing: %s", actual)
	}
	sets := route["rule_set"].([]any)
	if len(sets) != 3 {
		t.Fatalf("want deduplicated, enabled rule sets: %+v", sets)
	}
	site := sets[2].(map[string]any)
	if site["url"] != "https://raw.githubusercontent.com/SagerNet/sing-geosite/"+singboxGeoSiteRevision+"/geosite-apple@cn.srs" {
		t.Fatalf("unexpected rule-set source: %+v", site)
	}
}

func TestInspectLeavesPendingSingboxBaseUntouched(t *testing.T) {
	m, dir, c := stoppedSingboxFixture(t)
	m.supported = func() bool { return true }
	if err := os.Chmod(m.root, 0700); err != nil {
		t.Fatal(err)
	}
	c.Services, c.RunIntent, c.SingboxMetering = nil, "stopped", true
	if err := m.save(t.Context(), c.Name, managedState{EngineID: "engine", Command: c, Installed: true}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.unitPath(c.Name), m.managedUnit(c.Name, dir, true), 0644); err != nil {
		t.Fatal(err)
	}
	c.Revision++
	gen, err := m.stageSingboxUsers(t.Context(), dir, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	pending := &singboxUserSwitch{Candidate: singboxUserConfig{Generation: gen, Command: c}}
	journal := singboxUserJournal{EngineID: "engine", Pending: pending}
	m.run = func(_ context.Context, path string, args ...string) error {
		t.Fatalf("unexpected command during pending inspection: %s %v", path, args)
		return nil
	}
	read := func(name string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	state := read("state.json")
	for _, selected := range []string{"", gen} {
		pending.Launching = selected != ""
		if err := selectSingboxLink(dir, selected); err != nil {
			t.Fatal(err)
		}
		if err := journal.save(t.Context(), dir); err != nil {
			t.Fatal(err)
		}
		before := read(singboxUserFile)
		check := c
		check.SingboxMetering = false
		for _, recovery := range []bool{false, true} {
			check.RecoveryCheck = recovery
			r, err := m.Execute(t.Context(), "engine", "engine.inspect", check)
			if err != nil || r.ErrorCode != "engine_result_unknown" || r.Recovery != nil || r.RecoveryRevision != nil || r.InstalledRevision != nil {
				t.Fatalf("unconfirmed switch returned a result: %+v %v", r, err)
			}
			if active, err := singboxGeneration(dir); err != nil || active != selected || read(singboxUserFile) != before || read("state.json") != state {
				t.Fatalf("inspection mutated pending state: active=%q err=%v", active, err)
			}
		}
	}
}
