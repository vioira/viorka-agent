package runtime

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

// Test the pinned native Realm process over both transports on the same port.
// All listeners and destinations use loopback.
func TestRealmNativeMixedForward(t *testing.T) {
	source := os.Getenv("VIORKA_TEST_REALM")
	if source == "" {
		t.Skip("requires VIORKA_TEST_REALM")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	managed := NewManaged()
	managed.root = t.TempDir()
	dir := filepath.Join(managed.root, "realm")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(dir, "realm")
	if err := copyEngineBinary(ctx, binary, source); err != nil {
		t.Fatal(err)
	}

	tcp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "tcp") }))
	defer tcp.Close()
	udp, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer udp.Close()
	go func() {
		var buf [32]byte
		if n, src, err := udp.ReadFrom(buf[:]); err == nil {
			udp.WriteTo(buf[:n], src)
		}
	}()

	entry, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := uint64(entry.Addr().(*net.TCPAddr).Port)
	addr := entry.Addr().String()
	entry.Close()
	cmd := renderCommand(t, "realm")
	first := cmd.Services[0]
	first.ListenPort, first.TargetHost, first.TargetPort = port, "127.0.0.1", uint64(tcp.Listener.Addr().(*net.TCPAddr).Port)
	second := *first
	second.ID, second.Protocol, second.TargetPort = "udp", "udp", uint64(udp.LocalAddr().(*net.UDPAddr).Port)
	cmd.Services = append(cmd.Services, &second)
	if err := preflight(ctx, cmd, v1.EngineCommand{}, false); err != nil {
		t.Fatal(err)
	}
	raw, err := Render(cmd)
	if err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(config, raw, 0600); err != nil {
		t.Fatal(err)
	}
	process := exec.CommandContext(ctx, binary, "-c", config)
	if err := process.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { process.Process.Kill(); process.Wait() }()
	for len(managed.failedListeners(ctx, cmd.Services, nil, false)) > 0 {
		select {
		case <-ctx.Done():
			t.Fatal("Realm listeners did not become healthy", ctx.Err())
		case <-time.After(25 * time.Millisecond):
		}
	}
	httpClient := &http.Client{Timeout: 2 * time.Second}
	resp, err := httpClient.Get("http://" + addr)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || string(body) != "tcp" {
		t.Fatalf("TCP reply %q: %v", body, err)
	}
	client, err := net.Dial("udp4", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	client.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := client.Write([]byte("datagram")); err != nil {
		t.Fatal(err)
	}
	var buf [32]byte
	n, err := client.Read(buf[:])
	if err != nil || string(buf[:n]) != "datagram" {
		t.Fatalf("UDP reply %q: %v", buf[:n], err)
	}
}
