package runtime

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

func TestNativePlainProxyInbounds(t *testing.T) {
	for _, engine := range []struct{ name, env, mode string }{
		{"sing-box", "VIORKA_TEST_SINGBOX", v1.OutboundDualStack},
		{"sing-box", "VIORKA_TEST_SINGBOX", v1.OutboundIPv4Only},
		{"xray", "VIORKA_TEST_XRAY", v1.OutboundDualStack},
		{"xray", "VIORKA_TEST_XRAY", v1.OutboundIPv4Only},
	} {
		t.Run(engine.name+"/"+engine.mode, func(t *testing.T) {
			binary := os.Getenv(engine.env)
			if binary == "" {
				t.Skipf("set %s to the pinned binary", engine.env)
			}
			echo := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "verified") })
			plain, secure := httptest.NewServer(echo), httptest.NewTLSServer(echo)
			defer plain.Close()
			defer secure.Close()
			command := renderCommand(t, engine.name)
			command.OutboundIpMode = engine.mode
			command.Services = nil
			endpoints := map[string]string{}
			var held []net.Listener
			for _, protocol := range []string{"socks5", "http"} {
				l, err := net.Listen("tcp4", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { l.Close() })
				held = append(held, l)
				endpoints[protocol] = l.Addr().String()
				command.Services = append(command.Services, &v1.EngineService{
					ID: protocol, Name: protocol, Protocol: protocol, Enabled: true,
					ListenHost: "127.0.0.1", ListenPort: uint64(l.Addr().(*net.TCPAddr).Port),
					Username: "fixture-user", Password: "fixture-password", ShortIds: []string{},
				})
			}
			config, err := Render(command)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "config.json")
			if err = os.WriteFile(path, config, 0600); err != nil {
				t.Fatal(err)
			}
			for _, l := range held {
				l.Close()
			}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			if err = preflight(ctx, command, v1.EngineCommand{}, false); err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(ctx, binary, "run", "-c", path)
			if err = cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() { cancel(); _ = cmd.Wait() }()
			for _, service := range command.Services {
				t.Run(service.Protocol, func(t *testing.T) {
					address := endpoints[service.Protocol]
					for {
						conn, err := net.DialTimeout("tcp", address, 50*time.Millisecond)
						if err == nil {
							conn.Close()
							break
						}
						select {
						case <-ctx.Done():
							t.Fatal("proxy did not start")
						case <-time.After(25 * time.Millisecond):
						}
					}
					for _, auth := range []struct {
						label string
						user  *url.Userinfo
						want  bool
					}{
						{"valid", url.UserPassword(service.Username, service.Password), true},
						{"wrong", url.UserPassword(service.Username, "wrong"), false},
						{"anonymous", nil, false},
					} {
						t.Run(auth.label, func(t *testing.T) {
							proxyURL := &url.URL{Scheme: service.Protocol, Host: address, User: auth.user}
							transport := secure.Client().Transport.(*http.Transport).Clone()
							transport.Proxy = http.ProxyURL(proxyURL)
							defer transport.CloseIdleConnections()
							client := &http.Client{Transport: transport, Timeout: 2 * time.Second}
							if auth.want && service.Protocol == "socks5" {
								t.Run("outbound", func(t *testing.T) {
									checkNativeIPMode(t, client, plain.URL, engine.mode)
								})
							}
							for _, destination := range []string{plain.URL, secure.URL} {
								resp, err := client.Get(destination)
								if err != nil {
									if auth.want {
										t.Fatalf("authenticated request failed: %v", err)
									}
									continue
								}
								body, err := io.ReadAll(resp.Body)
								resp.Body.Close()
								if err != nil || (resp.StatusCode == http.StatusOK && string(body) == "verified") != auth.want {
									t.Fatalf("unexpected proxy response for %s: HTTP %d", destination, resp.StatusCode)
								}
							}
						})
					}
				})
			}
		})
	}
}

func checkNativeIPMode(t *testing.T, client *http.Client, ipv4, mode string) {
	check := func(target string, want bool) {
		t.Helper()
		resp, err := client.Get(target)
		if err != nil {
			if want {
				t.Fatalf("%s: %v", target, err)
			}
			return
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err != nil || (resp.StatusCode == http.StatusOK && string(b) == "verified") != want {
			t.Fatalf("%s: unexpected HTTP %d, %v", target, resp.StatusCode, err)
		}
	}
	// SOCKS5 passes the hostname through, so the native engine resolves it.
	check(strings.Replace(ipv4, "127.0.0.1", "localhost", 1), true)
	ln, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback unavailable: %v", err)
	}
	ipv6 := &httptest.Server{Listener: ln, Config: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, "verified")
	})}}
	ipv6.Start()
	defer ipv6.Close()
	check(ipv6.URL, mode == v1.OutboundDualStack)
	if mode == v1.OutboundIPv4Only {
		// No IPv4 listener at this port. A fallback to ::1 would succeed.
		check(strings.Replace(ipv6.URL, "[::1]", "localhost", 1), false)
	}
}
