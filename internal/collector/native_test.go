//go:build darwin || freebsd || windows

package collector

import (
	"context"
	"encoding/json"
	"net"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/vioira/viorka-agent/internal/config"
	"github.com/vioira/viorka-agent/internal/state"
	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

func TestNativeTelemetry(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	store, err := state.Open(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ledger, err := state.OpenTrafficLedger(store, "https://panel.test", "native")
	if err != nil {
		t.Fatal(err)
	}
	fast, err := NewTelemetryFast(config.NetworkFilter{})
	if err != nil {
		t.Fatal(err)
	}
	fast.SetTrafficLedger(ledger)
	first, n, err := fast.Sample(ctx, time.Now())
	if err != nil || first.CPUPercent != nil || !validBootID(n.BootID) {
		t.Fatalf("first sample: %+v %v", first, err)
	}
	// XNU may serve cached host_statistics within a short interval.
	time.Sleep(1200 * time.Millisecond)
	at := time.Now()
	f, next, err := fast.Sample(ctx, at)
	if err != nil {
		t.Fatal(err)
	}
	full, err := NewTelemetryFull().Sample(ctx, at)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%s: fast errors %v, full errors %v, interfaces %d", full.OSName, f.Errors, full.Errors, len(f.Interfaces))
	if f.CPUPercent == nil || f.RamTotal == nil || f.UptimeSeconds == nil || len(f.Interfaces) == 0 || f.Traffic == nil || n.BootID != next.BootID || f.Interfaces[0].RXBytesPerSecond == nil || full.OSID != runtime.GOOS || full.DiskTotal == nil || full.Processes == nil || runtime.GOOS != "windows" && full.Load1 == nil {
		t.Fatalf("missing native counters: %+v %+v", f, full)
	}
	raw, err := json.Marshal(v1.TelemetryBatch{NodeID: "native", RunID: "11111111-1111-4111-8111-111111111111", BatchID: "batch", Fast: []*v1.TelemetryFast{f}, Full: []*v1.TelemetryFull{full}, PublicIp: []*v1.TelemetryPublicIP{}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v1.DecodeTelemetryBatch(raw, "native", at, 60, true); err != nil {
		t.Fatal(err, string(raw))
	}
	if err := ledger.Save(ctx, at, true); err != nil {
		t.Fatal(err)
	}
	if _, err := state.OpenTrafficLedger(store, "https://panel.test", "native"); err != nil {
		t.Fatal(err)
	}
}

func TestNativeLoopbackCounters(t *testing.T) {
	devices, err := hostInterfaces()
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(devices, func(d net.Interface) bool { return d.Flags&net.FlagLoopback != 0 })
	if i < 0 {
		t.Fatal("loopback missing")
	}
	name := devices[i].Name
	netSample, err := NewTelemetryNetwork(config.NetworkFilter{})
	if err != nil {
		t.Fatal(err)
	}
	netSample.selected = name
	a, err := netSample.Sample(t.Context(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err = conn.SetDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	var data [1024]byte
	if _, err = conn.WriteTo(data[:], conn.LocalAddr()); err != nil {
		t.Fatal(err)
	}
	if _, err = conn.Read(data[:]); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	b, err := netSample.Sample(t.Context(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Interfaces) != 1 || b.Interfaces[0].Name != name || b.Interfaces[0].TXBytesPerSecond == nil || runtime.GOOS != "windows" && (b.Interfaces[0].RXBytes <= a.Interfaces[0].RXBytes || b.Interfaces[0].TXBytes <= a.Interfaces[0].TXBytes) {
		t.Fatal("loopback traffic not observed")
	}
}
