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
	"os"
	"os/exec"
	"path/filepath"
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
	for _, tc := range []struct{ name, proto string }{{"sing-box", "hysteria2"}, {"sing-box", "tuic"}, {"xray", "hysteria2"}} {
		t.Run(tc.name+"-"+tc.proto, func(t *testing.T) {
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

			config := &tls.Config{MinVersion: tls.VersionTLS13, ServerName: sni, NextProtos: []string{"h3"}, RootCAs: roots}
			if err := dialQUIC(ctx, "127.0.0.1", svc.ListenPort, config); err != nil {
				t.Fatalf("health handshake: %v", err)
			}
			config.ServerName = "wrong.example"
			if err := dialQUIC(ctx, "127.0.0.1", svc.ListenPort, config); err == nil {
				t.Fatal("invalid SNI accepted")
			}
		})
	}
}
