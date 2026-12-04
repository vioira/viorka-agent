package runtime

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/nftables/expr"
	"github.com/vioira/viorka-agent/internal/config"
	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

// Run only in a disposable network namespace with NET_ADMIN and the pinned
// Realm. The test does not delete or touch any other nftables table.
func TestRealmAdmissionIsolatedNamespace(t *testing.T) {
	exerciseRealmAdmission(t, nil)
}

func TestRealmSessionLimitsIsolatedNamespace(t *testing.T) {
	exerciseRealmAdmission(t, &config.EngineSessionLimits{TCPFlowsPerListener: 1, UDPFlowsPerListener: 1, UDPIdleSeconds: 3})
}

func exerciseRealmAdmission(t *testing.T, limits *config.EngineSessionLimits) {
	t.Helper()
	binary := os.Getenv("VIORKA_TEST_REALM_ADMISSION")
	if binary == "" {
		t.Skip("VIORKA_TEST_REALM_ADMISSION is unset")
	}
	if !SupportsRelayAdmission() {
		t.Fatal("netfilter unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "realm")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := copyEngineBinary(ctx, filepath.Join(dir, "realm"), binary); err != nil {
		t.Fatal(err)
	}
	tcp, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tcp.Close()
	go func() {
		for {
			c, err := tcp.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); io.Copy(c, c) }()
		}
	}()
	udp, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer udp.Close()
	go func() {
		var buf [64]byte
		for {
			n, src, err := udp.ReadFrom(buf[:])
			if err != nil {
				return
			}
			_, _ = udp.WriteTo(buf[:n], src)
		}
	}()
	c := v1.EngineCommand{Name: "realm", Version: v1.EngineMinimumVersion("realm"), Revision: 1, RunIntent: "running"}
	for _, id := range []string{"limited", "other"} {
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := ln.Addr().(*net.TCPAddr).Port
		ln.Close()
		for _, proto := range []string{"", "udp"} {
			dest := tcp.Addr().(*net.TCPAddr).Port
			if proto == "udp" {
				dest = udp.LocalAddr().(*net.UDPAddr).Port
			}
			c.Services = append(c.Services, &v1.EngineService{ID: id + proto, Name: id, Protocol: proto, Enabled: true, ListenHost: "127.0.0.1", ListenPort: uint64(port), TargetHost: "127.0.0.1", TargetPort: uint64(dest), ShortIds: []string{}})
		}
	}
	m := NewManaged()
	m.root = root
	if limits != nil {
		if err = m.save(ctx, "realm", managedState{EngineID: "engine", Command: c, Installed: true, SessionLimits: limits}); err != nil {
			t.Fatal(err)
		}
		if err = storeAdmission(ctx, dir, "engine", c, limits); err != nil {
			t.Fatal(err)
		}
		if err = m.restoreRealmAdmission(ctx); err != nil {
			t.Fatalf("restore limits before starting Realm: %v", err)
		}
	} else if err = setRelayAdmission(ctx, c, false, nil); err != nil {
		t.Fatalf("baseline: %v", err)
	}
	raw, err := m.renderManaged(dir, c, limits)
	if err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(dir, "config.toml")
	if err = atomicEngineFile(cfg, raw, 0600); err != nil {
		t.Fatal(err)
	}
	p := exec.CommandContext(ctx, filepath.Join(dir, "realm"), "-c", cfg)
	if err = p.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { p.Process.Kill(); p.Wait() }()
	dial := func(index int) (net.Conn, error) {
		s := c.Services[index]
		return net.DialTimeout(v1.InboundNetwork(s.Protocol), net.JoinHostPort(s.ListenHost, strconv.FormatUint(s.ListenPort, 10)), 200*time.Millisecond)
	}
	exchange := func(conn net.Conn, n byte) bool {
		conn.SetDeadline(time.Now().Add(350 * time.Millisecond))
		msg := bytes.Repeat([]byte{n}, 8)
		if _, err := conn.Write(msg); err != nil {
			return false
		}
		var got [8]byte
		_, err := io.ReadFull(conn, got[:])
		return err == nil && bytes.Equal(got[:], msg)
	}
	old := make([]net.Conn, 4)
	for i := range old {
		for deadline := time.Now().Add(2 * time.Second); ; {
			con, e := dial(i)
			if e == nil && exchange(con, 1) {
				old[i] = con
				defer con.Close()
				break
			}
			if con != nil {
				con.Close()
			}
			if time.Now().After(deadline) {
				t.Fatalf("initial service %d inaccessible", i)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	if limits != nil {
		if err := setRelayAdmission(ctx, c, true, limits); err != nil {
			t.Fatal(err)
		}
		for i := range old {
			fresh, err := dial(i)
			if err == nil {
				ok := exchange(fresh, 3)
				fresh.Close()
				if ok {
					t.Fatalf("accepted another flow above listener %d's limit", i)
				}
			}
			if !exchange(old[i], 2) {
				t.Fatalf("existing flow on listener %d interrupted", i)
			}
		}
		// The two UDP peer associations each own a separate outbound socket.
		// Observe Realm, not the kernel's independent conntrack hold time.
		socketCount := func() int {
			fdDir := filepath.Join("/proc", strconv.Itoa(p.Process.Pid), "fd")
			entries, err := os.ReadDir(fdDir)
			if err != nil {
				t.Fatal(err)
			}
			n := 0
			for _, entry := range entries {
				link, _ := os.Readlink(filepath.Join(fdDir, entry.Name()))
				if strings.HasPrefix(link, "socket:[") {
					n++
				}
			}
			return n
		}
		active := socketCount()
		for deadline := time.Now().Add(6 * time.Second); ; {
			if count := socketCount(); count <= active-2 {
				if !exchange(old[0], 4) || !exchange(old[2], 4) {
					t.Fatal("UDP expiry also closed the TCP flows")
				}
				t.Log("Realm enforced independent TCP/UDP listener flow ceilings and expired both idle UDP sockets")
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("Realm did not free idle UDP sockets; originally %d, now %d", active, socketCount())
			}
			time.Sleep(40 * time.Millisecond)
		}
	}
	m.units = t.TempDir()
	m.openrc = true
	m.supported = func() bool { return true }
	m.run = func(_ context.Context, path string, args ...string) error {
		if len(args) == 2 && args[1] == "status" {
			return p.Process.Signal(syscall.Signal(0))
		}
		return errors.New("unexpected lifecycle operation")
	}
	if err = atomicEngineFile(m.unitPath("realm"), m.unit("realm", dir), 0755); err != nil {
		t.Fatal(err)
	}
	if err = m.save(ctx, "realm", managedState{EngineID: "engine", Command: c, Installed: true}); err != nil {
		t.Fatal(err)
	}
	c.Revision++
	c.RelayAdmissionOnly = true
	control := func() {
		t.Helper()
		r, err := m.Execute(ctx, "engine", "engine.apply", c)
		if err != nil || r.ErrorCode != "" || r.Status != "running" {
			t.Fatalf("admission change failed %s %v", r.ErrorCode, err)
		}
	}
	c.Services[0].AdmissionBlocked = true
	c.Services[1].AdmissionBlocked = true
	control()
	// Emulate loss of kernel state across a boot, then invoke the same
	// persisted-policy restoration used by the managed service pre-start.
	if err = setRelayAdmission(ctx, v1.EngineCommand{}, false, nil); err != nil {
		t.Fatal(err)
	}
	if err = m.restoreRealmAdmission(ctx); err != nil {
		t.Fatal(err)
	}
	if err = setRelayAdmission(ctx, c, true, nil); err != nil {
		t.Fatal(err)
	}
	for i := range old {
		if !exchange(old[i], 2) {
			t.Fatalf("existing connection %d interrupted", i)
		}
		fresh, e := dial(i)
		ok := e == nil && exchange(fresh, 3)
		if fresh != nil {
			fresh.Close()
		}
		if ok != (i >= 2) {
			t.Fatalf("new connection %d success=%v", i, ok)
		}
	}
	c.Revision++
	c.Services[0].AdmissionBlocked = false
	c.Services[1].AdmissionBlocked = false
	intendedPort := c.Services[0].TargetPort
	c.Services[0].TargetPort++
	refused, e := m.Execute(ctx, "engine", "engine.apply", c)
	if e != nil || refused.ErrorCode == "" {
		t.Fatal("quota job carried a draft port change")
	}
	c.Services[0].TargetPort = intendedPort
	control()
	for i := 0; i < 2; i++ {
		conn, e := dial(i)
		if e != nil || !exchange(conn, 4) {
			t.Fatalf("resumption failed for %d", i)
		}
		conn.Close()
	}
	t.Log("one running Realm process, two TCP and two UDP listeners; established and control flows survived, targeted new flows denied, then resumed")
}

// Keep native/big endian and wildcard matching covered on both Linux targets.
func TestRealmAdmissionGateShape(t *testing.T) {
	c := v1.EngineCommand{RunIntent: "running", Services: []*v1.EngineService{{ID: "r", Enabled: true, ListenHost: "::", ListenPort: 8100, AdmissionBlocked: true}}}
	a := relayAdmissionRules(c, nil)
	if len(a) != 2 || a[1].key != "tcp/[::]:8100" {
		t.Fatal("admission rule missing")
	}
	a = relayAdmissionRules(c, &config.EngineSessionLimits{TCPFlowsPerListener: 4, UDPFlowsPerListener: 2})
	if len(a) != 4 || a[2].key != "tracked/tcp/[::]:8100" || a[3].key != "limit/tcp/[::]:8100" {
		t.Fatal("flow-limit or untracked guard missing")
	}
	expressions := a[3].exprs
	limiter, ok := expressions[len(expressions)-2].(*expr.Connlimit)
	if !ok || limiter.Count != 4 || limiter.Flags != expr.NFT_CONNLIMIT_F_INV {
		t.Fatal("expected ct count over limit before drop")
	}
}
