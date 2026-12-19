package runtime

import (
	"context"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/google/nftables"
	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

func TestManagedPeerSnapshot(t *testing.T) {
	root := t.TempDir()
	proc := filepath.Join(root, "proc")
	for _, dir := range []string{"net", "101/fd", "202/fd"} {
		if err := os.MkdirAll(filepath.Join(proc, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	links := map[string]string{"101/exe": filepath.Join(root, "realm", "realm"), "101/fd/4": "socket:[10]", "101/fd/5": "socket:[11]", "202/exe": "/usr/bin/foreign", "202/fd/2": "socket:[12]"}
	for name, target := range links {
		if err := os.Symlink(target, filepath.Join(proc, name)); err != nil {
			t.Fatal(err)
		}
	}
	// Rows are little endian on both supported Linux targets.
	data := "header\n0: 00000000:1F90 00000000:0000 0A 0 0 0 0 0 10\n1: 0100007F:1F90 076433C6:1234 01 0 0 0 0 0 11\n2: 0100007F:1F90 0200007F:4444 01 0 0 0 0 0 12\n"
	if err := os.WriteFile(filepath.Join(proc, "net/tcp"), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	listeners := []serviceListener{
		{name: "realm", network: "tcp", addr: netip.MustParseAddrPort("0.0.0.0:8080"), enabled: true, sample: &v1.TelemetryEngineServiceActivity{}},
		{name: "realm", network: "udp", addr: netip.MustParseAddrPort("0.0.0.0:8080"), enabled: true, sample: &v1.TelemetryEngineServiceActivity{}},
	}
	if err := collectTCPPeers(context.Background(), proc, root, listeners); err != nil {
		t.Fatal(err)
	}
	tcp := listeners[0].sample
	if tcp.PeerCount == nil || *tcp.PeerCount != 1 || len(tcp.Peers) != 1 || tcp.Peers[0] != "198.51.100.7" || listeners[1].sample.PeerCount != nil {
		t.Fatalf("invalid attribution: %+v", tcp)
	}
}

func TestServiceListenerCacheRefreshesAppliedRevision(t *testing.T) {
	m := NewManaged()
	m.root = t.TempDir()
	if err := os.Mkdir(filepath.Join(m.root, "realm"), 0700); err != nil {
		t.Fatal(err)
	}
	cmd := renderCommand(t, "realm")
	state := managedState{EngineID: "engine-a", Command: cmd, Installed: true}
	if err := m.save(t.Context(), "realm", state); err != nil {
		t.Fatal(err)
	}
	first, err := m.serviceListeners()
	if err != nil || len(first) != 1 || first[0].sample.Revision != state.Command.Revision {
		t.Fatal(first, err)
	}
	first[0].sample.Peers = []string{"192.0.2.5"}
	unchanged, err := m.serviceListeners()
	if err != nil || len(unchanged) != 1 || len(unchanged[0].sample.Peers) != 0 {
		t.Fatal(unchanged, err)
	}
	state.Command.Revision++
	if err := m.save(t.Context(), "realm", state); err != nil {
		t.Fatal(err)
	}
	updated, err := m.serviceListeners()
	if err != nil || len(updated) != 1 || updated[0].sample.Revision != state.Command.Revision {
		t.Fatal(updated, err)
	}
}

// The caller must set up a disposable network namespace and bring loopback up.
// Guard against touching the host netfilter table in ordinary test runs.
func TestServiceCountersInPrivateNetwork(t *testing.T) {
	if os.Getenv("VIORKA_TEST_NETFILTER_NS") != "1" {
		t.Skip("requires an isolated network namespace")
	}
	self, err := os.Readlink("/proc/self/ns/net")
	if err != nil {
		t.Fatal(err)
	}
	host := os.Getenv("VIORKA_PARENT_NET_NS")
	if host == "" || self == host {
		t.Fatal("requires network namespace separate from parent")
	}
	binary, err := os.Executable()
	if err != nil || filepath.Base(binary) != "realm" || filepath.Base(filepath.Dir(binary)) != "realm" {
		t.Fatal("compile the test binary under <tempdir>/realm/realm")
	}
	root := filepath.Dir(filepath.Dir(binary))
	server, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	sample := &v1.TelemetryEngineServiceActivity{EngineID: "eng", ServiceID: "svc", Revision: 1}
	listeners := []serviceListener{{name: "realm", network: "tcp", addr: netip.MustParseAddrPort(server.Addr().String()), enabled: true, sample: sample}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := updateServiceCounters(ctx, listeners); err != nil {
		t.Fatal(err)
	}
	if sample.Bytes == nil || *sample.Bytes != 0 || sample.CounterEpoch == "" {
		t.Fatal("missing counter baseline")
	}
	epoch := sample.CounterEpoch
	conn, err := net.DialTimeout("tcp4", server.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	peer, err := server.Accept()
	if err != nil {
		t.Fatal(err)
	}
	peer.SetDeadline(time.Now().Add(time.Second))
	conn.SetDeadline(time.Now().Add(time.Second))
	for _, direction := range [][2]net.Conn{{conn, peer}, {peer, conn}} {
		if _, err := direction[0].Write([]byte("transfer")); err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadFull(direction[1], make([]byte, 8)); err != nil {
			t.Fatal(err)
		}
	}
	if err := collectTCPPeers(ctx, "/proc", root, listeners); err != nil {
		t.Fatal(err)
	}
	if sample.PeerCount == nil || *sample.PeerCount != 1 || !slices.Equal(sample.Peers, []string{"127.0.0.1"}) {
		t.Fatalf("missing live socket: %+v", sample)
	}
	peer.Close()
	conn.Close()
	if err := readServiceCounters(ctx, listeners); err != nil {
		t.Fatal(err)
	}
	if sample.CounterEpoch != epoch || sample.Bytes == nil || *sample.Bytes <= 15 {
		t.Fatalf("did not count loopback traffic: %+v", sample)
	}
	// Removing just one direction must reset both counters before issuing a
	// new epoch; combining the surviving total would bill old bytes twice.
	nf, err := nftables.New()
	if err != nil {
		t.Fatal(err)
	}
	table := &nftables.Table{Name: serviceTable, Family: nftables.TableFamilyINet}
	nf.FlushChain(&nftables.Chain{Name: "service_input", Table: table})
	if err := nf.Flush(); err != nil {
		t.Fatal(err)
	}
	sample.Bytes, sample.CounterEpoch = nil, ""
	if err := readServiceCounters(ctx, listeners); err != nil || sample.Bytes != nil || sample.CounterEpoch != "" {
		t.Fatalf("read-only sampling created a counter: %+v, %v", sample, err)
	}
	if err := updateServiceCounters(ctx, listeners); err != nil {
		t.Fatal(err)
	}
	if sample.CounterEpoch == epoch || *sample.Bytes != 0 {
		t.Fatal("partial counter reset duplicated traffic")
	}
	epoch = sample.CounterEpoch
	if err := updateServiceCounters(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if err := updateServiceCounters(ctx, listeners); err != nil {
		t.Fatal(err)
	}
	if sample.CounterEpoch == epoch || *sample.Bytes != 0 {
		t.Fatal("counter not recreated")
	}
}
