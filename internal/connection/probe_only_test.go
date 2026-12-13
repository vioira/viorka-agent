package connection

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/vioira/viorka-agent/internal/config"
	"github.com/vioira/viorka-agent/internal/executor"
	"github.com/vioira/viorka-agent/internal/state"
	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

func TestUnsupportedManagerForcesProbeBeforeRegistration(t *testing.T) {
	cfg := config.Local{PanelURL: "https://panel.test", NodeName: "router", StateDir: t.TempDir()}
	for _, supported := range []bool{false, true} {
		c, err := newClient(cfg, nil, func() bool { return supported })
		if err != nil {
			t.Fatal(err)
		}
		c.Close()
		if c.cfg.ProbeOnly == supported || !supported && (c.probeBudget == nil || c.probeBudget.Limit() != 2 || c.cfg.TelemetryBufferBytes != 256<<10) {
			t.Fatalf("incorrect mode for supported=%t", supported)
		}
	}
	cfg.Engine = "xray"
	if _, err := newClient(cfg, nil, func() bool { return false }); err == nil {
		t.Fatal("accepted an explicit engine without a supported manager")
	}
}

func TestProbeOnlyResourceLimits(t *testing.T) {
	cfg := config.Local{PanelURL: "https://panel.test", NodeName: "router", StateDir: t.TempDir(), ProbeOnly: true}
	for _, limit := range []int{0, 512 << 10, 1 << 20} {
		cfg.TelemetryBufferBytes = limit
		client, err := New(cfg, nil)
		if err != nil {
			t.Fatal(err)
		}
		client.Close()
		if client.probeBudget == nil || client.probeBudget.Limit() != 2 {
			t.Fatal("expected two shared outbound probe slots")
		}
		if got := client.cfg.TelemetryBufferBytes; got != max(256<<10, limit) {
			t.Fatalf("buffer size %d with configured limit %d", got, limit)
		}
	}
}

func TestProbeOnlySession(t *testing.T) {
	dispatch := func(d v1.TaskDispatch) v1.Envelope {
		e := v1.Message("task.dispatch", "node", ID(), d)
		e.CorrelationID = d.TaskID
		return e
	}
	ready := func(user bool) v1.Envelope {
		settings := v1.DefaultTelemetrySettings()
		return v1.Message("node.telemetry.ready", "node", ID(), v1.TelemetryReady{
			SessionGeneration: "generation", Settings: &settings, WebsocketOnly: true,
			UserTraffic: user, ServiceActivity: !user,
		})
	}
	for _, tc := range []struct {
		name, reason string
		ack          v1.HelloAck
		frame        v1.Envelope
		unsupported  bool
	}{
		{name: "engine dispatch", reason: "engine_unavailable", frame: dispatch(inspectEngineTask())},
		{name: "unsupported host", reason: "engine_unavailable", frame: dispatch(inspectEngineTask()), unsupported: true},
		{name: "lost manager", reason: "unexpected_reality_probe_capability", ack: v1.HelloAck{RealityProbe: true}, unsupported: true},
		{name: "endpoint backup", reason: "engine_unavailable", frame: v1.Message("engine.endpoints", "node", ID(), v1.EngineEndpointBackup{Name: "realm"})},
		{name: "reality negotiation", reason: "unexpected_reality_probe_capability", ack: v1.HelloAck{RealityProbe: true}},
		{name: "reality request", reason: "invalid_request", frame: v1.Message("engine.reality_probe", "node", ID(), v1.RealityProbeRequest{Target: "example.com:443"})},
		{name: "certificate negotiation", reason: "unexpected_certificate_capability", ack: v1.HelloAck{CertificateManagement: true}},
		{name: "user traffic", reason: "invalid_control", frame: ready(true)},
		{name: "service activity", reason: "invalid_control", frame: ready(false)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			dir := filepath.Join(t.TempDir(), "state")
			store, err := state.Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			exec, err := executor.New(store, "node")
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(done)
				conn, err := websocket.Accept(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.CloseNow()
				var e v1.Envelope
				var hello v1.Hello
				if err := wsjson.Read(ctx, conn, &e); err != nil || e.Type != "system.hello" || v1.Decode(e.Payload, &hello) != nil {
					t.Error("invalid hello", err)
					return
				}
				for _, capability := range hello.Capabilities {
					if runtime.GOOS != "linux" && (capability == v1.AgentUpdateCapability || capability == v1.UpdateDeliveryCapability || capability == v1.ResourceCapability) {
						t.Errorf("unsupported native capability %q", capability)
					}
					if strings.HasPrefix(capability, "engine.") {
						t.Errorf("unexpected engine capability %q", capability)
					}
				}
				for _, capability := range []string{"node.inspect", "node.inventory.v1", "node.cpu_cores.v1", v1.TelemetryCapability, v1.TrafficCapability, v1.TCPProbeCapability, v1.TCPProbeConcurrencyCapability, v1.ICMPProbeCapability} {
					if !slices.Contains(hello.Capabilities, capability) {
						t.Errorf("missing node capability %q", capability)
					}
				}
				ack := tc.ack
				ack.ProtocolVersion, ack.HeartbeatSeconds = v1.Version, 30
				if err := wsjson.Write(ctx, conn, v1.Message("system.hello_ack", "node", ID(), ack)); err != nil {
					t.Error(err)
					return
				}
				if tc.frame.Type != "" {
					if err := wsjson.Write(ctx, conn, tc.frame); err != nil {
						t.Error(err)
						return
					}
				}
				if _, _, err := conn.Read(ctx); err == nil {
					t.Error("unnegotiated engine operation received a response")
				}
			}))
			defer server.Close()
			c := &Client{
				cfg:  config.Local{PanelURL: server.URL, ProbeOnly: !tc.unsupported},
				http: server.Client(), store: store, telemetryEnabled: true,
				supportsEngines: func() bool {
					if !tc.unsupported {
						t.Error("probe-only mode queried engine support")
					}
					return !tc.unsupported
				},
			}
			defer c.Close()
			c.sessions.current = sessionCredential{Token: strings.Repeat("a", 64), ExpiresAt: time.Now().Add(15 * time.Minute)}
			err = c.connect(ctx, state.Identity{NodeID: "node"}, exec)
			var failure *connectionFailure
			if !errors.As(err, &failure) || failure.reason != tc.reason {
				t.Fatalf("want %q, got %v", tc.reason, err)
			}
			<-done
			if _, err := os.Stat(filepath.Join(dir, "engine-tasks.json")); !os.IsNotExist(err) {
				t.Fatalf("unexpected engine journal: %v", err)
			}
		})
	}
}
