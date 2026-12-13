package runtime

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	v1 "github.com/vioira/viorka-agent/protocol/v1"
	"io"
	"reflect"
	"strings"
	"testing"
)

func renderCommand(t *testing.T, name string) v1.EngineCommand {
	t.Helper()
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s := &v1.EngineService{ID: "service", Name: "service", Enabled: true, ListenHost: "127.0.0.1", ListenPort: 8443, TargetHost: "example.com", TargetPort: 443, ServerName: "example.com", Uuid: "12345678-1234-4234-8234-123456789012", PrivateKey: base64.RawURLEncoding.EncodeToString(key.Bytes()), ShortIds: []string{"0123456789abcdef", "ab12"}}
	if name == "realm" {
		s.ServerName = ""
		s.Uuid = ""
		s.PrivateKey = ""
		s.ShortIds = []string{}
	}
	return v1.EngineCommand{Name: name, Version: v1.EngineMinimumVersion(name), Revision: 1, RunIntent: "running", Services: []*v1.EngineService{s}}
}
func TestRenderUsesSeparateNativeFormats(t *testing.T) {
	for _, name := range []string{"sing-box", "xray", "realm"} {
		t.Run(name, func(t *testing.T) {
			c := renderCommand(t, name)
			b, err := Render(c)
			if err != nil {
				t.Fatal(err)
			}
			if name == "realm" {
				if !strings.Contains(string(b), `remote = "example.com:443"`) || !strings.Contains(string(b), "use_udp = false") {
					t.Fatal(string(b))
				}
			} else {
				var doc map[string]any
				if json.Unmarshal(b, &doc) != nil || len(doc["inbounds"].([]any)) != 1 {
					t.Fatal(string(b))
				}
				in := doc["inbounds"].([]any)[0].(map[string]any)
				if name == "sing-box" && in["type"] != "vless" || name == "xray" && in["protocol"] != "vless" {
					t.Fatal(in)
				}
				var shortIDs []any
				if name == "sing-box" {
					shortIDs = in["tls"].(map[string]any)["reality"].(map[string]any)["short_id"].([]any)
				} else {
					shortIDs = in["streamSettings"].(map[string]any)["realitySettings"].(map[string]any)["shortIds"].([]any)
				}
				if len(shortIDs) != 2 || shortIDs[0] != c.Services[0].ShortIds[0] || shortIDs[1] != c.Services[0].ShortIds[1] {
					t.Fatalf("rendered short IDs: %+v", shortIDs)
				}
			}
			c.Services[0].Enabled = false
			b, err = Render(c)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(b), "example.com") {
				t.Fatal("disabled service rendered")
			}
		})
	}
}

func TestOutboundIPModeKeepsDualStackRendering(t *testing.T) {
	for _, name := range []string{"sing-box", "xray"} {
		t.Run(name, func(t *testing.T) {
			c := renderCommand(t, name)
			c.Services[0].ListenHost = "::"
			legacy, err := Render(c)
			if err != nil {
				t.Fatal(err)
			}
			c.OutboundIpMode = v1.OutboundDualStack
			dual, err := Render(c)
			if err != nil || !bytes.Equal(legacy, dual) || bytes.Contains(dual, []byte("ipv4_only")) || bytes.Contains(dual, []byte("ForceIPv4")) {
				t.Fatalf("dual stack changed the default configuration: %v", err)
			}
			c.OutboundIpMode = v1.OutboundIPv4Only
			ipv4, err := Render(c)
			if err != nil || bytes.Equal(dual, ipv4) || !bytes.Contains(ipv4, []byte(`"listen":"::"`)) {
				t.Fatalf("outbound selection missing or changed the listener: %v", err)
			}
		})
	}
}

func TestXrayOutboundIPv4WithSharedUsers(t *testing.T) {
	c := renderCommand(t, "xray")
	c.Services[0].SharedUsers, c.Services[0].Uuid = true, ""
	c.OutboundIpMode = v1.OutboundIPv4Only
	raw, err := Render(c)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		DNS       struct{ QueryStrategy string }
		Outbounds []struct {
			Protocol, Tag  string
			StreamSettings struct {
				Sockopt struct{ DomainStrategy string }
			}
			Settings struct {
				FinalRules []struct {
					Action string
					IP     []string
				}
			}
		}
		Routing struct {
			Rules []struct {
				InboundTag  []string
				OutboundTag string
			}
		}
	}
	if err := json.Unmarshal(raw, &doc); err != nil || len(doc.Outbounds) != 2 {
		t.Fatal("missing direct or metering outbound", err)
	}
	direct, discard := doc.Outbounds[0], doc.Outbounds[1]
	if direct.Protocol != "freedom" || direct.StreamSettings.Sockopt.DomainStrategy != "ForceIPv4" || doc.DNS.QueryStrategy != "UseIPv4" {
		t.Fatal("domain resolution is not restricted to IPv4")
	}
	if rules := direct.Settings.FinalRules; len(rules) != 1 || rules[0].Action != "block" || !reflect.DeepEqual(rules[0].IP, []string{"::/0"}) {
		t.Fatal("literal IPv6 addresses are not blocked")
	}
	if rules := doc.Routing.Rules; discard.Protocol != "blackhole" || len(rules) != 1 || rules[0].OutboundTag != discard.Tag || !reflect.DeepEqual(rules[0].InboundTag, []string{meterTag}) {
		t.Fatal("metering traffic escaped its dedicated discard route")
	}
}

func TestRealmUDPOnlyAppliesToSelectedEndpoint(t *testing.T) {
	cmd := renderCommand(t, "realm")
	udp := *cmd.Services[0]
	udp.ID, udp.Protocol = "quic-forward", "udp"
	cmd.Services = append(cmd.Services, &udp)
	raw, err := Render(cmd)
	if err != nil {
		t.Fatal(err)
	}
	endpoints := strings.Split(string(raw), "[[endpoints]]")
	if len(endpoints) != 3 || strings.Contains(endpoints[1], "use_udp") || !strings.Contains(endpoints[2], "network = { no_tcp = true, use_udp = true }") {
		t.Fatalf("unexpected endpoint networks: %s", raw)
	}
	if err := v1.ValidateEngineConfiguration("realm", &v1.EngineConfiguration{Revision: cmd.Revision, Files: []*v1.EngineConfigFile{{Name: "config.toml", Content: string(raw)}}}); err != nil {
		t.Fatal(err)
	}
}

func TestExtractRejectsLinksAndDuplicateBinaries(t *testing.T) {
	for _, kind := range []string{"valid", "symlink", "duplicate"} {
		var out bytes.Buffer
		gz := gzip.NewWriter(&out)
		tw := tar.NewWriter(gz)
		n := 1
		if kind == "duplicate" {
			n = 2
		}
		for i := 0; i < n; i++ {
			body := []byte{0x7f, 'E', 'L', 'F', 1}
			h := &tar.Header{Name: "release/realm", Mode: 0700, Size: int64(len(body)), Typeflag: tar.TypeReg}
			if kind == "symlink" {
				h.Typeflag = tar.TypeSymlink
				h.Size = 0
				h.Linkname = "/bin/sh"
			}
			if err := tw.WriteHeader(h); err != nil {
				t.Fatal(err)
			}
			if h.Size > 0 {
				tw.Write(body)
			}
		}
		tw.Close()
		gz.Close()
		_, err := extractBinary(context.Background(), bytes.NewReader(out.Bytes()), int64(out.Len()), "realm", false, io.Discard)
		if (err == nil) != (kind == "valid") {
			t.Fatalf("%s %v", kind, err)
		}
	}
}

func TestShadowsocksInboundRender(t *testing.T) {
	for _, engine := range []string{"sing-box", "xray"} {
		c := renderCommand(t, engine)
		c.Services = append(c.Services, &v1.EngineService{ID: "ss", Name: "SS", Enabled: true, Protocol: "shadowsocks", Method: "2022-blake3-aes-128-gcm", Password: "AAAAAAAAAAAAAAAAAAAAAA==", ListenHost: "127.0.0.1", ListenPort: 8388})
		raw, err := Render(c)
		if err != nil {
			t.Fatal(err)
		}
		var config struct {
			Inbounds []map[string]any `json:"inbounds"`
		}
		if err = json.Unmarshal(raw, &config); err != nil || len(config.Inbounds) != 2 {
			t.Fatalf("mixed inbound render: %v", err)
		}
		inbound := config.Inbounds[1]
		settings := inbound
		if engine == "xray" {
			if inbound["protocol"] != "shadowsocks" {
				t.Fatal("wrong Xray protocol")
			}
			settings = inbound["settings"].(map[string]any)
		} else if inbound["type"] != "shadowsocks" {
			t.Fatal("wrong sing-box protocol")
		}
		if settings["network"] != "tcp" || settings["method"] != c.Services[1].Method || settings["password"] != c.Services[1].Password {
			t.Fatal("wrong SS settings")
		}
	}
}

func TestPlainProxyInboundRender(t *testing.T) {
	for _, engine := range []string{"sing-box", "xray"} {
		for _, protocol := range []string{"socks5", "http"} {
			t.Run(engine+"/"+protocol, func(t *testing.T) {
				c := renderCommand(t, engine)
				s := &v1.EngineService{
					ID: "in", Name: "Local proxy", Enabled: true, Protocol: protocol,
					ListenHost: "127.0.0.1", ListenPort: 1080, Username: "app", Password: "local-pass",
				}
				c.Services = append(c.Services, s)
				raw, err := Render(c)
				if err != nil {
					t.Fatal(err)
				}
				var doc struct {
					Inbounds []map[string]any
					Route    struct{ Rules []map[string]any }
				}
				if err := json.Unmarshal(raw, &doc); err != nil || len(doc.Inbounds) != 2 {
					t.Fatal("expected both services", err)
				}
				in := doc.Inbounds[1]
				native := protocol
				if protocol == "socks5" {
					native = "socks"
				}
				if in["tag"] != s.ID || in["listen"] != s.ListenHost || in["tls"] != nil || in["streamSettings"] != nil {
					t.Fatal("unexpected listener or TLS options")
				}
				if engine == "sing-box" {
					users := []any{map[string]any{"username": s.Username, "password": s.Password}}
					if in["type"] != native || in["listen_port"] != float64(s.ListenPort) || !reflect.DeepEqual(in["users"], users) {
						t.Fatal("incorrect sing-box inbound")
					}
					if protocol == "socks5" {
						reject := map[string]any{"action": "reject", "inbound": []any{s.ID}, "network": "udp"}
						if len(doc.Route.Rules) == 0 || !reflect.DeepEqual(doc.Route.Rules[0], reject) {
							t.Fatal("missing scoped UDP rejection before user routing")
						}
					}
				} else {
					settings := map[string]any{"accounts": []any{map[string]any{"user": s.Username, "pass": s.Password}}}
					if protocol == "socks5" {
						settings["auth"], settings["udp"] = "password", false
					}
					if in["protocol"] != native || in["port"] != float64(s.ListenPort) || !reflect.DeepEqual(in["settings"], settings) {
						t.Fatal("incorrect Xray inbound")
					}
				}
			})
		}
	}
}
