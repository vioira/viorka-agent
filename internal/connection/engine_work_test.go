package connection

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/vioira/viorka-agent/internal/config"
	"github.com/vioira/viorka-agent/internal/executor"
	"github.com/vioira/viorka-agent/internal/state"
	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

func inspectEngineTask() v1.TaskDispatch {
	first := uint64(1)
	d := v1.TaskDispatch{TaskID: "test-task", Operation: "engine.inspect", ResourceKind: "engine", ResourceID: "engine", IdempotencyKey: "test-key", Attempt: &first, DeadlineAt: time.Now().Add(time.Minute).UTC(), Engine: &v1.EngineCommand{Name: "realm", Version: v1.EngineMinimumVersion("realm"), Revision: 1, RunIntent: "stopped", Services: []*v1.EngineService{}}}
	data, _ := json.Marshal(d.Engine)
	hash := sha256.Sum256(data)
	d.ConfigSHA256 = hex.EncodeToString(hash[:])
	return d
}

// The worker simulates an accepted slow engine operation. Exercise real TLS
// handshakes and attempt fencing without operating the host service manager.
func TestEngineTaskReattachesWithoutDelayingReconnect(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	d := inspectEngineTask()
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
			var hello v1.Hello
			if e, err := read(); err != nil || e.Type != "system.hello" || v1.Decode(e.Payload, &hello) != nil {
				return fmt.Errorf("hello %s: %v", e.Type, err)
			}
			if !slices.Contains(hello.Capabilities, v1.EngineOutboundIPModeCapability) {
				return fmt.Errorf("missing outbound IP mode capability")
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
	client := &Client{cfg: config.Local{PanelURL: server.URL}, http: server.Client(), runCtx: ctx, supportsEngines: func() bool { return true }}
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

func TestCalibrationWaitKeepsControlResponsive(t *testing.T) {
	t.Run("legacy", func(t *testing.T) { testCalibrationWait(t, false, "traffic_unavailable") })
	t.Run("negotiated", func(t *testing.T) { testCalibrationWait(t, true, "traffic_calibration_limit") })
}

func testCalibrationWait(t *testing.T, detailed bool, limitCode string) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	store, err := state.Open(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	exec, err := executor.New(store, "node")
	if err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}), make(chan struct{})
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
			if e, err := read(); err != nil || e.Type != "system.hello" {
				return fmt.Errorf("read hello %s: %v", e.Type, err)
			}
			if err := send(v1.Message("system.hello_ack", "node", ID(), v1.HelloAck{ProtocolVersion: v1.Version, HeartbeatSeconds: 30, RealityProbe: true, CalibrationErrors: detailed})); err != nil {
				return err
			}
			attempt := uint64(1)
			now := time.Now().UTC()
			d := v1.TaskDispatch{TaskID: "calibration", Operation: "traffic.calibrate", ResourceKind: "node", ResourceID: "node", IdempotencyKey: "calibrate-once", Attempt: &attempt, DeadlineAt: now.Add(time.Minute), TrafficCalibration: &v1.TrafficCalibration{PeriodStart: now.Add(-time.Hour), RXBytes: "10", TXBytes: "20"}}
			message := v1.Message("task.dispatch", "node", ID(), d)
			message.CorrelationID = d.TaskID
			if err := send(message); err != nil {
				return err
			}
			select {
			case <-started:
			case <-ctx.Done():
				return ctx.Err()
			}
			// An expired request gives a response without a network dial. It must
			// be handled while the older calibration awaits its durable result.
			probe := v1.Message("engine.reality_probe", "node", ID(), v1.RealityProbeRequest{Target: "example.com:443"})
			probe.SentAt = now.Add(-2 * time.Minute)
			if err := send(probe); err != nil {
				return err
			}
			frame, err := read()
			var probeReply v1.RealityProbeResult
			if err != nil || frame.Type != "engine.reality_probe_result" || frame.CorrelationID != probe.MessageID || v1.Decode(frame.Payload, &probeReply) != nil || probeReply.Failure != "timeout" {
				return fmt.Errorf("unexpected control reply before calibration completed: %+v %v", frame, err)
			}
			close(release)
			check := func(result, code string) error {
				for _, want := range []struct{ kind, state, code string }{{"task.ack", "accepted", ""}, {"task.result", result, code}} {
					frame, err := read()
					var reply v1.TaskReply
					if err != nil || frame.Type != want.kind || frame.CorrelationID != d.TaskID || v1.Decode(frame.Payload, &reply) != nil ||
						reply.TaskID != d.TaskID || reply.State != want.state || reply.ErrorCode != want.code || reply.Attempt != attempt {
						return fmt.Errorf("invalid %s response: %+v %v", want.kind, frame, err)
					}
				}
				return nil
			}
			if err := check("succeeded", ""); err != nil {
				return err
			}
			// A definitive refusal and its retry both finish on this same socket.
			d.TaskID, d.IdempotencyKey = "over-limit", "calibrate-over-limit"
			for ; attempt <= 2; attempt++ {
				frame := v1.Message("task.dispatch", "node", ID(), d)
				frame.CorrelationID = d.TaskID
				if err := send(frame); err != nil {
					return err
				}
				if err := check("failed", limitCode); err != nil {
					return err
				}
			}
			return nil
		}()
	}))
	defer server.Close()
	client := &Client{cfg: config.Local{PanelURL: server.URL}, http: server.Client(), runCtx: ctx, supportsEngines: func() bool { return true }}
	defer client.Close()
	client.sessions.current = sessionCredential{Token: strings.Repeat("a", 64), ExpiresAt: time.Now().Add(15 * time.Minute)}
	client.trafficCalibrate = func(ctx context.Context, key string, change v1.TrafficCalibration, _ time.Time) (*v1.TrafficCalibration, error) {
		if key == "calibrate-over-limit" {
			return nil, state.ErrCalibrationLimit
		}
		close(started)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-release:
			return &v1.TrafficCalibration{PeriodStart: change.PeriodStart, RXBytes: "0", TXBytes: "0"}, nil
		}
	}
	_ = client.connect(ctx, state.Identity{NodeID: "node"}, exec)
	if err := <-serverErr; err != nil {
		t.Fatal(err)
	}
	if client.engineWork != nil {
		t.Fatal("completed calibration retained")
	}
}
