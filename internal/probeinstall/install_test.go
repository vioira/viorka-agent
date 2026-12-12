package probeinstall

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/vioira/viorka-agent/internal/state"
)

type testService struct{ installed, running, failStart, failStop bool }

func (m *testService) inspect(context.Context) (bool, bool, error) {
	return m.installed, m.running, nil
}

func (m *testService) create(context.Context) error {
	if m.installed {
		return errors.New("already installed")
	}
	m.installed = true
	return nil
}

func (m *testService) start(context.Context) error {
	if !m.installed || m.failStart {
		m.failStart = false
		return errors.New("failed to start")
	}
	m.running = true
	return nil
}

func (m *testService) stop(context.Context) error {
	if m.failStop {
		return errors.New("failed to stop")
	}
	m.running = false
	return nil
}

func (m *testService) remove(context.Context) error {
	if m.running {
		return errors.New("still running")
	}
	m.installed = false
	return nil
}

func TestProbeInstallTransaction(t *testing.T) {
	var calls atomic.Int32
	token := strings.Repeat("a", 64)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req["token"] != token || req["engines"] != nil || r.URL.Path != "/api/v1/agents/register" {
			t.Error("invalid probe registration")
		}
		calls.Add(1)
		w.Write([]byte(`{"node_id":"node-1","protocol_version":"1.0"}`))
	}))
	defer server.Close()
	root := t.TempDir()
	m := new(testService)
	i := installation{filepath.Join(root, "install"), "agent", m}
	write := func(path string, data []byte) {
		t.Helper()
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	read := func(name string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(i.dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	ca := filepath.Join(root, "ca.pem")
	write(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}))
	source := filepath.Join(root, "source")
	write(source, []byte("first"))
	apply := func(opt options, wantErr bool) {
		t.Helper()
		err := i.apply(t.Context(), source, opt)
		if (err != nil) != wantErr {
			t.Fatalf("want error=%t, got %v", wantErr, err)
		}
	}
	m.failStart = true
	apply(options{origin: server.URL, ca: ca, token: token}, true)
	if m.installed || m.running {
		t.Fatal("failed first activation left service")
	}
	identity, cfg := read("state/identity.json"), read(configName)
	if !strings.Contains(identity, "node-1") || strings.Contains(identity+cfg, token) {
		t.Fatal("invalid persisted credentials")
	}
	apply(options{}, false)
	apply(options{}, false)
	apply(options{origin: server.URL, token: token}, true)
	write(source, []byte("second"))
	m.failStart = true
	apply(options{}, true)
	if !m.running || read("agent") != "first" {
		t.Fatal("old service not restored")
	}
	m.failStop = true
	apply(options{uninstall: true}, true)
	m.failStop = false
	if !m.running || read("agent") != "first" {
		t.Fatal("unsafe stop recovery")
	}
	apply(options{}, false)
	if !m.running || read("agent") != "second" {
		t.Fatal("upgrade not activated")
	}
	store, err := state.Open(filepath.Join(i.dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	apply(options{uninstall: true}, true)
	store.Close()
	write(filepath.Join(i.dir, "state", "traffic.dat"), []byte("retained"))
	apply(options{uninstall: true}, false)
	if m.running || m.installed || read("state/identity.json") != identity || read("agent.json") != cfg || read("state/traffic.dat") != "retained" {
		t.Fatal("uninstall damaged state")
	}
	apply(options{}, false)
	if calls.Load() != 1 || !m.running {
		t.Fatal("reinstallation repeated enrollment")
	}
	write(filepath.Join(i.dir, "agent"), []byte("foreign"))
	apply(options{uninstall: true}, true)
	if !m.running || read("agent") != "foreign" {
		t.Fatal("foreign binary changed")
	}
}

func TestInstallerOnlyReadsTokenFromStdin(t *testing.T) {
	token := strings.Repeat("b", 64)
	for _, args := range [][]string{{"--token=" + token}, {"--engine=realm"}, {"--uninstall", "--url=x"}, {"--registration"}, {"--token-stdin", "--url=https://test", "--reenroll-node=../invalid"}} {
		if _, err := parse(args, strings.NewReader(token)); err == nil || strings.Contains(err.Error(), token) {
			t.Fatal("invalid options accepted or leaked")
		}
	}
	opt, err := parse([]string{"--url=https://test", "--token-stdin", "--registration"}, strings.NewReader(token+"\r\n"))
	if err != nil || opt.token != token || !opt.batch {
		t.Fatal(err)
	}
}

func TestProbeInstallInterruptedUpgrade(t *testing.T) {
	for _, crashAfterSwap := range []bool{false, true} {
		root := t.TempDir()
		dir := filepath.Join(root, "install")
		m := &testService{installed: true}
		i := installation{dir, "agent", m}
		store, err := state.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(dir, "agent")
		if err := os.WriteFile(target, []byte("last committed"), 0700); err != nil {
			t.Fatal(err)
		}
		backup, prev, err := i.stage(target)
		if err != nil {
			t.Fatal(err)
		}
		stage := filepath.Join(root, "test")
		if err := os.WriteFile(stage, []byte("candidate"), 0700); err != nil {
			t.Fatal(err)
		}
		digest, err := digestFile(stage, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		journal := record{Digest: prev, Trial: &trial{Candidate: digest, Backup: filepath.Base(backup), Installed: true, Running: true}}
		if err := store.Write(ownership, journal); err != nil {
			t.Fatal(err)
		}
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
		if crashAfterSwap {
			if err := os.Rename(stage, target); err != nil {
				t.Fatal(err)
			}
			m.running = true
		}
		// The next installer invocation must restore the service even when
		// staging a new candidate subsequently fails.
		err = i.apply(t.Context(), filepath.Join(root, "missing"), options{})
		if !errors.Is(err, os.ErrNotExist) || !m.running {
			t.Fatal("previous service not restored", err)
		}
		if got, err := digestFile(target, io.Discard); err != nil || got != prev {
			t.Fatal("wrong recovered image", err)
		}
		if _, err := os.Lstat(backup); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("stale backup", err)
		}
		store, err = state.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		var saved record
		if err := store.Read(ownership, &saved); err != nil || saved.Trial != nil || saved.Digest != prev {
			t.Fatal("pending journal not resolved", err)
		}
		journal.Trial.Backup = "../test"
		if err := i.rollback(t.Context(), store, journal); err == nil {
			t.Fatal("unsafe backup accepted")
		}
		store.Close()
	}
}
