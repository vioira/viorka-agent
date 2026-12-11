package connection

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/vioira/viorka-agent/internal/state"
	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

func TestDailyTrafficReceiptAndFrame(t *testing.T) {
	b := uploadFixture(t)
	at := b.Fast[0].SampledAt
	d := &v1.TelemetryDailyTraffic{DayStart: at.Truncate(24 * time.Hour), DayEnd: at.Truncate(24 * time.Hour).Add(24 * time.Hour), RXBytes: "12", TXBytes: "34", SampledAt: at, Revision: 7}
	if validDailyAcks(nil, []*v1.TelemetryDailyTraffic{d}, false) {
		t.Fatal("missing durable acknowledgement accepted")
	}
	ack := &v1.TelemetryDailyTrafficAck{DayStart: d.DayStart, Revision: 6}
	if validDailyAcks([]*v1.TelemetryDailyTrafficAck{ack}, []*v1.TelemetryDailyTraffic{d}, false) {
		t.Fatal("wrong revision acknowledged")
	}
	ack.Revision = 7
	if !validDailyAcks([]*v1.TelemetryDailyTrafficAck{ack}, []*v1.TelemetryDailyTraffic{d}, false) {
		t.Fatal("matching acknowledgement rejected")
	}
	correction := *d
	correction.RXBytes = "13"
	ack.Correction = &correction
	if validDailyAcks([]*v1.TelemetryDailyTrafficAck{ack}, []*v1.TelemetryDailyTraffic{d}, false) ||
		!validDailyAcks([]*v1.TelemetryDailyTrafficAck{ack}, []*v1.TelemetryDailyTraffic{d}, true) {
		t.Fatal("correction capability fence")
	}
	correction.TXBytes = "33"
	if validDailyAcks([]*v1.TelemetryDailyTrafficAck{ack}, []*v1.TelemetryDailyTraffic{d}, true) {
		t.Fatal("correction lowered TX")
	}
	correction.TXBytes = "34"
	correction.DayEnd = correction.DayEnd.Add(time.Second)
	if validDailyAcks([]*v1.TelemetryDailyTrafficAck{ack}, []*v1.TelemetryDailyTraffic{d}, true) {
		t.Fatal("correction changed interval")
	}
	var window telemetryWindow
	if err := window.add(b.Fast[0]); err != nil {
		t.Fatal(err)
	}
	flight := window.take()
	flight.daily = []*v1.TelemetryDailyTraffic{d}
	raw, _, err := flight.frame(0, b.NodeID, b.RunID, b.BatchID, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var envelope v1.Envelope
	if err = json.Unmarshal(raw, &envelope); err != nil {
		t.Fatal(err)
	}
	decoded, err := v1.DecodeTelemetryBatch(envelope.Payload, b.NodeID, time.Now(), 60, false)
	if err != nil || len(decoded.DailyTraffic) != 1 || decoded.DailyTraffic[0].RXBytes != "12" {
		t.Fatal(decoded, err)
	}
}

func TestWebSocketSendsLatestDailyWithoutPersistence(t *testing.T) {
	b := uploadFixture(t)
	ledger, err := state.NewTrafficLedger("https://panel.test", b.NodeID)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC().Truncate(24 * time.Hour).Add(-time.Hour)
	observe := func(second int) {
		t.Helper()
		_, err := ledger.Observe(at.Add(time.Duration(second)*time.Second), "11111111-1111-4111-8111-111111111111", strings.Repeat("a", 64), []state.TrafficInterface{{Name: "eth0", Ifindex: 1, RX: uint64(second)}})
		if err != nil {
			t.Fatal(err)
		}
	}
	observe(0)
	observe(1)
	c := &Client{dailyLedger: ledger}
	c.dailyTrafficSupported.Store(true)
	var window telemetryWindow
	if err := window.add(b.Fast[0]); err != nil {
		t.Fatal(err)
	}
	req := telemetryTransmission{send: &telemetrySend{flight: window.take()}}
	observe(2)
	var received bool
	deliver := func(_ context.Context, raw []byte, _ string, _ uint64, _ []*v1.TelemetryDailyTraffic) error {
		var e v1.Envelope
		if err := json.Unmarshal(raw, &e); err != nil {
			return err
		}
		batch, err := v1.DecodeTelemetryBatch(e.Payload, b.NodeID, time.Now(), 60, false)
		if err != nil {
			return err
		}
		received = len(batch.DailyTraffic) == 1 && batch.DailyTraffic[0].RXBytes == "2"
		return nil
	}
	if err := c.telemetryTransport(b.NodeID, b.RunID, func() telemetryFrameDelivery { return deliver })(t.Context(), req); err != nil || !received {
		t.Fatalf("latest WSS daily traffic: received=%v err=%v", received, err)
	}
}
