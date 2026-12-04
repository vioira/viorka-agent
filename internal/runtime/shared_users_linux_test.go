package runtime

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

// Run in an isolated Linux namespace with the catalog-pinned release binary.
// This exercises the exact management/meter sockets, Xray CLI and disk path
// used in production without changing a system service.
func TestSharedUserPrivateMeter(t *testing.T) {
	binaryPath := os.Getenv("VIORKA_TEST_SHARED_XRAY")
	if binaryPath == "" {
		t.Skip("VIORKA_TEST_SHARED_XRAY is unset")
	}
	dir, err := os.MkdirTemp("", "vu-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	root := dir
	dir = filepath.Join(root, "xray")
	if err = os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	if err = copyEngineBinary(ctx, filepath.Join(dir, "xray"), binaryPath); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	c := v1.EngineCommand{Name: "xray", Version: v1.EngineMinimumVersion("xray"), Revision: 4, RunIntent: "running", Services: []*v1.EngineService{{ID: "service", Name: "edge", Enabled: true, SharedUsers: true, ListenHost: "127.0.0.1", ListenPort: uint64(port), TargetHost: "127.0.0.1", TargetPort: 9, ServerName: "edge.test", PrivateKey: base64.RawURLEncoding.EncodeToString(key.Bytes()), ShortIds: []string{"01"}}}}
	l := grantLedger{"engine", map[string]v1.EngineUserChange{}}
	if err = l.save(dir); err != nil {
		t.Fatal(err)
	}
	m := NewManaged()
	m.root = root
	state := managedState{EngineID: "engine", Command: c, Installed: true}
	if err = m.save(ctx, "xray", state); err != nil {
		t.Fatal(err)
	}
	b, err := m.renderManaged(dir, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Xray blocks loopback destinations by default. Permit only the test
	// echo endpoint as a destination in this isolated namespace.
	echo, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echo.Close()
	var lab map[string]any
	if err = json.Unmarshal(b, &lab); err != nil {
		t.Fatal(err)
	}
	lab["outbounds"].([]any)[0].(map[string]any)["settings"] = map[string]any{"finalRules": []any{map[string]any{"action": "allow", "network": "tcp", "ip": []string{"127.0.0.1"}, "port": echo.Addr().(*net.TCPAddr).Port}, map[string]any{"action": "block"}}}
	b, err = json.Marshal(lab)
	if err != nil {
		t.Fatal(err)
	}
	if err = atomicEngineFile(filepath.Join(dir, "config.json"), b, 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, filepath.Join(dir, "xray"), "run", "-c", filepath.Join(dir, "config.json"))
	cmd.Stderr = os.Stderr
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	for deadline := time.Now().Add(5 * time.Second); ; {
		if _, err = inboundUsers(ctx, dir, "service"); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("private API unavailable", err)
		}
		time.Sleep(25 * time.Millisecond)
	}
	update := v1.EngineUserChange{GrantID: "member", ServiceID: "service", Version: 1, Action: "revoke"}
	apply := func(u v1.EngineUserChange, expected bool) {
		t.Helper()
		r, code := m.changeUser(ctx, dir, state, &u, true)
		if code != "" || r == nil || r.Present != expected || r.Version != u.Version {
			t.Fatalf("change %s at v%d returned %+v %s", u.Action, u.Version, r, code)
		}
	}
	apply(update, false)
	got, _ := m.UserTraffic(ctx)
	if len(got) != 1 || got[0].Uplink != 0 || got[0].Downlink != 0 || got[0].Version != 1 {
		t.Fatalf("no genuine cold baseline: %+v", got)
	}
	update.Action = "ensure"
	update.Version = 2
	update.Uuid = "f9e6a9b1-f3c0-4b42-9144-aa75a9ce3776"
	apply(update, true)
	// Route a measured loopback exchange carrying the active version's label.
	// The isolated fixture uses a private raw test inbound to keep the test
	// independent from DNS, REALITY decoy availability and client reconnects.
	go func() {
		client, e := echo.Accept()
		if e == nil {
			defer client.Close()
			_, _ = io.Copy(client, client)
		}
	}()
	testSocket := filepath.Join(dir, "test-traffic.sock")
	trafficConfig, _ := json.Marshal(map[string]any{"inbounds": []any{map[string]any{"tag": "test-traffic", "listen": testSocket + ",0600", "protocol": "vless", "settings": map[string]any{"decryption": "none", "clients": []xrayClient{{update.Uuid, grantLabel(update), 1, ""}}}}}})
	if _, err = xrayAPI(ctx, dir, "adi", trafficConfig, "stdin:"); err != nil {
		t.Fatal(err)
	}
	stream, err := net.DialTimeout("unix", testSocket, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	stream.SetDeadline(time.Now().Add(3 * time.Second))
	rawID, _ := hex.DecodeString(strings.ReplaceAll(update.Uuid, "-", ""))
	header := append([]byte{0}, rawID...)
	header = append(header, 0, 1)
	header = binary.BigEndian.AppendUint16(header, uint16(echo.Addr().(*net.TCPAddr).Port))
	header = append(header, 1, 127, 0, 0, 1)
	payload := bytes.Repeat([]byte("meter"), 200)
	if _, err = stream.Write(append(header, payload...)); err != nil {
		t.Fatal(err)
	}
	gotEcho := make([]byte, len(payload)+2)
	if _, err = io.ReadFull(stream, gotEcho); err != nil || !bytes.Equal(gotEcho[2:], payload) {
		t.Fatal("meter exchange failed", err)
	}
	measured := false
	actualTraffic, _ := m.UserTraffic(ctx)
	for _, sample := range actualTraffic {
		if sample.Version == 2 && sample.Uplink >= uint64(len(payload)) && sample.Downlink >= uint64(len(payload)) {
			measured = true
			t.Logf("Agent decoded uplink=%d downlink=%d", sample.Uplink, sample.Downlink)
		}
	}
	if !measured {
		t.Fatal("nonzero per-identity counters missing")
	}
	apply(update, true)
	inspect := update
	inspect.Action = "inspect"
	inspect.Uuid = ""
	apply(inspect, true)
	// The node durably accepted a newer rotation before a power loss. Its
	// old live identity must not let an older Panel overwrite the fence.
	rotated := update
	rotated.Version = 89
	rotated.Uuid = "e1d1c71f-de76-489e-a37c-e6e8eb21ebda"
	l.Grants[rotated.GrantID] = rotated
	if err = l.save(dir); err != nil {
		t.Fatal(err)
	}
	disk, err := renderWithGrants(c, dir, l.Grants, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = atomicEngineFile(filepath.Join(dir, "config.json"), disk, 0600); err != nil {
		t.Fatal(err)
	}
	stale, code := m.changeUser(ctx, dir, state, &inspect, true)
	if code != "" || stale.Version != 89 || !stale.PersistencePending || !stale.Present {
		t.Fatal("durable version fence lost")
	}
	apply(rotated, true)
	update.Version = 90
	update.Action = "revoke"
	update.Uuid = ""
	apply(update, false)
	if users, err := inboundUsers(ctx, dir, "service"); err != nil || len(users) != 0 {
		t.Fatal("grant remained after revoke", err)
	}
	if !diskMatchesGrants(dir, c, map[string]v1.EngineUserChange{"member": update}) {
		t.Fatal("stale persistent configuration")
	}
	inspect.Version = 2
	result, code := m.changeUser(ctx, dir, state, &inspect, true)
	if code != "" || result.Version != 90 || result.Present {
		t.Fatal("stale inspection did not report actual version")
	}
	l.Grants["member"] = update
	for i := 0; i < 65; i++ {
		id := fmt.Sprintf("test%d", i)
		l.Grants[id] = v1.EngineUserChange{GrantID: id, ServiceID: "service", Action: "revoke", Version: 1}
	}
	if err = l.save(dir); err != nil {
		t.Fatal(err)
	}
	if _, warmed := m.UserTraffic(ctx); !warmed {
		t.Fatal("missing cold counters did not schedule another real sample")
	}
	warmed, _ := m.UserTraffic(ctx)
	found := 0
	for _, sample := range warmed {
		if strings.HasPrefix(sample.GrantID, "test") && sample.Uplink == 0 && sample.Downlink == 0 {
			found++
		}
	}
	if found < 2 {
		t.Fatal("multiple cold identities were not warmed")
	}
	page, code := m.listUsers(ctx, dir, state, v1.EngineUserList{}, true)
	if code != "" || len(page.Grants) != 64 || page.NextAfter == "" {
		t.Fatal("first recovery page failed", code)
	}
	next := v1.EngineUserList{After: page.NextAfter, Generation: page.Generation}
	tail, code := m.listUsers(ctx, dir, state, next, true)
	if code != "" || len(tail.Grants) != 2 || tail.NextAfter != "" || tail.Grants[0].GrantID <= next.After {
		t.Fatal("recovery pagination failed", code)
	}
	update.Version++
	l.Grants["member"] = update
	if err = l.save(dir); err != nil {
		t.Fatal(err)
	}
	if _, code = m.listUsers(ctx, dir, state, next, true); code != "engine_result_unknown" {
		t.Fatal("stale recovery cursor accepted")
	}
	t.Log("private cold counter, live add/replay/inspect/revoke, persistent file and stale inspection verified")
}
