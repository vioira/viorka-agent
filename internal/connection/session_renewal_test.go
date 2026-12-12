package connection

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/vioira/viorka-agent/internal/config"
	"github.com/vioira/viorka-agent/internal/state"
	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

func TestInPlaceWSRenewalSurvivesPreviousRotationDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	publicKey, privateKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	previous := sessionCredential{Token: strings.Repeat("a", 64), ExpiresAt: time.Now().Add(32 * time.Second), Generation: 1, Changed: make(chan struct{})}
	next := v1.SessionRenewed{Token: strings.Repeat("b", 64), ExpiresAt: time.Now().UTC().Add(15 * time.Minute)}
	serverErr := make(chan error, 1)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serverErr <- func() error {
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return err
			}
			defer conn.CloseNow()
			read := func() (v1.Envelope, error) {
				_, raw, err := conn.Read(ctx)
				if err != nil {
					return v1.Envelope{}, err
				}
				return v1.Parse(raw, "node")
			}
			send := func(e v1.Envelope) error {
				raw, err := json.Marshal(e)
				if err != nil {
					return err
				}
				return conn.Write(ctx, websocket.MessageText, raw)
			}
			hello, err := read()
			var h v1.Hello
			if err != nil || hello.Type != "system.hello" || v1.Decode(hello.Payload, &h) != nil || !slices.Contains(h.Capabilities, v1.SessionRenewalCapability) {
				return fmt.Errorf("session renewal capability was not advertised")
			}
			if err := send(v1.Message("system.hello_ack", "node", ID(), v1.HelloAck{ProtocolVersion: v1.Version, HeartbeatSeconds: 30, RealityProbe: true})); err != nil {
				return err
			}
			challenge := v1.SessionRenewalChallenge{Nonce: strings.Repeat("c", 64), ExpiresAt: previous.ExpiresAt.Add(-time.Second).UTC()}
			challengeFrame := v1.Message(v1.SessionRenewalChallengeType, "node", ID(), challenge)
			if err := send(challengeFrame); err != nil {
				return err
			}
			proofFrame, err := read()
			var proof v1.SessionRenewalProof
			if err != nil || proofFrame.Type != v1.SessionRenewalProofType || proofFrame.CorrelationID != challengeFrame.MessageID || v1.Decode(proofFrame.Payload, &proof) != nil {
				return fmt.Errorf("invalid proof envelope")
			}
			sig, err := base64.StdEncoding.DecodeString(proof.Signature)
			if err != nil || !ed25519.Verify(publicKey, challenge.Message("node", "https://"+r.Host, previous.Token), sig) {
				return fmt.Errorf("invalid renewal signature")
			}
			reply := v1.Message(v1.SessionRenewedType, "node", ID(), next)
			reply.CorrelationID = proofFrame.MessageID
			if err := send(reply); err != nil {
				return err
			}
			pastOldRotation := time.NewTimer(time.Until(previous.ExpiresAt.Add(-30*time.Second)) + 100*time.Millisecond)
			defer pastOldRotation.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-pastOldRotation.C:
			}
			probe := v1.Message("engine.reality_probe", "node", ID(), v1.RealityProbeRequest{Target: "example.com:443"})
			probe.SentAt = time.Now().Add(-2 * time.Minute).UTC()
			if err := send(probe); err != nil {
				return err
			}
			answer, err := read()
			if err != nil || answer.Type != "engine.reality_probe_result" || answer.CorrelationID != probe.MessageID {
				return fmt.Errorf("original management connection was not responsive after renewal: %v", err)
			}
			return nil
		}()
	}))
	defer server.Close()
	client := &Client{cfg: config.Local{PanelURL: server.URL}, http: server.Client(), runCtx: ctx, supportsEngines: func() bool { return true }}
	defer client.Close()
	client.sessions.current = previous
	_ = client.connect(ctx, state.Identity{NodeID: "node", PrivateKey: privateKey}, nil)
	if err := <-serverErr; err != nil {
		t.Fatal(err)
	}
	current := client.sessions.current
	if current.Token != next.Token || !current.ExpiresAt.Equal(next.ExpiresAt) || current.Generation != previous.Generation || current.Changed != previous.Changed {
		t.Fatal("credential did not rotate in place")
	}
}
