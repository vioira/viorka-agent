package connection

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/vioira/viorka-agent/internal/config"
	"github.com/vioira/viorka-agent/internal/state"
	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

func TestPanelUserAgentRegistrationAndRotation(t *testing.T) {
	token, ua := strings.Repeat("a", 64), "Viorka/1.0 (edge)"
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.UserAgent() != ua || len(r.Header.Values("User-Agent")) != 1 {
			t.Error("missing private header")
		}
		var body map[string]any
		if json.NewDecoder(r.Body).Decode(&body) != nil || body["token"] != token {
			t.Error("invalid enrollment body")
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"node_id": "node", "protocol_version": "1.0"})
	}))
	defer server.Close()
	dir := filepath.Join(t.TempDir(), "state")
	store, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	cfg := config.Local{PanelURL: server.URL, NodeName: "test", StateDir: dir, ProbeOnly: true}
	c := &Client{cfg: cfg, http: server.Client(), store: store}
	defer c.Close()
	input, err := ReadRegistrationToken(t.Context(), strings.NewReader(token+"."+hex.EncodeToString([]byte(ua))+"\r\n"))
	if err != nil {
		t.Fatal(err)
	}
	// Fail the local header write after the server has bound the key. A
	// subsequent attempt must find the same provisional identity.
	if _, err := store.Identity(server.URL, true); err != nil {
		t.Fatal(err)
	}
	blocked := filepath.Join(dir, userAgentFile)
	if err := os.Mkdir(blocked, 0700); err != nil {
		t.Fatal(err)
	}
	if err = c.Register(t.Context(), input, "test"); err == nil || strings.Contains(err.Error(), ua) {
		t.Fatal("failed bootstrap state reported success or leaked UA")
	}
	provisional, err := store.Identity(server.URL, false)
	if err != nil || provisional.NodeID != "" {
		t.Fatal("header failure left completed registration", err)
	}
	if err := os.Remove(blocked); err != nil {
		t.Fatal(err)
	}
	if err := c.savePanelHeader("node", 0, ua); err != nil {
		t.Fatal(err)
	}
	restarted, err := New(cfg, store)
	if err != nil {
		t.Fatal(err)
	}
	if restarted.userAgent() != "" {
		t.Fatal("used unbound header")
	}
	restarted.Close()
	if err = c.Register(t.Context(), input, "test"); err != nil {
		t.Fatal(err)
	}
	check := func(want string) {
		t.Helper()
		next, err := New(cfg, store)
		if err != nil {
			t.Fatal(err)
		}
		defer next.Close()
		if next.userAgent() != want {
			t.Fatal("persisted User-Agent mismatch")
		}
		info, err := os.Stat(filepath.Join(dir, userAgentFile))
		if err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
			t.Fatal("private state permissions")
		}
	}
	bound, err := store.Identity(server.URL, false)
	if err != nil || !bytes.Equal(bound.PrivateKey, provisional.PrivateKey) {
		t.Fatal("registration retry replaced key", err)
	}
	check(ua)
	apply := func(rev int64, value string, status string, wantErr error) {
		t.Helper()
		msg := v1.Message(v1.PanelUserAgentType, "node", "command", v1.PanelUserAgent{Revision: rev, Value: &value})
		sent := false
		err := c.applyPanelHeader(msg, "node", func(e v1.Envelope) error {
			sent = true
			var result v1.PanelUserAgentResult
			if e.CorrelationID != msg.MessageID || e.Type != v1.PanelUserAgentResultType || v1.Decode(e.Payload, &result) != nil || result.Revision != rev || result.State != status {
				t.Fatal("invalid acknowledgment")
			}
			if value != "" && strings.Contains(string(e.Payload), value) {
				t.Fatal("secret in acknowledgment")
			}
			if status == "applied" {
				check(value)
			}
			return nil
		})
		if !sent || !errors.Is(err, wantErr) {
			t.Fatalf("incorrect reconnect decision %v", err)
		}
	}
	apply(2, "New-Value", "applied", errSessionChanged)
	apply(2, "New-Value", "applied", nil)
	apply(1, ua, "stale", nil)
	apply(2, ua, "stale", nil)
	check("New-Value")
	apply(3, "", "applied", errSessionChanged)
	check("")
}

func TestPanelUserAgentInvalidInput(t *testing.T) {
	token := strings.Repeat("f", 64)
	for _, value := range []string{"", " x", "x ", "x\ry", "x\ny", "x\x00", "x\t", "x\"", "x\\", "非", strings.Repeat("x", 193)} {
		if _, err := ReadRegistrationToken(t.Context(), strings.NewReader(token+"."+hex.EncodeToString([]byte(value)))); err == nil {
			t.Fatal("accepted malformed header")
		}
	}
	c := new(Client)
	for _, payload := range []any{map[string]int{"revision": 2}, map[string]any{"revision": 1, "value": "bad\nheader"}, map[string]any{"revision": 0, "value": ""}} {
		msg := v1.Message(v1.PanelUserAgentType, "node", "id", payload)
		if err := c.applyPanelHeader(msg, "node", func(v1.Envelope) error { t.Fatal("invalid update acknowledged"); return nil }); err == nil {
			t.Fatal("accepted invalid UA command")
		}
	}
	value := "New-Value"
	msg := v1.Message(v1.PanelUserAgentType, "node", "id", v1.PanelUserAgent{Revision: 3, Value: &value})
	var result v1.PanelUserAgentResult
	err := c.applyPanelHeader(msg, "node", func(e v1.Envelope) error { return v1.Decode(e.Payload, &result) })
	if err != nil || result.State != "failed" || c.userAgent() != "" {
		t.Fatal("failed persistence changed active UA")
	}
}

func TestPanelUserAgentReenrollmentAndPolicyFailure(t *testing.T) {
	const original, replacement = "private-ua-one", "private-ua-two"
	token := strings.Repeat("1", 64)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery != "" {
			t.Error("unexpected query")
		}
		switch r.URL.Path {
		case "/api/v1/agents/challenge":
			if r.UserAgent() != original {
				t.Error("bootstrap header missing")
			}
			w.WriteHeader(http.StatusPreconditionFailed)
			_ = json.NewEncoder(w).Encode(map[string]string{"code": "user_agent_required", "message": original})
		case "/api/v1/agents/enroll":
			if r.UserAgent() != replacement {
				t.Error("explicit header missing")
			}
			var body map[string]string
			if json.NewDecoder(r.Body).Decode(&body) != nil || body["token"] != token || len(body) != 3 {
				t.Error("unexpected enrollment body")
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"node_id": "node", "protocol_version": "1.0"})
		default:
			t.Error("unknown route")
		}
	}))
	defer server.Close()
	dir := filepath.Join(t.TempDir(), "state")
	store, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	cfg := config.Local{PanelURL: server.URL, PanelUserAgent: original, StateDir: dir, NodeName: "example", ProbeOnly: true}
	c := &Client{cfg: cfg, store: store, http: server.Client()}
	defer c.Close()
	err = c.post(t.Context(), "/api/v1/agents/challenge", struct{}{}, nil)
	if err == nil || errors.Is(err, ErrIdentityRejected) || !strings.Contains(err.Error(), "user_agent_required") || strings.Contains(err.Error(), original) {
		t.Fatal("policy response was terminal, absent or leaked a header")
	}
	if err = c.Reenroll(t.Context(), token+"."+hex.EncodeToString([]byte(replacement)), "node", server.URL); err != nil {
		t.Fatal(err)
	}
	next, err := New(cfg, store)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	if next.userAgent() != replacement {
		t.Fatal("saved value not used after reenrollment")
	}
	if err = store.Write(userAgentFile, panelHeader{Panel: server.URL, Node: "another", Revision: 1, Value: original}); err != nil {
		t.Fatal(err)
	}
	if _, err = New(cfg, store); err == nil || strings.Contains(err.Error(), original) {
		t.Fatal("mismatched state accepted or leaked")
	}
	cfg.PanelUserAgent = "bad\r\nvalue"
	if cfg.Validate() == nil {
		t.Fatal("invalid bootstrap header accepted")
	}
}
