package runtime

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/nftables"
	"golang.org/x/sys/unix"
)

// Run only in a disposable Docker network namespace, never on the host.
func quotaTestNamespace(t *testing.T) {
	t.Helper()
	if os.Getenv("VIORKA_TEST_SINGBOX_ADMISSION") != "1" {
		t.Skip("needs isolated Linux network namespace")
	}
	if _, err := os.Stat("/.dockerenv"); err != nil {
		t.Fatal(err)
	}
	ifs, err := net.Interfaces()
	if err != nil || len(ifs) != 1 || ifs[0].Name != "lo" {
		t.Fatal("expected --network=none")
	}
	if !SupportsSingboxAdmission() {
		t.Fatal("needs NET_ADMIN")
	}
	conn, err := admissionConn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseLasting()
	if _, err = conn.ListTableOfFamily(quotaTable, nftables.TableFamilyINet); err == nil {
		t.Fatal("quota table must not exist")
	}
	t.Cleanup(func() {
		conn, err := admissionConn(context.Background())
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.CloseLasting()
		table, err := conn.ListTableOfFamily(quotaTable, nftables.TableFamilyINet)
		if err == nil {
			conn.DelTable(table)
			if err := conn.Flush(); err != nil {
				t.Error(err)
			}
		}
	})
}

func quotaEcho(t *testing.T, addr string) netip.AddrPort {
	t.Helper()
	l, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); io.Copy(c, c) }()
		}
	}()
	return l.Addr().(*net.TCPAddr).AddrPort()
}

func quotaDial(addr netip.AddrPort, mark uint32) (net.Conn, error) {
	d := net.Dialer{Timeout: time.Second}
	if mark != 0 {
		d.Control = func(_, _ string, c syscall.RawConn) error {
			var e error
			if err := c.Control(func(fd uintptr) { e = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_MARK, int(mark)) }); err != nil {
				return err
			}
			return e
		}
	}
	return d.Dial("tcp", addr.String())
}

func quotaPing(c net.Conn) bool {
	c.SetDeadline(time.Now().Add(time.Second))
	if _, err := c.Write([]byte{42}); err != nil {
		return false
	}
	var b [1]byte
	_, err := io.ReadFull(c, b[:])
	return err == nil && b[0] == 42
}

func TestSingboxAdmissionKernel(t *testing.T) {
	quotaTestNamespace(t)
	a, b, ipv6 := quotaEcho(t, "127.0.0.1:0"), quotaEcho(t, "127.0.0.1:0"), quotaEcho(t, "[::1]:0")
	check := func(addr netip.AddrPort, mark uint32, ok bool) net.Conn {
		t.Helper()
		c, err := quotaDial(addr, mark)
		if c != nil {
			t.Cleanup(func() { c.Close() })
		}
		if (err == nil && quotaPing(c)) != ok {
			t.Fatalf("traffic %v %#x expected %v, err %v", addr, mark, ok, err)
		}
		return c
	}
	p := singboxQuotaPlan{Stamps: []uint32{0xff0000}}
	apply := func(plan singboxQuotaPlan) {
		t.Helper()
		if err := setSingboxQuota(t.Context(), plan, false); err != nil {
			t.Fatal(err)
		}
		if err := setSingboxQuota(t.Context(), plan, true); err != nil {
			t.Fatal(err)
		}
	}
	apply(p)
	oldA, oldB, oldMarked := check(a, 0, true), check(b, 0x234500, true), check(b, 0xff0000, true)
	deny := p
	deny.TCP = []netip.AddrPort{netip.AddrPortFrom(netip.IPv4Unspecified(), a.Port()), ipv6}
	deny.Marks = []uint32{0xff0000}
	for i := 1; i <= 256; i++ {
		deny.Marks = append(deny.Marks, uint32(i)<<8)
	}
	if setSingboxQuota(t.Context(), deny, true) == nil {
		t.Fatal("drift was ignored")
	}
	apply(deny)
	if quotaPing(oldA) || quotaPing(oldMarked) || !quotaPing(oldB) {
		t.Fatal("established flow isolation failed")
	}
	check(a, 0, false)
	check(ipv6, 0, false)
	check(b, 0x100, false)
	check(b, 0x10000, false)
	check(b, 0x234500, true)
	apply(p)
	check(a, 0, true)
	check(ipv6, 0, true)
	check(b, 0x100, true)
	if !quotaPing(oldB) {
		t.Fatal("unrelated connection failed on release")
	}
}

func TestSingboxAdmissionIdleConnections(t *testing.T) {
	quotaTestNamespace(t)
	a, b := quotaEcho(t, "[::1]:0"), quotaEcho(t, "127.0.0.1:0")
	dial := func(addr netip.AddrPort, mark uint32) net.Conn {
		c, err := quotaDial(addr, mark)
		if err != nil || !quotaPing(c) {
			t.Fatalf("dial: %v", err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	target, shared, other := dial(a, 0), dial(b, 0x4500), dial(b, 0x4600)
	stat, err := os.ReadFile("/proc/self/stat")
	if err != nil {
		t.Fatal(err)
	}
	id := strconv.Itoa(os.Getpid()) + ":" + strings.Fields(string(stat)[strings.LastIndexByte(string(stat), ')')+1:])[19]
	p := singboxQuotaPlan{TCP: []netip.AddrPort{a}, Marks: []uint32{0x4500}}
	if err := closeQuotaSockets(t.Context(), "/proc", id+"0", p); err == nil {
		t.Fatal("accepted stale process identity")
	}
	if err := closeQuotaSockets(t.Context(), "/proc", id, p); err != nil {
		t.Fatal(err)
	}
	if quotaPing(target) || quotaPing(shared) || !quotaPing(other) {
		t.Fatal("idle socket ownership or mark mismatch")
	}
	dial(a, 0)
	dial(b, 0x4500)
}

func TestSingboxAdmissionQUICIdentity(t *testing.T) {
	const id = "c51c6289-08c2-4cfa-82a8-ab3e8a9919a5"
	const line = id + "\ttuic/eu\tdirect/sb-shared-00004500-direct\talice\tudp\n"
	second := strings.ReplaceAll(strings.ReplaceAll(line, "4500", "4600"), "alice", "bob")
	second = "a" + second[1:]
	targets := map[quotaFlowKey]uint32{{"eu", "alice"}: 0x4500}
	ids, err := quotaFlowIDs(line+second, targets)
	if err != nil || len(ids) != 1 || ids[0] != id {
		t.Fatal("incorrect subflow filter")
	}
	for _, bad := range []string{
		strings.ReplaceAll(line, "eu", "asia"), strings.ReplaceAll(line, "alice", "bob"), strings.ReplaceAll(line, "4500", "4600"),
		strings.ReplaceAll(line, id, "--all"), strings.ReplaceAll(line, "udp", "unknown"), line + line,
	} {
		if _, err := quotaFlowIDs(bad, targets); err == nil {
			t.Fatal("ambiguous or malformed QUIC identity accepted")
		}
	}
}
func TestSingboxAdmissionQUICBoundedDrain(t *testing.T) {
	var list strings.Builder
	for n := 0; n < 513; n++ {
		fmt.Fprintf(&list, "%08x-08c2-4cfa-82a8-ab3e8a9919a5\ttuic/eu\tdirect/sb-shared-00004500-direct\talice\tudp\n", n)
	}
	targets := map[quotaFlowKey]uint32{{"eu", "alice"}: 0x4500}
	if ids, err := quotaFlowIDs(list.String(), targets); err != nil || len(ids) != 256 {
		t.Fatal("large listing did not return a bounded batch", err)
	}
	if _, err := quotaFlowIDs(list.String()+"ambiguous\n", targets); err == nil {
		t.Fatal("accepted a truncated response")
	}
}

func TestSingboxAdmissionForeignTable(t *testing.T) {
	quotaTestNamespace(t)
	ctx := t.Context()
	p := singboxQuotaPlan{TCP: []netip.AddrPort{netip.MustParseAddrPort("127.0.0.1:9797")}}
	if !quotaProtectionMissing(ctx, p) {
		t.Fatal("missing table not detected")
	}
	conn, err := admissionConn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseLasting()
	table := conn.CreateTable(&nftables.Table{Name: quotaTable, Family: nftables.TableFamilyINet})
	conn.AddChain(&nftables.Chain{Name: "foreign_chain", Table: table})
	if err = conn.Flush(); err != nil {
		t.Fatal(err)
	}
	if quotaProtectionMissing(ctx, p) || setSingboxQuota(ctx, p, false) == nil {
		t.Fatal("foreign table accepted")
	}
	if _, err = conn.ListChain(table, "foreign_chain"); err != nil {
		t.Fatal("foreign table changed")
	}
}

func TestSingboxAdmissionAddressIsolation(t *testing.T) {
	quotaTestNamespace(t)
	a := quotaEcho(t, "127.0.0.1:0")
	samePort := quotaEcho(t, fmt.Sprintf("127.0.0.2:%d", a.Port()))
	dual := quotaEcho(t, "[::]:0")
	v4 := netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), dual.Port())
	v6 := netip.AddrPortFrom(netip.IPv6Loopback(), dual.Port())
	dial := func(addr netip.AddrPort, ok bool) net.Conn {
		t.Helper()
		c, err := quotaDial(addr, 0)
		if c != nil {
			t.Cleanup(func() { c.Close() })
		}
		if (err == nil && quotaPing(c)) != ok {
			t.Fatalf("unexpected result on %v with allowed=%v: %v", addr, ok, err)
		}
		return c
	}
	other := dial(samePort, true)
	old4, old6 := dial(v4, true), dial(v6, true)
	if err := setSingboxQuota(t.Context(), singboxQuotaPlan{TCP: []netip.AddrPort{a, dual}}, false); err != nil {
		t.Fatal(err)
	}
	dial(a, false)
	dial(samePort, true)
	dial(v4, false)
	dial(v6, false)
	if quotaPing(old4) || quotaPing(old6) || !quotaPing(other) {
		t.Fatal("wrong existing connections selected by wildcard")
	}
	if err := setSingboxQuota(t.Context(), singboxQuotaPlan{}, false); err != nil {
		t.Fatal(err)
	}
	dial(a, true)
	dial(v4, true)
	dial(v6, true)
	if !quotaPing(other) {
		t.Fatal("released rule affected the same port on another IP")
	}
}
