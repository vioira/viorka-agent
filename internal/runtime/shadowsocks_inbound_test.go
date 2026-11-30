package runtime

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

// Send an HTTP request through each rendered SS inbound to a test-only echo server.
func TestNativeShadowsocksInbounds(t *testing.T) {
	clientBinary := os.Getenv("VIORKA_TEST_SINGBOX")
	if clientBinary == "" {
		t.Skip("VIORKA_TEST_SINGBOX is not set")
	}
	for _, name := range []string{"sing-box", "xray"} {
		t.Run(name, func(t *testing.T) {
			serverBinary := clientBinary
			if name == "xray" {
				serverBinary = os.Getenv("VIORKA_TEST_XRAY")
				if serverBinary == "" {
					t.Skip("VIORKA_TEST_XRAY is not set")
				}
			}
			destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "SS inbound verified") }))
			defer destination.Close()
			echo := destination.Listener.Addr().(*net.TCPAddr)
			// Hold all addresses until both configurations have been written.
			reserve := func() (net.Listener, int) {
				l, err := net.Listen("tcp4", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { l.Close() })
				return l, l.Addr().(*net.TCPAddr).Port
			}
			c := renderCommand(t, name)
			c.Services = nil
			inbounds, outbounds, rules := []any{}, []any{}, []any{}
			ports := []int{}
			held := []net.Listener{}
			for i, method := range []string{"aes-128-gcm", "aes-256-gcm", "chacha20-ietf-poly1305", "2022-blake3-aes-128-gcm", "2022-blake3-aes-256-gcm", "2022-blake3-chacha20-poly1305"} {
				sl, sp := reserve()
				cl, cp := reserve()
				held = append(held, sl, cl)
				ports = append(ports, cp)
				password := "loopback-fixture"
				if size := v1.ShadowsocksKeySize(method); size > 0 {
					password = base64.StdEncoding.EncodeToString(make([]byte, size))
				}
				tag := fmt.Sprintf("ss-%d", i)
				c.Services = append(c.Services, &v1.EngineService{ID: tag, Name: tag, Enabled: true, ListenHost: "127.0.0.1", ListenPort: uint64(sp), Protocol: "shadowsocks", Method: method, Password: password, ShortIds: []string{}})
				inbounds = append(inbounds, map[string]any{"type": "direct", "tag": "in-" + tag, "listen": "127.0.0.1", "listen_port": cp, "network": "tcp", "override_address": "127.0.0.1", "override_port": echo.Port})
				outbounds = append(outbounds, map[string]any{"type": "shadowsocks", "tag": tag, "server": "127.0.0.1", "server_port": sp, "method": method, "password": password})
				rules = append(rules, map[string]any{"inbound": "in-" + tag, "action": "route", "outbound": tag})
			}
			server, err := Render(c)
			if err != nil {
				t.Fatal(err)
			}
			// Xray's default freedom policy blocks loopback destinations. Allow
			// only this test server in the disposable process.
			if name == "xray" {
				var config map[string]json.RawMessage
				if err := json.Unmarshal(server, &config); err != nil {
					t.Fatal(err)
				}
				var exits []map[string]any
				if err := json.Unmarshal(config["outbounds"], &exits); err != nil || len(exits) != 1 {
					t.Fatal("expected direct outbound", err)
				}
				exits[0]["settings"] = map[string]any{"finalRules": []any{map[string]any{"action": "allow", "network": "tcp", "ip": []string{echo.IP.String()}, "port": echo.Port}}}
				config["outbounds"], err = json.Marshal(exits)
				if err != nil {
					t.Fatal(err)
				}
				server, err = json.Marshal(config)
				if err != nil {
					t.Fatal(err)
				}
			}
			client, err := json.Marshal(map[string]any{"inbounds": inbounds, "outbounds": outbounds, "route": map[string]any{"rules": rules}})
			if err != nil {
				t.Fatal(err)
			}
			for _, l := range held {
				l.Close()
			}
			if err = preflight(context.Background(), c, v1.EngineCommand{}, false); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			run := func(binary string, raw []byte) {
				file := filepath.Join(t.TempDir(), "config.json")
				if err := os.WriteFile(file, raw, 0600); err != nil {
					t.Fatal(err)
				}
				cmd := exec.CommandContext(ctx, binary, "run", "-c", file)
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
			}
			run(serverBinary, server)
			run(clientBinary, client)
			httpClient := &http.Client{Timeout: time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
			for i, port := range ports {
				for {
					resp, err := httpClient.Get("http://127.0.0.1:" + strconv.Itoa(port))
					if err == nil {
						body, readErr := io.ReadAll(resp.Body)
						resp.Body.Close()
						if readErr == nil && string(body) == "SS inbound verified" {
							break
						}
					}
					select {
					case <-ctx.Done():
						t.Fatalf("no authenticated echo through %s", c.Services[i].Method)
					case <-time.After(50 * time.Millisecond):
					}
				}
			}
		})
	}
}
