package runtime

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

// Use the public test certificate from net/http/httptest and trust it only in
// the disposable client. Production health checks always use system roots.
func provisionTestCertificate(t *testing.T) (*x509.CertPool, string, string) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("VIORKA_ENGINE_TLS_DIR", root)
	dir := versionDirectory("cert_edge", 1)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer server.Close()
	leaf := server.Certificate()
	pair := server.TLS.Certificates[0]
	key, err := x509.MarshalPKCS8PrivateKey(pair.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	certPath, keyPath := filepath.Join(dir, "fullchain.pem"), filepath.Join(dir, "privkey.pem")
	if err = os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leaf.Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}), 0600); err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	return pool, leaf.DNSNames[0], fingerprint(leaf)
}

func TestNativeQUICInbounds(t *testing.T) {
	client := os.Getenv("VIORKA_TEST_SINGBOX")
	if client == "" {
		t.Skip("requires VIORKA_TEST_SINGBOX")
	}
	roots, sni, digest := provisionTestCertificate(t)
	for _, tc := range []struct{ name, proto, mode string }{
		{"sing-box", "tuic", ""},
		{"sing-box", "hysteria2", ""}, {"xray", "hysteria2", ""},
		{"sing-box", "hysteria2", "static"}, {"xray", "hysteria2", "static"},
		{"sing-box", "hysteria2", "proxy"}, {"xray", "hysteria2", "proxy"},
		{"sing-box", "hysteria2", "salamander"}, {"xray", "hysteria2", "salamander"},
		{"sing-box", "hysteria2", "combined"}, {"xray", "hysteria2", "combined"},
	} {
		name := tc.name + "-" + tc.proto
		if tc.mode != "" {
			name += "-" + tc.mode
		}
		t.Run(name, func(t *testing.T) {
			binary := client
			if tc.name == "xray" {
				binary = os.Getenv("VIORKA_TEST_XRAY")
				if binary == "" {
					t.Skip("requires VIORKA_TEST_XRAY")
				}
			}
			echo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "authenticated QUIC") }))
			defer echo.Close()
			udp, err := net.ListenPacket("udp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			port := udp.LocalAddr().(*net.UDPAddr).Port
			udp.Close()
			tcp, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			local := tcp.Addr().(*net.TCPAddr).Port
			tcp.Close()
			c := renderCommand(t, tc.name)
			version := uint64(1)
			svc := &v1.EngineService{ID: "quic", Name: "quic", Enabled: true, ListenHost: "127.0.0.1", ListenPort: uint64(port), Protocol: tc.proto, Password: "test-only-quic-pass", CertificateID: "cert_edge", CertificateSource: "panel", CertificateVersion: &version, CertificateSHA256: digest, ServerName: sni, ShortIds: []string{}}
			if tc.proto == "tuic" {
				svc.Uuid = "12345678-1234-4234-8234-123456789012"
			}
			if tc.mode == "static" || tc.mode == "combined" {
				svc.Masquerade, svc.MasqueradeTitle, svc.MasqueradeBody = "static", "Example <title>", "Status & details"
			}
			if tc.mode == "proxy" {
				svc.Masquerade, svc.MasqueradeUrl = "proxy", "https://www.example.com"
			}
			if tc.mode == "salamander" || tc.mode == "combined" {
				svc.Obfs, svc.ObfsPassword = "salamander", strings.Repeat("a", 64)
			}
			c.Services = []*v1.EngineService{svc}
			cert, _ := serviceCertificatePaths(svc)
			raw, err := Render(c)
			if err != nil {
				t.Fatal(err)
			}
			var cfg map[string]any
			if err = json.Unmarshal(raw, &cfg); err != nil {
				t.Fatal(err)
			}
			if tc.name == "xray" {
				cfg["outbounds"].([]any)[0].(map[string]any)["settings"] = map[string]any{"finalRules": []any{map[string]any{"action": "allow", "network": "tcp", "ip": []string{"127.0.0.1"}, "port": echo.Listener.Addr().(*net.TCPAddr).Port}}}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			defer cancel()
			run := func(bin string, config map[string]any) {
				t.Helper()
				bytes, err := json.Marshal(config)
				if err != nil {
					t.Fatal(err)
				}
				file := filepath.Join(t.TempDir(), "config.json")
				if err = os.WriteFile(file, bytes, 0600); err != nil {
					t.Fatal(err)
				}
				args := []string{"check", "-c", file}
				if bin != client {
					args = []string{"run", "-test", "-c", file}
				}
				if out, err := exec.CommandContext(ctx, bin, args...).CombinedOutput(); err != nil {
					t.Fatalf("native config check: %v %s", err, out)
				}
				cmd := exec.CommandContext(ctx, bin, "run", "-c", file)
				if err = cmd.Start(); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
			}
			run(binary, cfg)
			out := map[string]any{"type": tc.proto, "server": "127.0.0.1", "server_port": port, "password": svc.Password, "tls": map[string]any{"enabled": true, "server_name": sni, "alpn": []string{"h3"}, "certificate_path": cert}}
			if tc.proto == "tuic" {
				out["uuid"] = svc.Uuid
			}
			if svc.Obfs != "" {
				out["obfs"] = map[string]any{"type": svc.Obfs, "password": svc.ObfsPassword}
			}
			runClient := func(port int) {
				run(client, map[string]any{"inbounds": []any{map[string]any{"type": "direct", "listen": "127.0.0.1", "listen_port": port, "network": "tcp", "override_address": "127.0.0.1", "override_port": echo.Listener.Addr().(*net.TCPAddr).Port}}, "outbounds": []any{out}})
			}
			runClient(local)
			httpClient := &http.Client{Timeout: time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
			for {
				resp, err := httpClient.Get(fmt.Sprintf("http://127.0.0.1:%d", local))
				if err == nil {
					body, e := io.ReadAll(resp.Body)
					resp.Body.Close()
					if e == nil && string(body) == "authenticated QUIC" {
						break
					}
				}
				select {
				case <-ctx.Done():
					t.Fatal("authenticated forward failed")
				case <-time.After(50 * time.Millisecond):
				}
			}

			config := &tls.Config{MinVersion: tls.VersionTLS13, ServerName: sni, NextProtos: []string{"h3"}, RootCAs: roots}
			if err := dialQUIC(ctx, "127.0.0.1", svc.ListenPort, config, svc.ObfsPassword); err != nil {
				t.Fatalf("health handshake: %v", err)
			}
			if svc.Obfs != "" && dialQUIC(ctx, "127.0.0.1", svc.ListenPort, config, "") == nil {
				t.Fatal("plain QUIC reached obfuscated inbound")
			}
			config.ServerName = "wrong.example"
			if err := dialQUIC(ctx, "127.0.0.1", svc.ListenPort, config, svc.ObfsPassword); err == nil {
				t.Fatal("invalid SNI accepted")
			}
			// An unauthenticated request in proxy mode would contact the origin.
			if svc.Masquerade == "proxy" {
				return
			}
			invalid, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			badAddr := invalid.Addr().String()
			badPort := invalid.Addr().(*net.TCPAddr).Port
			invalid.Close()
			out["password"] = "incorrect-fixture-password"
			runClient(badPort)
			// Wait for the local client to listen so a failed launch cannot pass the negative check.
			for {
				c, e := net.DialTimeout("tcp", badAddr, 100*time.Millisecond)
				if e == nil {
					c.Close()
					break
				}
				select {
				case <-ctx.Done():
					t.Fatal("negative-test client failed to start")
				case <-time.After(50 * time.Millisecond):
				}
			}
			if resp, e := httpClient.Get("http://" + badAddr); e == nil {
				resp.Body.Close()
				t.Fatal("incorrect password forwarded an HTTP request")
			}
		})
	}
}

func TestHysteria2OptionsRender(t *testing.T) {
	version := uint64(1)
	for _, engine := range []string{"sing-box", "xray"} {
		t.Run(engine, func(t *testing.T) {
			s := &v1.EngineService{Protocol: "hysteria2", Password: "login", CertificateID: "cert_edge", CertificateVersion: &version}
			in := quicInbound(engine, s)
			raw, err := json.Marshal(in)
			if err != nil || strings.Contains(string(raw), "masquerade") || strings.Contains(string(raw), "obfs") || strings.Contains(string(raw), "finalmask") {
				t.Fatal("legacy inbound changed", err)
			}
			s.Masquerade, s.MasqueradeTitle, s.MasqueradeBody = "static", "<title>", "first & second\n<script>alert(1)</script>"
			s.Obfs, s.ObfsPassword = "salamander", strings.Repeat("f", 64)
			in = quicInbound(engine, s)
			var page, ob map[string]any
			status, rewrite := "status_code", "rewrite_host"
			if engine == "xray" {
				status, rewrite = "statusCode", "rewriteHost"
				stream := in["streamSettings"].(map[string]any)
				page = stream["hysteriaSettings"].(map[string]any)["masquerade"].(map[string]any)
				ob = stream["finalmask"].(map[string]any)["udp"].([]any)[0].(map[string]any)
				if ob["settings"].(map[string]any)["password"] != s.ObfsPassword {
					t.Fatal("wrong finalmask password")
				}
			} else {
				page = in["masquerade"].(map[string]any)
				ob = in["obfs"].(map[string]any)
				if ob["password"] != s.ObfsPassword {
					t.Fatal("wrong obfs password")
				}
			}
			if ob["type"] != "salamander" || page["type"] != "string" || page[status] != 200 {
				t.Fatal("invalid native options")
			}
			content := page["content"].(string)
			if strings.Contains(content, "<script>") || !strings.Contains(content, "&lt;title&gt;") ||
				!strings.Contains(content, "first &amp; second<br>&lt;script&gt;") || strings.Contains(content, s.ObfsPassword) ||
				page["headers"].(map[string]string)["Content-Type"] != "text/html; charset=utf-8" {
				t.Fatal("unsafe response")
			}
			s.Masquerade, s.MasqueradeTitle, s.MasqueradeBody, s.MasqueradeUrl = "proxy", "", "", "https://www.example.com"
			page = hysteria2Masquerade(engine, s)
			if page["url"] != s.MasqueradeUrl || page["type"] != "proxy" || page[rewrite] != true || len(page) != 3 {
				t.Fatal("wrong native proxy")
			}
		})
	}
}

func TestMasqueradeAddresses(t *testing.T) {
	good := netip.MustParseAddr("1.1.1.1")
	local := []net.Addr{&net.IPNet{IP: net.ParseIP("8.8.8.8"), Mask: net.CIDRMask(32, 32)}}
	if !allowedMasqueradeAddresses([]netip.Addr{good}, local) || allowedMasqueradeAddresses(nil, local) {
		t.Fatal("bad address count")
	}
	for _, bad := range []string{"127.0.0.1", "0.0.0.0", "169.254.169.254", "10.1.1.1", "100.64.0.1", "::1", "fd00::1", "::ffff:192.168.1.5", "8.8.8.8", "192.0.2.1", "2001:db8::1"} {
		if allowedMasqueradeAddresses([]netip.Addr{good, netip.MustParseAddr(bad)}, local) {
			t.Fatalf("unsafe mixed answers accepted: %s", bad)
		}
	}
	s := &v1.EngineService{Enabled: true, Protocol: "hysteria2", Masquerade: "proxy", MasqueradeUrl: "https://localhost"}
	c := v1.EngineCommand{Services: []*v1.EngineService{s}}
	if err := checkMasqueradeOrigins(t.Context(), c); err == nil {
		t.Fatal("unsafe origin accepted")
	}
	s.Enabled = false
	if err := checkMasqueradeOrigins(t.Context(), c); err != nil {
		t.Fatal("resolved disabled service", err)
	}
}

func TestSharedHysteria2Options(t *testing.T) {
	c, alice := sharedSingboxFixture(t, "hysteria2", "")
	s := c.Services[0]
	s.Masquerade = "static"
	s.Obfs, s.ObfsPassword = "salamander", strings.Repeat("c", 64)
	for _, grants := range [][]singboxGrant{nil, {alice}} {
		doc, err := renderSingboxNative(c, grants)
		if err != nil {
			t.Fatal(err)
		}
		in := doc["inbounds"].([]map[string]any)[0]
		users := in["users"].([]map[string]any)
		if len(users) != len(grants) || len(users) > 0 && users[0]["password"] != alice.Password || in["obfs"].(map[string]any)["password"] != s.ObfsPassword || in["masquerade"] == nil {
			t.Fatal("shared listener options changed during member reconciliation")
		}
	}
}
