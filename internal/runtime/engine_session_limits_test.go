package runtime

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/vioira/viorka-agent/internal/config"
	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

func TestEngineSessionPolicyRender(t *testing.T) {
	realm := renderCommand(t, "realm")
	realm.Services[0].Protocol = "udp"
	policy := &config.EngineSessionLimits{TCPFlowsPerListener: 1, UDPFlowsPerListener: 2, UDPIdleSeconds: 3}
	rendered, err := renderWithGrants(realm, t.TempDir(), nil, policy)
	if err != nil || !bytes.Contains(rendered, []byte("udp_timeout = 3\n")) {
		t.Fatalf("expected native Realm idle policy: %s, %v", rendered, err)
	}
	dir := t.TempDir()
	if err := atomicEngineFile(filepath.Join(dir, "config.toml"), rendered, 0600); err != nil {
		t.Fatal(err)
	}
	read, err := NewManaged().readEngineConfiguration(dir, realm, policy)
	if err != nil || read.Files[0].Content != string(rendered) {
		t.Fatalf("could not read back applied Realm config: %v", err)
	}
	if _, err := renderWithGrants(realm, t.TempDir(), nil, &config.EngineSessionLimits{TCPIdleSeconds: 1}); err == nil {
		t.Fatal("unsupported Realm TCP idle policy accepted")
	}
	xray := renderCommand(t, "xray")
	if _, err := renderWithGrants(xray, t.TempDir(), nil, &config.EngineSessionLimits{TCPIdleSeconds: 1}); err == nil {
		t.Fatal("unsupported Xray inbound accepted for idle policy")
	}
}

func TestXrayNativeTCPSessionIdle(t *testing.T) {
	binary := os.Getenv("VIORKA_TEST_XRAY")
	if binary == "" {
		t.Skip("VIORKA_TEST_XRAY is unset")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	echo, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echo.Close()
	go func() {
		if conn, err := echo.Accept(); err == nil {
			defer conn.Close()
			io.Copy(conn, conn)
		}
	}()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	port := uint64(ln.Addr().(*net.TCPAddr).Port)
	ln.Close()
	const auth = "Zml4dHVyZS11c2VyOmZpeHR1cmUtcGFzc3dvcmQ="
	c := renderCommand(t, "xray")
	c.Services = []*v1.EngineService{{
		ID: "http", Name: "http", Protocol: "http", Enabled: true, ListenHost: "127.0.0.1", ListenPort: port,
		Username: "fixture-user", Password: "fixture-password", ShortIds: []string{},
	}}
	dir := t.TempDir()
	policy := &config.EngineSessionLimits{TCPIdleSeconds: 1}
	data, err := renderWithGrants(c, dir, nil, policy)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, binary, "run", "-c", path)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); cmd.Wait() }()
	var conn net.Conn
	for deadline := time.Now().Add(5 * time.Second); ; {
		conn, err = net.DialTimeout("tcp4", addr, 250*time.Millisecond)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
		time.Sleep(25 * time.Millisecond)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err = fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: Basic %s\r\n\r\n", echo.Addr(), echo.Addr(), auth); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(conn)
	reply, err := http.ReadResponse(reader, &http.Request{Method: http.MethodConnect})
	if err != nil || reply.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT failed: %+v, %v", reply, err)
	}
	for range 3 {
		if _, err := io.WriteString(conn, "alive"); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, len("alive"))
		if _, err := io.ReadFull(reader, buf); err != nil || string(buf) != "alive" {
			t.Fatalf("active tunnel did not forward: %q, %v", buf, err)
		}
		time.Sleep(400 * time.Millisecond)
	}
	conn.SetReadDeadline(time.Now().Add(4 * time.Second))
	if _, err := reader.ReadByte(); !errors.Is(err, io.EOF) {
		t.Fatalf("Xray did not close an idle authenticated tunnel: %v", err)
	}
}
