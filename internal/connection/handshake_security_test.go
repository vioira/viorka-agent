package connection

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/vioira/viorka-agent/internal/config"
	"github.com/vioira/viorka-agent/internal/state"
	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

func TestSessionResponseBounds(t *testing.T) {
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, token string
		lifetime    time.Duration
	}{
		{"nonhex", strings.Repeat("z", 64), 15 * time.Minute},
		{"control", strings.Repeat("a", 63) + "\n", 15 * time.Minute},
		{"expired", strings.Repeat("a", 64), -time.Second},
		{"too short", strings.Repeat("a", 64), 20 * time.Second},
		{"too long", strings.Repeat("a", 64), time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/agents/challenge" {
					ch := panelChallenge{ID: "nonce", ExpiresAt: time.Now().UTC().Add(time.Minute)}
					ch.Message = fmt.Sprintf("viorka-agent-session-v1\n%s\nnode\n%s\n%s", r.Header.Get("Viorka-Agent-Origin"), ch.ID, ch.ExpiresAt.Format(time.RFC3339Nano))
					_ = json.NewEncoder(w).Encode(ch)
					return
				}
				_ = json.NewEncoder(w).Encode(v1.SessionRenewed{Token: tc.token, ExpiresAt: time.Now().Add(tc.lifetime)})
			}))
			defer server.Close()
			c := Client{cfg: config.Local{PanelURL: server.URL}, http: server.Client()}
			defer c.Close()
			got, err := c.credentials(t.Context(), state.Identity{NodeID: "node", PrivateKey: key})
			if err == nil || got.Token != "" || c.sessions.current.Token != "" || strings.Contains(err.Error(), tc.token) {
				t.Fatal("invalid session was accepted, retained or disclosed")
			}
		})
	}
}

func TestPanelFailureRedactionAndBackoff(t *testing.T) {
	secret := strings.Repeat("face", 16)
	for _, tc := range []struct {
		name   string
		status int
		hint   string
		wait   time.Duration
		ws     bool
	}{
		{"unknown code", 409, "", 0, false},
		{"identity", 401, "", 0, false},
		{"https", 429, "12", 12 * time.Second, false},
		{"ws", 429, "5", 5 * time.Second, true},
		{"ws bounded", 429, "86400", time.Minute, true},
		{"ws invalid", 429, "-1", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Retry-After", tc.hint)
				w.WriteHeader(tc.status)
				fmt.Fprintf(w, `{"code":"%s","message":"%s"}`, secret, secret)
			}))
			defer server.Close()
			c := Client{cfg: config.Local{PanelURL: server.URL}, http: server.Client()}
			defer c.Close()
			var output bytes.Buffer
			c.SetLogOutput(&output)
			var err error
			if tc.ws {
				c.sessions.current = sessionCredential{Token: secret, ExpiresAt: time.Now().Add(15 * time.Minute)}
				err = c.connect(t.Context(), state.Identity{NodeID: "node"}, nil)
				if c.sessions.blocked != nil || c.sessions.current.Token != secret {
					t.Fatal("rate limiting invalidated the session")
				}
			} else {
				err = c.post(t.Context(), "/api/v1/agents/session", nil, nil)
			}
			var failure *connectionFailure
			if !errors.As(err, &failure) || failure.status != tc.status || failure.retryAfter != tc.wait || (tc.status == 429 && failure.reason != "rate_limited") {
				t.Fatal("unexpected failure classification")
			}
			c.logConnectionEnd(err, 0, 0, false)
			if strings.Contains(err.Error()+output.String(), secret) {
				t.Fatal("remote code reached diagnostics")
			}
		})
	}
}
