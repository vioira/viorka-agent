package runtime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

func TestReadNativeConfigurationFiles(t *testing.T) {
	for _, name := range []string{"sing-box", "xray", "realm"} {
		t.Run(name, func(t *testing.T) {
			dir, pathErr := filepath.EvalSymlinks(t.TempDir())
			if pathErr != nil {
				t.Fatal(pathErr)
			}
			c := renderCommand(t, name)
			m := NewManaged()
			base := dir
			content, err := Render(c)
			if err != nil {
				t.Fatal(err)
			}
			files := map[string][]byte{configName(name): content}
			if name == "sing-box" {
				base = filepath.Join(dir, ".conf-test")
				if err = os.Mkdir(base, 0700); err != nil {
					t.Fatal(err)
				}
				if err = os.Symlink(".conf-test", filepath.Join(dir, "conf.d")); err != nil {
					t.Fatal(err)
				}
				files, err = renderSingboxFiles(c)
				if err != nil {
					t.Fatal(err)
				}
			}
			for filename, data := range files {
				if err = os.WriteFile(filepath.Join(base, filename), data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			result, err := m.readEngineConfiguration(dir, c, nil)
			if err != nil || result == nil || len(result.Files) != len(files) {
				t.Fatalf("read: %+v %v", result, err)
			}
			for _, file := range result.Files {
				if file.Content != string(files[file.Name]) {
					t.Fatal("native configuration changed")
				}
			}
			for filename := range files {
				if err = os.WriteFile(filepath.Join(base, filename), []byte("changed"), 0600); err != nil {
					t.Fatal(err)
				}
				break
			}
			if _, err = m.readEngineConfiguration(dir, c, nil); err == nil {
				t.Fatal("changed active file accepted")
			}
		})
	}
}

func TestSharedSingboxInspectionRejectsNativeExport(t *testing.T) {
	m, dir, _ := singboxFixture(t)
	m.supported = func() bool { return true }
	if err := os.Chmod(m.root, 0700); err != nil {
		t.Fatal(err)
	}
	applied, _ := sharedSingboxFixture(t, "", "")
	applied.RunIntent = "stopped"
	_, cleanup, code := m.prepareConfig(t.Context(), dir, applied)
	if code != "" {
		t.Fatal(code)
	}
	cleanup()
	if err := m.save(t.Context(), applied.Name, managedState{EngineID: "engine", Command: applied, Installed: true}); err != nil {
		t.Fatal(err)
	}
	versionChecks := 0
	m.run = func(_ context.Context, path string, args ...string) error {
		switch {
		case path == systemctl() && len(args) == 2 && args[0] == "is-active":
			return errors.New("inactive")
		case path == filepath.Join(dir, applied.Name) && len(args) == 1 && args[0] == "version":
			versionChecks++
			return nil
		default:
			t.Fatalf("unexpected command during inspection: %s %v", path, args)
			return nil
		}
	}
	check := v1.EngineCommand{Name: applied.Name, Version: applied.Version, Revision: applied.Revision + 1, RunIntent: "stopped"}
	result, err := m.Execute(t.Context(), "engine", "engine.inspect", check)
	if err != nil || result.Status != "stopped" || result.ErrorCode != "" || versionChecks != 1 {
		t.Fatalf("status inspection failed: %+v, %v", result, err)
	}
	check.IncludeConfig = true
	ctx, diagnostics := TrackDiagnostics(t.Context(), nil)
	result, err = m.Execute(ctx, "engine", "engine.inspect", check)
	if err != nil || result.ErrorCode != "engine_config_unavailable" || result.Configuration != nil || versionChecks != 1 {
		t.Fatalf("native export was not rejected before verification: code=%q, %v", result.ErrorCode, err)
	}
	diagnostic := diagnostics.Result(result.ErrorCode)
	if !v1.ValidEngineDiagnostic(diagnostic) || diagnostic.Stage != "inspect" || diagnostic.Message != "运行配置包含个人凭据，无法导出。可核对引擎状态。" {
		t.Fatalf("unexpected export diagnostic: %+v", diagnostic)
	}
}
