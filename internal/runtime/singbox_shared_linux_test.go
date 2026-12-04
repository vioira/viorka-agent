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
	"strings"
	"sync"
	"testing"
	"time"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
	"golang.org/x/net/proxy"
)

func TestSingboxSharedNativeMeterTraffic(t *testing.T) {
	binary := os.Getenv("VIORKA_TEST_SINGBOX")
	if binary == "" || os.Getenv("VIORKA_TEST_SINGBOX_METER") != "1" {
		t.Skip("set VIORKA_TEST_SINGBOX and VIORKA_TEST_SINGBOX_METER=1 in an isolated Linux namespace")
	}
	interfaces, err := net.Interfaces()
	if err != nil || len(interfaces) != 1 || interfaces[0].Name != "lo" {
		t.Fatal("requires a disposable namespace with only loopback")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	version, err := exec.CommandContext(ctx, binary, "version").Output()
	if err != nil || strings.SplitN(string(version), "\n", 2)[0] != "sing-box version "+v1.EngineMinimumVersion("sing-box") {
		t.Fatalf("requires the pinned sing-box %s binary: %v", v1.EngineMinimumVersion("sing-box"), err)
	}
	if _, err := readSingboxMeter(ctx); !errors.Is(err, errSingboxMeterMissing) {
		t.Fatalf("require clean meter namespace, got %v", err)
	}

	echoAddr := startSingboxMeterEcho(t)
	reservation, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer reservation.Close()

	c, alice := sharedSingboxFixture(t, "socks5", "")
	c.Services[0].ListenPort = uint64(reservation.Addr().(*net.TCPAddr).Port)
	bob := singboxGrant{ServiceID: alice.ServiceID, GrantID: "bob", Mark: 0x2200, Username: "bob-account", Password: "bob-test-password"}
	marks := []uint32{alice.Mark, bob.Mark}
	m, dir, _ := singboxFixture(t)
	m.run = runControlled
	managedBinary := filepath.Join(dir, "sing-box")
	if err := copyEngineBinary(ctx, managedBinary, binary); err != nil {
		t.Fatal(err)
	}
	generation, err := m.stageSingboxUsers(ctx, dir, c, []singboxGrant{alice, bob})
	if err != nil {
		t.Fatal(err)
	}
	before, err := ensureSingboxMeter(ctx, marks)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := retireSingboxMarks(cleanup, marks)
		if err == nil {
			err = removeSingboxMarks(cleanup, marks)
		}
		if err == nil {
			err = dropSingboxMeter(cleanup)
		}
		if err != nil {
			t.Error(err)
		}
	})
	for _, mark := range marks {
		count := before.Counters[mark]
		if !count.Active || count.Generation == "" || count.Uplink != 0 || count.Downlink != 0 {
			t.Fatalf("invalid baseline for mark %#x: %+v", mark, count)
		}
	}
	if err := switchSingbox(dir, generation); err != nil {
		t.Fatal(err)
	}
	proxyAddr := reservation.Addr().String()
	if err := reservation.Close(); err != nil {
		t.Fatal(err)
	}
	process := exec.CommandContext(ctx, managedBinary, "run", "-C", filepath.Join(dir, "conf.d"))
	if err := process.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = process.Process.Kill(); _ = process.Wait() })
	for deadline := time.Now().Add(3 * time.Second); ; {
		conn, err := net.DialTimeout("tcp4", proxyAddr, 100*time.Millisecond)
		if err == nil {
			conn.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("shared SOCKS listener did not start: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}

	payload := bytes.Repeat([]byte("measured"), 128)
	for _, account := range []struct{ user, other singboxGrant }{{alice, bob}, {bob, alice}} {
		auth := &proxy.Auth{User: account.user.Username, Password: account.user.Password}
		dialer, err := proxy.SOCKS5("tcp4", proxyAddr, auth, &net.Dialer{Timeout: time.Second})
		if err != nil {
			t.Fatal(err)
		}
		conn, err := dialer.(proxy.ContextDialer).DialContext(ctx, "tcp4", echoAddr)
		if err != nil {
			t.Fatalf("%s failed SOCKS authentication or CONNECT: %v", account.user.GrantID, err)
		}
		// Keep both streams open until both readings finish. TCP teardown
		// belongs to its grant too and could otherwise race the next sample.
		t.Cleanup(func() { conn.Close() })
		if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Write(payload); err != nil {
			t.Fatal(err)
		}
		echo := make([]byte, len(payload))
		if _, err := io.ReadFull(conn, echo); err != nil || !bytes.Equal(echo, payload) {
			t.Fatalf("%s did not complete the TCP echo: %v", account.user.GrantID, err)
		}
		// Let delayed TCP ACKs settle before the next user's request.
		time.Sleep(300 * time.Millisecond)
		after, err := readSingboxMeter(ctx)
		if err != nil {
			t.Fatal(err)
		}
		now, previous := after.Counters[account.user.Mark], before.Counters[account.user.Mark]
		if after.Generation != before.Generation || !now.Active || now.Generation != previous.Generation ||
			now.Uplink < previous.Uplink+uint64(len(payload)) || now.Downlink < previous.Downlink+uint64(len(payload)) {
			t.Fatalf("%s counter did not measure both directions: before=%+v after=%+v", account.user.GrantID, previous, now)
		}
		if after.Counters[account.other.Mark] != before.Counters[account.other.Mark] {
			t.Fatalf("%s request changed %s's counter", account.user.GrantID, account.other.GrantID)
		}
		t.Logf("%s payload=%d uplink=%d downlink=%d", account.user.GrantID, len(payload), now.Uplink-previous.Uplink, now.Downlink-previous.Downlink)
		before = after
	}
}

func startSingboxMeterEcho(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	t.Cleanup(func() { listener.Close(); <-done })
	go func() {
		defer close(done)
		var clients sync.WaitGroup
		defer clients.Wait()
		for range 2 {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			clients.Go(func() {
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
				_, _ = io.Copy(conn, conn)
			})
		}
	}()
	return listener.Addr().String()
}
