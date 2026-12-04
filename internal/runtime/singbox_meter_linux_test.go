package runtime

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/google/nftables/userdata"
	"github.com/mdlayher/netlink"
	"golang.org/x/sys/unix"
)

func TestDecodeSingboxNamedCounter(t *testing.T) {
	const epoch = "0123456789abcdef0123456789abcdef"
	const amount = uint64(1<<50 + 81)
	value, err := netlink.MarshalAttributes([]netlink.Attribute{{Type: unix.NFTA_COUNTER_BYTES, Data: binary.BigEndian.AppendUint64(nil, amount)}})
	if err != nil {
		t.Fatal(err)
	}
	attrs := []netlink.Attribute{
		{Type: unix.NFTA_OBJ_TABLE, Data: []byte(singboxMeterTable + "\x00")},
		{Type: unix.NFTA_OBJ_NAME, Data: []byte("up_001100\x00")},
		{Type: unix.NFTA_OBJ_TYPE, Data: binary.BigEndian.AppendUint32(nil, unix.NFT_OBJECT_COUNTER)},
		{Type: unix.NFTA_OBJ_DATA | unix.NLA_F_NESTED, Data: value},
		{Type: nftObjectUserdata, Data: userdata.AppendString(nil, userdata.TypeComment, singboxMeterOwner+epoch)},
	}
	decode := func(attrs []netlink.Attribute) (string, string, uint64, error) {
		t.Helper()
		payload, err := netlink.MarshalAttributes(attrs)
		if err != nil {
			t.Fatal(err)
		}
		return decodeSingboxNamedCounter(append([]byte{unix.NFPROTO_INET, unix.NFNETLINK_V0, 0, 0}, payload...))
	}
	if name, generation, total, err := decode(attrs); err != nil || name != "up_001100" || generation != epoch || total != amount {
		t.Fatal(name, generation, total, err)
	}
	for _, input := range [][]netlink.Attribute{attrs[:4], append(attrs, attrs[0])} {
		if _, _, _, err := decode(input); !errors.Is(err, errSingboxMeterInconsistent) {
			t.Fatalf("counter without a unique layout identity: %v", err)
		}
	}
}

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
	if _, err := readSingboxMeter(ctx); err != nil || verifiedSingboxMeterLayout == nil {
		t.Fatalf("could not verify the meter layout for native reads: %v", err)
	}
	layout := verifiedSingboxMeterLayout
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
	if verifiedSingboxMeterLayout != layout {
		t.Fatal("stable ruleset forced a full meter table read")
	}
	if _, err := singboxNft(ctx, "add table inet viorka_test_meter_unrelated\n", "-f", "-"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := singboxNft(context.Background(), "", "delete", "table", "inet", "viorka_test_meter_unrelated"); err != nil {
			t.Error(err)
		}
	})
	if next, err := readSingboxMeter(ctx); err != nil || next.Counters[alice] != beforeBob.Counters[alice] || verifiedSingboxMeterLayout == nil || verifiedSingboxMeterLayout == layout {
		t.Fatalf("generation change did not refresh meter layout: %v", err)
	}
	two, err := ensureSingboxMeter(ctx, []uint32{alice, bob})
	if err != nil || len(two.Counters) != 2 || two.Counters[alice] != beforeBob.Counters[alice] ||
		two.Generation != beforeBob.Generation || two.Counters[bob].Generation == two.Counters[alice].Generation {
		t.Fatalf("add second grant changed previous baseline: %+v, %v", two, err)
	}
	if err := removeSingboxMarks(ctx, []uint32{alice}); err == nil {
		t.Fatal("removed active counter")
	}
	if err := dropSingboxMeter(ctx); !errors.Is(err, errSingboxMeterCounters) {
		t.Fatalf("table with counters did not block deletion: %v", err)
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
	if _, err := ensureSingboxMeter(ctx, []uint32{alice}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := singboxNft(context.Background(), "", "delete", "table", "inet", singboxMeterTable); err != nil {
			t.Error(err)
		}
	})
	if _, err := readSingboxMeter(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := singboxNft(ctx, "add rule inet "+singboxMeterTable+" inbound counter\n", "-f", "-"); err != nil {
		t.Fatal(err)
	}
	if reading, err := readSingboxMeter(ctx); !errors.Is(err, errSingboxMeterInconsistent) || reading.Counters != nil || verifiedSingboxMeterLayout != nil {
		t.Fatalf("unverified mutated rules supplied a reading: %+v, %v", reading, err)
	}
}
