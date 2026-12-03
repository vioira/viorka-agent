package connection

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

func TestTCPProbeTransportNegotiation(t *testing.T) {
	fixture := uploadFixture(t)
	median := 12.0
	full := fixture.Full[0]
	full.TcpProbes = &v1.TelemetryTCPProbeBatch{SampledAt: full.SampledAt, Targets: []*v1.TelemetryTCPProbe{{Target: "example.com:443", Ping: median, Loss: 0}}}
	var window telemetryWindow
	if err := window.add(full); err != nil {
		t.Fatal(err)
	}
	flight := window.take()
	defer window.release(flight)
	client := &Client{}
	for _, enabled := range []bool{true, false} {
		client.tcpProbeSupported.Store(enabled)
		called := false
		transport := client.telemetryTransport(fixture.NodeID, fixture.RunID, func() telemetryFrameDelivery {
			return func(_ context.Context, raw []byte, _ string, _ uint64, _ []*v1.TelemetryDailyTraffic) error {
				called = true
				if bytes.Contains(raw, []byte("tcp_probes")) != enabled {
					t.Errorf("extension negotiation %t: %s", enabled, raw)
				}
				return nil
			}
		})
		err := transport(context.Background(), telemetryTransmission{send: &telemetrySend{flight: flight}, credential: sessionCredential{Changed: make(chan struct{}), ExpiresAt: time.Now().Add(time.Hour)}})
		var failure *telemetryUploadError
		if enabled && (err != nil || !called) || !enabled && (called || !errors.As(err, &failure) || failure.Code != "network_error") {
			t.Fatalf("transport negotiated=%t: %v called=%t", enabled, err, called)
		}
	}
	if !bytes.Contains(flight.samples[0].raw, []byte("tcp_probes")) {
		t.Fatal("downgrade mutated owned window")
	}
}
