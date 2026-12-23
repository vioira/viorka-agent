package connection

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

func TestPublicIPDiagnostics(t *testing.T) {
	s, at := scheduleFixture(t, v1.DefaultTelemetrySettings())
	onlyV4 := &v1.TelemetryPublicIP{Ipv4: "8.8.8.8", Errors: []string{"ipv6_unavailable"}}
	var d telemetryLogState
	for _, tc := range []struct {
		name   string
		ip     *v1.TelemetryPublicIP
		err    error
		failed bool
	}{
		{"no addresses", &v1.TelemetryPublicIP{Errors: []string{"ipv4_unavailable", "ipv6_unavailable"}}, nil, true},
		{"IPv4", onlyV4, nil, false},
		{"IPv6", &v1.TelemetryPublicIP{Ipv6: "2606:4700:4700::1111", Errors: []string{"ipv4_unavailable"}}, nil, false},
		{"collection error", onlyV4, context.DeadlineExceeded, true},
		{"dual stack", &v1.TelemetryPublicIP{Ipv4: "8.8.8.8", Ipv6: "2606:4700:4700::1111"}, nil, false},
	} {
		d.collection(telemetryWorkResult{kind: 2, value: tc.ip}, tc.err, at)
		got := d.snapshot(s).report(at)
		if got.IpError != tc.failed || got.IpAt == nil || *got.IpAt != uint64(at.Unix()) {
			t.Errorf("%s: ip_error=%v ip_at=%v", tc.name, got.IpError, got.IpAt)
		}
		at = at.Add(10 * time.Minute)
	}
	if len(onlyV4.Errors) != 1 || onlyV4.Errors[0] != "ipv6_unavailable" {
		t.Fatal("missing IPv6 observation was lost")
	}
}

func TestTelemetryOperationalLogBoundAndRedaction(t *testing.T) {
	at := time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)
	cadence, err := newTelemetryCadence(v1.DefaultTelemetrySettings(), at)
	if err != nil {
		t.Fatal(err)
	}
	retry, err := newTelemetryRetry(60, 1)
	if err != nil {
		t.Fatal(err)
	}
	s := &telemetrySchedule{cadence: cadence, retry: retry, lease: newTelemetryLease("secret-generation")}
	s.lease.current.Enabled = true
	s.lease.expires = at.Add(90 * time.Second)
	s.window.droppedLimit = 3
	s.window.droppedExpired = 5
	s.window.pending.push(telemetrySample{raw: []byte("secret-payload")}, telemetryBufferSamples)
	s.active = &telemetrySend{flight: &telemetryFlight{samples: []telemetrySample{{raw: []byte("secret-flight")}}}}
	retry.degraded = true
	retry.refusals = 4
	retry.refusedUntil = at.Add(3 * time.Minute)
	s.window.retried = 2
	d := telemetryLogState{send: at, lastError: "network_error"}
	d.collection(telemetryWorkResult{kind: 0, value: &v1.TelemetryFast{Errors: []string{"secret-sample-error"}}}, nil, at)
	d.collection(telemetryWorkResult{kind: 3}, errors.New("secret-token /private/path"), at)
	var output bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&output, nil))
	for i := 0; i < 600; i++ {
		d.record(context.Background(), logger, s, at.Add(time.Duration(i)*100*time.Millisecond))
	}
	lines := strings.Split(strings.TrimSpace(output.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("unbounded diagnostics: %d", len(lines))
	}
	if strings.Contains(output.String(), "secret") || strings.Contains(output.String(), "/private") {
		t.Fatal("raw state leaked")
	}
	var record map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &record); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]any{
		"mode": "degraded", "collection_seconds": float64(30), "http_report_seconds": float64(60),
		"wss_report_seconds": float64(2), "lease_remaining_seconds": float64(90),
		"base_wait_seconds": float64(180), "refusals": float64(4), "pending_samples": float64(1),
		"pending_sample_bytes": float64(15), "inflight_samples": float64(1), "inflight_sample_bytes": float64(14),
		"dropped_limit": float64(3), "dropped_expired": float64(5), "retry_samples": float64(2),
		"fast_error": true, "traffic_save_error": true, "last_fast_completed": at.Format(time.RFC3339),
	} {
		if record[key] != want {
			t.Errorf("%s=%v want=%v", key, record[key], want)
		}
	}
	d.collection(telemetryWorkResult{kind: 0, value: &v1.TelemetryFast{}}, nil, at.Add(time.Minute))
	d.collection(telemetryWorkResult{kind: 3}, nil, at.Add(time.Minute))
	d.record(context.Background(), logger, s, at.Add(time.Minute))
	lines = strings.Split(strings.TrimSpace(output.String()), "\n")
	if len(lines) != 2 {
		t.Fatal("next bounded record missing")
	}
	if err := json.Unmarshal([]byte(lines[1]), &record); err != nil {
		t.Fatal(err)
	}
	if record["fast_error"] != false || record["traffic_save_error"] != false {
		t.Fatal("recovery not visible")
	}
}

func TestTelemetryCapacityWarning(t *testing.T) {
	cfg := v1.DefaultTelemetrySettings()
	cfg.CollectionSeconds, cfg.HttpReportSeconds = 1, 180
	s, at := scheduleFixture(t, cfg)
	s.window.maxBytes = 256 << 10
	s.window.latest[0] = &telemetrySample{raw: make([]byte, 2047)}
	var output bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelWarn}))
	var d telemetryLogState
	d.record(t.Context(), logger, s, at)
	d.record(t.Context(), logger, s, at.Add(time.Minute))
	var record map[string]any
	if err := json.Unmarshal(output.Bytes(), &record); err != nil {
		t.Fatal("expected exactly one warning for persistent pressure", err)
	}
	if record["estimated_report_bytes"] != float64(180*2048) || record["report_budget_bytes"] != float64(256<<10) {
		t.Fatal("invalid capacity estimate", record)
	}
}

func TestHeartbeatDiagnosticsDuringBackoff(t *testing.T) {
	s, at := scheduleFixture(t, v1.DefaultTelemetrySettings())
	s.retry.degraded = true
	s.retry.refusals = 3
	s.retry.refusedUntil = at.Add(2 * time.Minute)
	s.window.pending.push(telemetrySample{at: at.Add(-time.Second), raw: []byte("secret-sample")}, telemetryBufferSamples)
	d := telemetryLogState{lastError: "overloaded"}
	d.collection(telemetryWorkResult{kind: 3}, errors.New("secret-ledger"), at)
	snapshot := d.snapshot(s)
	s.window.pending.pop()
	d.collection(telemetryWorkResult{kind: 3}, nil, at.Add(time.Minute))
	report := snapshot.report(at.Add(30 * time.Second))
	if report.Mode != "degraded" || report.Refusals != 3 || report.BaseWaitSeconds != 90 || report.PendingSamples != 1 || report.OldestPendingSeconds != 31 || !report.TrafficSaveError || report.TrafficSaveAt != nil || report.FastAt != nil {
		t.Fatalf("inconsistent report: %+v", report)
	}
	data, err := json.Marshal(v1.Heartbeat{Diagnostics: report})
	if err != nil || len(data) > 2048 || bytes.Contains(data, []byte("secret")) || v1.ValidateTelemetryJSON(data, "Heartbeat", false) != nil {
		t.Fatalf("invalid diagnostics %v %s", err, data)
	}
	if d.snapshot(s).report(at).TrafficSaveError {
		t.Fatal("recovery missing")
	}
}
