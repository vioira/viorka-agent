package runtime

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/nftables"
	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

func TestHoppingRuleOwnership(t *testing.T) {
	l := hopListener{Target: netip.MustParseAddrPort("[::]:443"), Ports: v1.PortRange{Start: 20000, End: 30000}}
	rule := &nftables.Rule{UserData: hoppingTag(l), Exprs: hoppingExpressions(l)}
	if !ownedHoppingRule(rule) {
		t.Fatal("owned rule rejected")
	}
	rule.Exprs = rule.Exprs[:len(rule.Exprs)-1]
	if ownedHoppingRule(rule) {
		t.Fatal("altered rule accepted")
	}
	rule.UserData = []byte("foreign")
	if ownedHoppingRule(rule) {
		t.Fatal("foreign rule accepted")
	}
}

// Only opt in inside a disposable network namespace with NET_ADMIN.
func TestHoppingIsolatedNamespace(t *testing.T) {
	if os.Getenv("VIORKA_TEST_HOPPING") != "1" {
		t.Skip("requires disposable Linux netns")
	}
	if !SupportsHopping() {
		t.Fatal("nftables or conntrack unavailable")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	listener, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	port := listener.LocalAddr().(*net.UDPAddr).Port
	c := v1.EngineCommand{Name: "sing-box", RunIntent: "running", Services: []*v1.EngineService{{Protocol: "hysteria2", Enabled: true, ListenHost: "0.0.0.0", ListenPort: uint64(port), HoppingPorts: "24100-24102,24110"}}}
	m := NewManaged()
	m.root = t.TempDir()
	m.container = true
	dir := filepath.Join(m.root, c.Name)
	if err = os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	state := managedState{EngineID: "fixture", Command: c, Installed: true}
	if err = m.save(ctx, c.Name, state); err != nil {
		t.Fatal(err)
	}
	conflict, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: 24100})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = m.stageHopping(ctx, dir, "fixture", c, v1.EngineCommand{}); !errors.Is(err, errHoppingOccupied) {
		t.Fatalf("occupied UDP port: %v", err)
	}
	conflict.Close()
	undo, err := m.stageHopping(ctx, dir, "fixture", c, v1.EngineCommand{})
	if err != nil {
		t.Fatalf("stage: %v", err)
	}
	defer func() {
		if err := undo(ctx); err != nil {
			t.Error(err)
		}
	}()
	if err = m.verifyHopping(ctx, dir, state); err != nil {
		t.Fatal(err)
	}
	if err = syncHopping(ctx, c.Name, nil, false); err != nil {
		t.Fatal(err)
	}
	if m.verifyHopping(ctx, dir, state) == nil {
		t.Fatal("missing rules accepted")
	}
	if err = m.restoreHopping(ctx, c.Name); err != nil {
		t.Fatal(err)
	}
	if err = m.verifyHopping(ctx, dir, state); err != nil {
		t.Fatal(err)
	}
	if err = undo(ctx); err != nil {
		t.Fatal(err)
	}
	if err = syncHopping(ctx, c.Name, nil, true); err != nil {
		t.Fatal(err)
	}
}

// PREROUTING must see traffic from a second network namespace. These two
// opt-in tests run in separate containers on the same disposable internal
// network. Only the server needs NET_ADMIN. No host ports are published.
func runHopEngine(t *testing.T, ctx context.Context, binary string, cfg any) {
	t.Helper()
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "hy2.json")
	if err = os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, binary, "run", "-c", path)
	cmd.Stderr = os.Stderr
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
}

func TestNativeHoppingServer(t *testing.T) {
	name := os.Getenv("VIORKA_TEST_HOPPING_SERVER")
	if name == "" {
		t.Skip("requires paired disposable test containers")
	}
	binary := map[string]string{"sing-box": os.Getenv("VIORKA_TEST_SINGBOX"), "xray": os.Getenv("VIORKA_TEST_XRAY")}[name]
	if binary == "" || !SupportsHopping() {
		t.Fatal("missing native engine or nftables")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 65*time.Second)
	defer cancel()
	_, sni, digest := provisionTestCertificate(t)
	c := renderCommand(t, name)
	version := uint64(1)
	svc := &v1.EngineService{ID: "edge", Name: "edge", ListenHost: "0.0.0.0", ListenPort: 24443, Protocol: "hysteria2", Enabled: true, HoppingPorts: "24100-24110,24120", Password: "hy2-test-only", CertificateID: "cert_edge", CertificateSource: "panel", CertificateVersion: &version, CertificateSHA256: digest, ServerName: sni, ShortIds: []string{}}
	c.Services = []*v1.EngineService{svc}
	c.RunIntent = "running"
	if err := c.Validate("engine.apply"); err != nil {
		t.Fatal(err)
	}
	raw, err := Render(c)
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	if err = json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	if name == "xray" {
		cfg["outbounds"].([]any)[0].(map[string]any)["settings"] = map[string]any{"finalRules": []any{map[string]any{"action": "allow", "network": "tcp", "ip": []string{"127.0.0.1"}, "port": 24680}}}
	}
	done := make(chan struct{}, 1)
	echo, err := net.Listen("tcp4", "127.0.0.1:24680")
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{ReadHeaderTimeout: time.Second, WriteTimeout: 20 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/done" {
			fmt.Fprintln(w, "ok")
			select {
			case done <- struct{}{}:
			default:
			}
			return
		}
		for i := 0; i < 13; i++ {
			if _, err := fmt.Fprintln(w, i); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(time.Second):
			}
		}
	})}
	go server.Serve(echo)
	defer server.Close()
	listeners, err := hoppingListeners(c)
	if err != nil {
		t.Fatal(err)
	}
	if err = syncHopping(ctx, name, listeners, false); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := syncHopping(ctx, name, nil, false); err != nil {
			t.Error(err)
		}
	}()
	sample := &v1.TelemetryEngineServiceActivity{EngineID: name, ServiceID: svc.ID}
	counters := []serviceListener{{name: name, network: "udp", addr: listeners[0].Target, enabled: true, sample: sample}}
	if err = updateServiceCounters(ctx, counters); err != nil {
		t.Fatal(err)
	}
	epoch := sample.CounterEpoch
	runHopEngine(t, ctx, binary, cfg)
	select {
	case <-done:
		time.Sleep(time.Second)
		if err = readServiceCounters(ctx, counters); err != nil || sample.Bytes == nil || *sample.Bytes == 0 || epoch == "" || sample.CounterEpoch != epoch {
			t.Fatal("hopped traffic not attributed to the main listener", err)
		}
		t.Logf("accounted %d bytes in one main-port counter epoch", *sample.Bytes)
	case <-ctx.Done():
		t.Fatal("no completed client stream")
	}
}

func TestNativeHoppingClient(t *testing.T) {
	peer := os.Getenv("VIORKA_TEST_HOPPING_PEER")
	if peer == "" {
		t.Skip("requires a paired test server")
	}
	ip, err := netip.ParseAddr(peer)
	if err != nil || !ip.Is4() || !ip.IsPrivate() {
		t.Fatal("expected isolated server IPv4")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 42*time.Second)
	defer cancel()
	roots, sni, _ := provisionTestCertificate(t)
	cert, _ := serviceCertificatePaths(&v1.EngineService{CertificateID: "cert_edge", CertificateVersion: new(uint64(1))})
	for _, p := range []uint64{24443, 24100, 24110, 24120} {
		conf := &tls.Config{MinVersion: tls.VersionTLS13, ServerName: sni, NextProtos: []string{"h3"}, RootCAs: roots}
		if err = dialQUIC(ctx, peer, p, conf, ""); err != nil {
			t.Fatalf("QUIC on UDP %d: %v", p, err)
		}
		t.Logf("verified UDP %d", p)
	}
	out := map[string]any{"type": "hysteria2", "server": peer, "server_ports": []string{"24100:24110", "24120:24120"}, "hop_interval": "5s", "password": "hy2-test-only", "tls": map[string]any{"enabled": true, "server_name": sni, "certificate_path": cert}}
	runHopEngine(t, ctx, os.Getenv("VIORKA_TEST_SINGBOX"), map[string]any{"inbounds": []any{map[string]any{"type": "direct", "listen": "127.0.0.1", "listen_port": 24780, "network": "tcp", "override_address": "127.0.0.1", "override_port": 24680}}, "outbounds": []any{out}})
	for {
		conn, e := net.DialTimeout("tcp4", "127.0.0.1:24780", time.Second)
		if e == nil {
			conn.Close()
			break
		}
		select {
		case <-time.After(50 * time.Millisecond):
		case <-ctx.Done():
			t.Fatal("client not started")
		}
	}
	client := http.Client{Timeout: 24 * time.Second}
	for _, path := range []string{"/", "/done"} {
		resp, err := client.Get("http://127.0.0.1:24780" + path)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 1024))
		resp.Body.Close()
		want := "ok"
		if path == "/" {
			want = "0\n1\n2\n3\n4\n5\n6\n7\n8\n9\n10\n11\n12"
		}
		if err != nil || strings.TrimSpace(string(body)) != want {
			t.Fatal("stream interrupted", err)
		}
	}
}

func TestHoppingApplyRollback(t *testing.T) {
	if os.Getenv("VIORKA_TEST_HOPPING") != "1" {
		t.Skip("requires disposable Linux netns")
	}
	if os.Getenv("VIORKA_TEST_HOPPING_CHILD") == "" {
		child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestHoppingApplyRollback$", "-test.v")
		child.Env = append(os.Environ(), "VIORKA_TEST_HOPPING_CHILD=1", "GODEBUG=x509usefallbackroots=1")
		if output, err := child.CombinedOutput(); err != nil {
			t.Fatalf("rollback test failed: %v\n%s", err, output)
		}
		return
	}
	const sni = "edge.example"
	material, _ := managedTestIssuer(t)(1, x509.Certificate{DNSNames: []string{sni}})
	t.Setenv("VIORKA_ENGINE_TLS_DIR", filepath.Join(t.TempDir(), "certs"))
	if result := NewManaged().SyncCertificate(t.Context(), material); result.ErrorCode != "" {
		t.Fatal("certificate stage", result.ErrorCode)
	}
	digest := material.LeafSHA256
	for _, name := range []string{"sing-box", "xray"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			m := NewManaged()
			m.openrc, m.container, m.units, m.root = false, false, t.TempDir(), t.TempDir()
			dir := filepath.Join(m.root, name)
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(m.unitPath(name), m.unit(name, dir), m.unitMode()); err != nil {
				t.Fatal(err)
			}
			c := renderCommand(t, name)
			c.RunIntent = "running"
			c.Services = []*v1.EngineService{{ID: "edge", Name: "edge", ListenHost: "0.0.0.0", ListenPort: 24443, Protocol: "hysteria2", Enabled: true, HoppingPorts: "24100-24110,24120", Password: "test-password", CertificateID: "cert_edge", CertificateSource: "panel", CertificateVersion: new(uint64(1)), CertificateSHA256: digest, ServerName: sni, ShortIds: []string{}}}
			old := managedState{EngineID: "fixture", Installed: true, Command: v1.EngineCommand{Name: name, RunIntent: "stopped", Version: c.Version}}
			if err := m.save(ctx, name, old); err != nil {
				t.Fatal(err)
			}
			m.readSupervisor = func(_ context.Context, w io.Writer, _ string, _ ...string) error {
				_, err := fmt.Fprintf(w, "ActiveState=inactive\nFragmentPath=%s\nDropInPaths=\nNeedDaemonReload=no\n", m.unitPath(name))
				return err
			}
			failed := false
			m.run = func(ctx context.Context, bin string, args ...string) error {
				if bin == systemctl() && args[0] == "restart" {
					failed = true
					if err := m.restoreHopping(ctx, name); err != nil {
						t.Fatal(err)
					}
					if err := m.verifyHopping(ctx, dir, managedState{EngineID: "fixture", Command: c}); err != nil {
						t.Fatal(err)
					}
					return errors.New("injected engine start failure")
				}
				return nil
			}
			got, err := m.apply(ctx, "fixture", c, old, v1.EngineResult{Status: "stopped"})
			if err != nil || !failed || got.ErrorCode != "engine_start_failed" || got.Status != "stopped" {
				t.Fatalf("rollback failed: %s %s %v", got.ErrorCode, got.Status, err)
			}
			if err = m.verifyHopping(ctx, dir, old); err != nil {
				t.Fatalf("obsolete forwarding after failed apply: %v", err)
			}
			if err = m.restoreHopping(ctx, name); err != nil {
				t.Fatal(err)
			}
			if err = syncHopping(ctx, name, nil, true); err != nil {
				t.Fatal("restored rejected candidate", err)
			}
			raw, err := os.ReadFile(filepath.Join(dir, hoppingFile))
			if err != nil || strings.Contains(string(raw), c.Services[0].Password) {
				t.Fatal("invalid persisted port policy", err)
			}
		})
	}
}
