package connection

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/vioira/viorka-agent/internal/config"
	"github.com/vioira/viorka-agent/internal/state"
	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

// The worker simulates an accepted slow engine operation. Exercise real TLS
// handshakes and attempt fencing without operating the host service manager.
func TestEngineTaskReattachesWithoutDelayingReconnect(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	first := uint64(1)
	d := v1.TaskDispatch{TaskID: "test-task", Operation: "engine.inspect", ResourceKind: "engine", ResourceID: "engine", IdempotencyKey: "test-key", Attempt: &first, DeadlineAt: time.Now().Add(time.Minute).UTC(), Engine: &v1.EngineCommand{Name: "realm", Version: v1.EngineVersion("realm"), Revision: 1, RunIntent: "stopped", Services: []*v1.EngineService{}}}
	data, _ := json.Marshal(d.Engine)
	hash := sha256.Sum256(data)
	d.ConfigSHA256 = hex.EncodeToString(hash[:])
	release := make(chan struct{})
	var attempts atomic.Uint64
	serverErr := make(chan error, 2)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serverErr <- func() error {
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return err
			}
			defer conn.CloseNow()
			read := func() (v1.Envelope, error) {
				_, body, err := conn.Read(ctx)
				if err != nil {
					return v1.Envelope{}, err
				}
				return v1.Parse(body, "node")
			}
			send := func(kind string, payload any) error {
				msg := v1.Message(kind, "node", ID(), payload)
				if kind == "task.dispatch" {
					msg.CorrelationID = d.TaskID
				}
				raw, err := json.Marshal(msg)
				if err != nil {
					return err
				}
				return conn.Write(ctx, websocket.MessageText, raw)
			}
			if e, err := read(); err != nil || e.Type != "system.hello" {
				return fmt.Errorf("hello %s: %v", e.Type, err)
			}
			if err := send("system.hello_ack", v1.HelloAck{ProtocolVersion: v1.Version, HeartbeatSeconds: 30}); err != nil {
				return err
			}
			attempt := attempts.Add(1)
			retry := d
			retry.Attempt = &attempt
			if err := send("task.dispatch", retry); err != nil {
				return err
			}
			check := func(kind, state string) error {
				frame, err := read()
				if err != nil {
					return err
				}
				var reply v1.TaskReply
				if frame.Type != kind || frame.CorrelationID != d.TaskID || v1.Decode(frame.Payload, &reply) != nil || reply.State != state || reply.Attempt != attempt {
					return fmt.Errorf("unexpected %s response: %+v", kind, frame)
				}
				return nil
			}
			if err := check("task.ack", "accepted"); err != nil {
				return err
			}
			if attempt == 1 {
				return nil
			}
			close(release)
			return check("task.result", "succeeded")
		}()
	}))
	defer server.Close()
	client := &Client{cfg: config.Local{PanelURL: server.URL}, http: server.Client(), runCtx: ctx}
	defer client.Close()
	client.sessions.current = sessionCredential{Token: strings.Repeat("a", 64), ExpiresAt: time.Now().Add(15 * time.Minute)}
	client.engineWork = startEngineWork(ctx, d, func(ctx context.Context, d v1.TaskDispatch) (v1.TaskReply, error) {
		select {
		case <-ctx.Done():
			return v1.TaskReply{}, ctx.Err()
		case <-release:
		}
		return v1.TaskReply{TaskID: d.TaskID, ResourceID: d.ResourceID, Attempt: 1, State: "succeeded"}, nil
	})
	changed := d
	changed.ConfigSHA256 = strings.Repeat("0", 64)
	if client.engineWork.matches(changed) {
		t.Fatal("changed dispatch attached to active task")
	}
	for i := 0; i < 2; i++ {
		// No executor is supplied: both attempts must attach to the original.
		_ = client.connect(ctx, state.Identity{NodeID: "node"}, nil)
		select {
		case err := <-serverErr:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		if ctx.Err() != nil {
			t.Fatal("reconnect blocked by previous worker", ctx.Err())
		}
	}
	if client.engineWork != nil {
		t.Fatal("completed task retained")
	}
}
