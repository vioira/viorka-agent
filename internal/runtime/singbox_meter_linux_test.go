package runtime

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestSingboxMeterMarkPolicy(t *testing.T) {
	if singboxMarkPolicyConflict(0x5, 0xff, nil) || singboxMarkPolicyConflict(0x5, ^uint32(0), nil) {
		t.Fatal("disjoint policy mark incorrectly conflicts")
	}
	if !singboxMarkPolicyConflict(0x1100, 0xff00, []uint32{0x1100}) ||
		!singboxMarkPolicyConflict(0, 0xff00, []uint32{0x1100}) ||
		!singboxMarkPolicyConflict(0x1105, 0xff00, []uint32{0x1100}) ||
		singboxMarkPolicyConflict(0x1100, 0xff00, []uint32{0x2200}) {
		t.Fatal("did not detect the routing difference caused by the reserved mark")
	}
	if _, err := sortedSingboxMarks([]uint32{0x1101}); err == nil {
		t.Fatal("accepted out-of-range mark")
	}
}

func TestSingboxMeterNative(t *testing.T) {
	if os.Getenv("VIORKA_TEST_SINGBOX_METER") != "1" {
		t.Skip("requires VIORKA_TEST_SINGBOX_METER=1 in an isolated Linux namespace")
	}
	interfaces, err := net.Interfaces()
	if err != nil || len(interfaces) != 1 || interfaces[0].Name != "lo" {
		t.Fatal("requires a disposable namespace with only loopback")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	if _, err := readSingboxMeter(ctx); !errors.Is(err, errSingboxMeterMissing) {
		t.Fatalf("require clean meter namespace, got %v", err)
	}
	if err := probeSingboxMeter(ctx); err != nil {
		t.Fatal(err)
	}
	if reading, err := ensureSingboxMeter(ctx, nil); err != nil || reading.Generation != "" {
		t.Fatalf("zero grants changed kernel state: %v", err)
	}
	const alice, bob = 0x1100, 0x2200
	baseline, err := ensureSingboxMeter(ctx, []uint32{alice})
	if err != nil {
		t.Fatal(err)
	}
	if count := baseline.Counters[alice]; !count.Active || count.Generation == "" || count.Uplink != 0 || count.Downlink != 0 {
		t.Fatalf("invalid baseline: %+v", count)
	}
	echo, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echo.Close()
	const payload = "meter data"
	const ipv4PacketBytes = uint64(len(payload) + 28)
	markedSend := func(mark int) {
		t.Helper()
		dialer := net.Dialer{Control: func(_, _ string, raw syscall.RawConn) error {
			var optErr error
			if err := raw.Control(func(fd uintptr) { optErr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_MARK, mark) }); err != nil {
				return err
			}
			return optErr
		}}
		conn, err := dialer.DialContext(ctx, "udp4", echo.LocalAddr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		deadline := time.Now().Add(2 * time.Second)
		if err := conn.SetDeadline(deadline); err != nil {
			t.Fatal(err)
		}
		if err := echo.SetDeadline(deadline); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(conn, payload); err != nil {
			t.Fatal(err)
		}
		var buf [64]byte
		n, peer, err := echo.ReadFrom(buf[:])
		if err != nil || string(buf[:n]) != payload {
			t.Fatalf("read upload: %v", err)
		}
		if _, err := echo.WriteTo(buf[:n], peer); err != nil {
			t.Fatal(err)
		}
		if n, err := conn.Read(buf[:]); err != nil || string(buf[:n]) != payload {
			t.Fatalf("read return: %v", err)
		}
	}
	markedSend(alice)
	beforeBob, err := readSingboxMeter(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if count := beforeBob.Counters[alice]; count.Uplink != ipv4PacketBytes || count.Downlink != ipv4PacketBytes {
		t.Fatalf("incorrect metered IPv4 UDP packet sizes: %+v", count)
	}
	two, err := ensureSingboxMeter(ctx, []uint32{alice, bob})
	if err != nil || len(two.Counters) != 2 || two.Counters[alice] != beforeBob.Counters[alice] ||
		two.Generation != beforeBob.Generation || two.Counters[bob].Generation == two.Counters[alice].Generation {
		t.Fatalf("add second grant changed previous baseline: %+v, %v", two, err)
	}
	if err := removeSingboxMarks(ctx, []uint32{alice}); err == nil {
		t.Fatal("removed active counter")
	}
	if err := dropSingboxMeter(ctx); err == nil {
		t.Fatal("removed table with counters")
	}
	tail, err := retireSingboxMarks(ctx, []uint32{alice})
	if err != nil || tail.Counters[alice].Active || tail.Counters[alice].Uplink != beforeBob.Counters[alice].Uplink {
		t.Fatalf("incorrect retirement: %+v, %v", tail, err)
	}
	markedSend(alice)
	markedSend(bob)
	after, err := readSingboxMeter(ctx)
	if err != nil || after.Counters[alice] != tail.Counters[alice] || after.Counters[bob].Uplink != ipv4PacketBytes {
		t.Fatalf("retired counter did not stay frozen: %+v, %v", after, err)
	}
	if _, err := retireSingboxMarks(ctx, []uint32{bob}); err != nil {
		t.Fatal(err)
	}
	if err := removeSingboxMarks(ctx, []uint32{alice, bob}); err != nil {
		t.Fatal(err)
	}
	if err := dropSingboxMeter(ctx); err != nil {
		t.Fatal(err)
	}
	rebuilt, err := ensureSingboxMeter(ctx, []uint32{alice})
	if err != nil || rebuilt.Generation == baseline.Generation ||
		rebuilt.Counters[alice].Generation == baseline.Counters[alice].Generation || rebuilt.Counters[alice].Uplink != 0 {
		t.Fatalf("recreated table reused counter epoch: %+v, %v", rebuilt, err)
	}
	if _, err := retireSingboxMarks(ctx, []uint32{alice}); err != nil {
		t.Fatal(err)
	}
	if err := removeSingboxMarks(ctx, []uint32{alice}); err != nil {
		t.Fatal(err)
	}
	if err := dropSingboxMeter(ctx); err != nil {
		t.Fatal(err)
	}
}
