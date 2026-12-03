package runtime

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

func sharedSingboxFixture(t *testing.T, protocol, method string) (v1.EngineCommand, singboxGrant) {
	t.Helper()
	c := renderCommand(t, "sing-box")
	c.SingboxMetering = true
	s := c.Services[0]
	g := singboxGrant{ServiceID: s.ID, GrantID: "alice", Mark: 0x1100}
	s.SharedUsers, s.Protocol, s.Method = true, protocol, method
	if protocol == "" || protocol == "tuic" {
		g.UUID = s.Uuid
	}
	s.Uuid = ""
	if protocol != "" {
		g.Password = "personal-password"
		s.PrivateKey, s.TargetHost, s.TargetPort, s.ShortIds = "", "", 0, nil
		if v1.IsQUICInbound(protocol) {
			s.CertificateID = "certificate"
		} else {
			s.ServerName = ""
		}
	}
	if v1.IsPlainProxyInbound(protocol) {
		g.Username = "private-name"
	}
	if size := v1.ShadowsocksKeySize(method); size > 0 {
		s.Password = base64.StdEncoding.EncodeToString(make([]byte, size))
		g.Password = base64.StdEncoding.EncodeToString([]byte(strings.Repeat("a", size)))
	}
	return c, g
}

func TestSingboxSharedCredentialsAndZeroGrantListeners(t *testing.T) {
	cases := []struct{ protocol, method string }{
		{"", ""}, {"hysteria2", ""}, {"tuic", ""}, {"socks5", ""}, {"http", ""},
		{"shadowsocks", "aes-128-gcm"}, {"shadowsocks", "aes-256-gcm"}, {"shadowsocks", "chacha20-ietf-poly1305"},
		{"shadowsocks", "2022-blake3-aes-128-gcm"}, {"shadowsocks", "2022-blake3-aes-256-gcm"},
	}
	for _, tc := range cases {
		t.Run(tc.protocol+"/"+tc.method, func(t *testing.T) {
			c, alice := sharedSingboxFixture(t, tc.protocol, tc.method)
			zero, err := renderSingboxNative(c, nil)
			if err != nil {
				t.Fatal(err)
			}
			pauses := v1.IsPlainProxyInbound(tc.protocol) || tc.protocol == "shadowsocks"
			inbounds := zero["inbounds"].([]map[string]any)
			if pauses && len(inbounds) != 0 || !pauses && (len(inbounds) != 1 || len(inbounds[0]["users"].([]map[string]any)) != 0) {
				t.Fatal("zero-grant inbound did not fail closed")
			}
			if !c.Services[0].Enabled {
				t.Fatal("renderer mutated the published listener")
			}
			full, err := renderSingboxNative(c, []singboxGrant{alice})
			if err != nil {
				t.Fatal(err)
			}
			native := full["inbounds"].([]map[string]any)[0]
			users := native["users"].([]map[string]any)
			if len(users) != 1 {
				t.Fatal("personal user was not rendered")
			}
			identifier := "name"
			if v1.IsPlainProxyInbound(tc.protocol) {
				identifier = "username"
			}
			if users[0][identifier] != alice.authUser(c.Services[0]) ||
				alice.UUID != "" && users[0]["uuid"] != alice.UUID ||
				alice.Password != "" && users[0]["password"] != alice.Password {
				t.Fatal("personal credential fields are incorrect")
			}
			if s := c.Services[0]; s.Password != "" && native["password"] != s.Password {
				t.Fatal("SS2022 server key is missing")
			}
		})
	}
}

func TestSingboxSharedRouteOrderAndEligibleOutbounds(t *testing.T) {
	c, alice := sharedSingboxFixture(t, "", "")
	ordinary := *c.Services[0]
	ordinary.ID, ordinary.ListenPort, ordinary.SharedUsers, ordinary.Uuid = "ordinary", 8444, false, alice.UUID
	c.Services = append(c.Services, &ordinary)
	proxy := func(id string, port uint64) *v1.EngineOutbound {
		return &v1.EngineOutbound{ID: id, Name: id, Type: "socks", Server: "127.0.0.1", ServerPort: port}
	}
	c.Outbounds = []*v1.EngineOutbound{proxy("preferred", 1080), proxy("ordinary-only", 2080), proxy("shadowed", 3080)}
	c.Routing = &v1.EngineRouting{OutboundIds: []string{"preferred", "ordinary-only", "shadowed"}, Final: "direct", Rules: []*v1.EngineRouteRule{
		{ID: "deny-port", Name: "Deny port", Enabled: true, Port: []uint64{23}, Outbound: "reject"},
		{ID: "only-ordinary", Name: "Ordinary", Enabled: true, Inbound: []string{ordinary.ID}, MatchAll: true, Outbound: "ordinary-only"},
		{ID: "allow-tcp", Name: "Prefer TCP", Enabled: true, Port: []uint64{443}, Network: []string{"tcp"}, Outbound: "preferred"},
		{ID: "terminal", Name: "Shared fallback", Enabled: true, Inbound: []string{alice.ServiceID}, MatchAll: true, Outbound: "direct"},
		{ID: "shadowed", Name: "Shadowed", Enabled: true, Port: []uint64{80}, Outbound: "shadowed"},
	}}
	conf, err := renderSingboxNative(c, []singboxGrant{alice})
	if err != nil {
		t.Fatal(err)
	}
	route := conf["route"].(map[string]any)
	var actions, marks []string
	for _, entry := range route["rules"].([]any) {
		rule := entry.(map[string]any)
		if rule["action"] != "route" {
			actions = append(actions, rule["action"].(string))
			continue
		}
		actions = append(actions, rule["outbound"].(string))
	}
	for _, entry := range conf["outbounds"].([]any) {
		outbound := entry.(map[string]any)
		if outbound["routing_mark"] == alice.Mark {
			marks = append(marks, outbound["tag"].(string))
		}
	}
	wantMarks := []string{"sb-shared-00001100-egress-preferred", "sb-shared-00001100-sb-egress-direct"}
	wantActions := []string{"reject", "egress-ordinary-only", wantMarks[0], "egress-preferred", wantMarks[1], "egress-shadowed", "reject"}
	if !reflect.DeepEqual(actions, wantActions) || !reflect.DeepEqual(marks, wantMarks) {
		t.Fatalf("ordered routing or eligible marked outbounds incorrect: %v %v", actions, marks)
	}
	rules := route["rules"].([]any)
	marked := rules[2].(map[string]any)["rules"].([]map[string]any)
	if marked[0]["auth_user"] != alice.GrantID || marked[0]["inbound"] != alice.ServiceID ||
		marked[1]["mode"] != "and" || len(marked[1]["rules"].([]map[string]any)) != 2 {
		t.Fatal("marked variant did not preserve logical conditions")
	}
	unmarked := rules[3].(map[string]any)["rules"].([]map[string]any)
	if !reflect.DeepEqual(unmarked[0]["inbound"], []string{ordinary.ID}) ||
		!reflect.DeepEqual(rules[len(rules)-1].(map[string]any)["inbound"], []string{alice.ServiceID}) {
		t.Fatal("an unknown shared identity could take an unmetered route")
	}
}

func TestSingboxSharedStageAndInspection(t *testing.T) {
	m, dir, _ := singboxFixture(t)
	c, alice := sharedSingboxFixture(t, "socks5", "")
	bob := alice
	bob.GrantID, bob.Mark = "bob", 0x2200
	if _, err := renderSingboxFilesWithUsers(c, []singboxGrant{alice, bob}); !errors.Is(err, errInvalidSingboxUser) {
		t.Fatal("duplicate shared username was accepted")
	}
	bob.Username = "bob-account"
	foreign := bob
	foreign.Mark |= 1
	if _, err := renderSingboxFilesWithUsers(c, []singboxGrant{alice, foreign}); !errors.Is(err, errInvalidSingboxUser) {
		t.Fatal("an unreserved mark bit was accepted")
	}
	grants := []singboxGrant{bob, alice}
	generation, err := m.stageSingboxUsers(context.Background(), dir, c, grants)
	if err != nil {
		t.Fatal(err)
	}
	active, err := singboxGeneration(dir)
	if err != nil || active != "" {
		t.Fatalf("preflight activated the configuration: %q %v", active, err)
	}
	file := filepath.Join(dir, generation, "01-service.json")
	info, err := os.Stat(file)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("personal credentials are not stored in a private file", err)
	}
	data, err := os.ReadFile(file)
	if err != nil || !json.Valid(data) {
		t.Fatal("staged shared config is invalid", err)
	}
	if err = switchSingbox(dir, generation); err != nil {
		t.Fatal(err)
	}
	if err = inspectSingboxWithUsers(dir, c, []singboxGrant{alice, bob}); err != nil {
		t.Fatalf("staged config is not deterministic: %v", err)
	}
	if err = inspectSingboxWithUsers(dir, c, []singboxGrant{alice}); !errors.Is(err, errSingboxConfigMismatch) {
		t.Fatal("inspection missed an unexpected credential")
	}
}

func TestSingboxSharedNativeCheck(t *testing.T) {
	binary := os.Getenv("VIORKA_TEST_SINGBOX")
	if binary == "" {
		t.Skip("set VIORKA_TEST_SINGBOX to the pinned sing-box binary")
	}
	c, alice := sharedSingboxFixture(t, "shadowsocks", "2022-blake3-aes-128-gcm")
	c.Routing = &v1.EngineRouting{Final: "direct", Sniff: true, Rules: []*v1.EngineRouteRule{
		{ID: "deny", Name: "Deny", Enabled: true, Port: []uint64{23}, Outbound: "reject"},
		{ID: "marked", Name: "Marked", Enabled: true, Port: []uint64{443}, Network: []string{"tcp"}, Outbound: "direct"},
	}}
	bob := alice
	bob.GrantID, bob.Mark = "bob", 0x2200
	bob.Password = base64.StdEncoding.EncodeToString([]byte(strings.Repeat("b", 16)))
	for _, grants := range [][]singboxGrant{nil, {alice, bob}} {
		files, err := renderSingboxFilesWithUsers(c, grants)
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		for name, data := range files {
			if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
				t.Fatal(err)
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err = exec.CommandContext(ctx, binary, "check", "-C", dir).Run()
		cancel()
		if err != nil {
			t.Fatalf("native sing-box check failed with %d active grants: %v", len(grants), err)
		}
	}
}
