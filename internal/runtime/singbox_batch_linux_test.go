package runtime

import (
	"context"
	"errors"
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
	"golang.org/x/net/proxy"
)

func TestSingboxManagedBatchLifecycle(t *testing.T) {
	binary := os.Getenv("VIORKA_TEST_SINGBOX")
	if binary == "" || os.Getenv("VIORKA_TEST_SINGBOX_METER") != "1" {
		t.Skip("requires official binary and disposable network namespace")
	}
	interfaces, err := net.Interfaces()
	if err != nil || len(interfaces) != 1 || interfaces[0].Name != "lo" {
		t.Fatal("requires loopback-only Linux")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 70*time.Second)
	defer cancel()
	if data, err := exec.CommandContext(ctx, binary, "version").Output(); err != nil || !strings.HasPrefix(string(data), "sing-box version "+v1.EngineMinimumVersion("sing-box")+"\n") {
		t.Fatal("requires sing-box", v1.EngineMinimumVersion("sing-box"), err)
	}
	if _, err := readSingboxMeter(ctx); !errors.Is(err, errSingboxMeterMissing) {
		t.Fatal("meter namespace is not clean", err)
	}
	t.Cleanup(func() {
		if _, err := readSingboxMeter(context.Background()); errors.Is(err, errSingboxMeterMissing) {
			return
		}
		_, err := singboxNft(context.Background(), "", "delete", "table", "inet", singboxMeterTable)
		if err != nil {
			t.Error(err)
		}
	})
	m, dir, c := singboxFixture(t)
	m.checkVersion = checkBinaryVersion
	if err := os.Chmod(m.root, 0700); err != nil {
		t.Fatal(err)
	}
	m.openrc, m.supported = false, func() bool { return true }
	if err := copyEngineBinary(ctx, filepath.Join(dir, "sing-box"), binary); err != nil {
		t.Fatal(err)
	}
	c.Services = []*v1.EngineService{}
	c.Revision = 1
	if err := m.save(ctx, "sing-box", managedState{EngineID: "engine", Command: c, Installed: true}); err != nil {
		t.Fatal(err)
	}
	var process *exec.Cmd
	var restarts int
	var failStart, failReload, loseStartResult bool
	stop := func() {
		if process != nil {
			_ = process.Process.Kill()
			_ = process.Wait()
			process = nil
		}
	}
	t.Cleanup(stop)
	launch := func() error {
		path, generation, err := m.prepareSingboxStartup(ctx, dir)
		if err != nil {
			return err
		}
		next := exec.CommandContext(ctx, path, "run", "-C", generation)
		if err := next.Start(); err != nil {
			return err
		}
		process = next
		return nil
	}
	m.run = func(ctx context.Context, path string, args ...string) error {
		if path != systemctl() {
			return runControlled(ctx, path, args...)
		}
		switch args[0] {
		case "restart":
			restarts++
			stop()
			if failStart {
				failStart = false
				return errors.New("injected start failure")
			}
			if err := launch(); err != nil {
				return err
			}
			if loseStartResult {
				loseStartResult = false
				return context.DeadlineExceeded
			}
		case "daemon-reload":
			if failReload {
				failReload = false
				return errors.New("injected daemon-reload failure")
			}
		case "start":
			return launch()
		case "stop":
			stop()
		case "is-active":
			if process == nil {
				return errors.New("inactive")
			}
		}
		return nil
	}
	m.readSupervisor = func(_ context.Context, out io.Writer, _ string, _ ...string) error {
		status := "inactive"
		if process != nil {
			status = "active"
		}
		_, err := fmt.Fprintf(out, "ActiveState=%s\nFragmentPath=%s\nDropInPaths=\nNeedDaemonReload=no\n", status, m.unitPath("sing-box"))
		return err
	}
	port, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	proxyAddr := port.Addr().String()
	base, alice := sharedSingboxFixture(t, "socks5", "")
	base.Revision = 2
	base.Services[0].ListenHost = "127.0.0.1"
	base.Services[0].ListenPort = uint64(port.Addr().(*net.TCPAddr).Port)
	port.Close()
	failReload = true
	result, err := m.Execute(ctx, "engine", "engine.apply", base)
	if err != nil || result.ErrorCode == "" || restarts != 0 {
		t.Fatalf("daemon reload failure unexpectedly started: %+v %v", result, err)
	}
	staged, err := loadSingboxUserJournal(dir, "engine")
	if err != nil || staged.Pending != nil {
		t.Fatal("daemon reload failure stranded the base journal", err)
	}
	persistFailure, _ := TrackDiagnostics(ctx, func(stage string) error {
		if stage == "persist_state" {
			return errors.New("injected state persistence gap")
		}
		return nil
	})
	result, err = m.Execute(persistFailure, "engine", "engine.apply", base)
	if err != nil || result.ErrorCode != "engine_result_unknown" || restarts != 1 {
		t.Fatalf("expected applied process with unresolved journal: %+v %v restarts=%d", result, err, restarts)
	}
	result, err = m.Execute(ctx, "engine", "engine.apply", base)
	if err != nil || result.ErrorCode != "" || result.Status != "running" || restarts != 1 {
		t.Fatalf("apply: %+v %v restarts=%d", result, err, restarts)
	}
	if _, err := readSingboxMeter(ctx); !errors.Is(err, errSingboxMeterMissing) {
		t.Fatal("zero-grant base created meter rules", err)
	}
	if conn, err := net.DialTimeout("tcp4", proxyAddr, time.Second); err == nil {
		conn.Close()
		t.Fatal("shared listener opened without a grant")
	}
	bob := alice
	bob.GrantID, bob.Username, bob.Password = "bob", "bob-account", "bob-secret"
	carol := alice
	carol.GrantID, carol.Username, carol.Password = "carol", "carol-account", "carol-secret"
	ensure := func(g singboxGrant) *v1.EngineSingboxGrantChange {
		return &v1.EngineSingboxGrantChange{ServiceID: g.ServiceID, GrantID: g.GrantID, Version: 1, CredentialVersion: 1, Action: "ensure", Username: g.Username, Password: g.Password}
	}
	testCommand := v1.EngineCommand{Name: base.Name, Version: base.Version, Revision: base.Revision, RunIntent: "running", Services: []*v1.EngineService{}}
	batch := func(id byte, action string, changes []*v1.EngineSingboxGrantChange, settled []*v1.EngineSingboxCounter) v1.EngineResult {
		t.Helper()
		command := testCommand
		command.SingboxUsers = &v1.EngineSingboxUserBatch{BatchID: strings.Repeat(string(id), 32), Action: action, Changes: changes, Settled: settled}
		out, err := m.Execute(ctx, "engine", v1.EngineSingboxUserOperation, command)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	want := func(out v1.EngineResult, state string, calls int) *v1.EngineSingboxBatchResult {
		t.Helper()
		if out.ErrorCode != "" || !v1.ValidSingboxBatchResult(out.SingboxUsers) || out.SingboxUsers.State != state || restarts != calls {
			t.Fatalf("result code=%s result=%+v wanted state=%s restarts=%d want=%d", out.ErrorCode, out.SingboxUsers, state, restarts, calls)
		}
		return out.SingboxUsers
	}
	changes := []*v1.EngineSingboxGrantChange{ensure(alice), ensure(bob)}
	loseStartResult = true
	applied := want(batch('a', "sync", changes, nil), "applied", 2)
	want(batch('a', "sync", changes, nil), "applied", 2)
	want(batch('a', "inspect", nil, nil), "applied", 2)
	bump := ensure(bob)
	bump.Version = 2
	want(batch('b', "sync", []*v1.EngineSingboxGrantChange{bump}, nil), "applied", 2)

	echoAddr := startSingboxMeterEcho(t)
	dial := func(g singboxGrant) (net.Conn, error) {
		t.Helper()
		client, err := proxy.SOCKS5("tcp4", proxyAddr, &proxy.Auth{User: g.Username, Password: g.Password}, &net.Dialer{Timeout: time.Second})
		if err != nil {
			return nil, err
		}
		return client.(proxy.ContextDialer).DialContext(ctx, "tcp4", echoAddr)
	}
	for _, g := range []singboxGrant{alice, bob} {
		conn, err := dial(g)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
			t.Fatal(err)
		}
		const payload = "batch traffic"
		if _, err := io.WriteString(conn, payload); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, len(payload))
		if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != payload {
			t.Fatal("echo failed", err)
		}
	}
	if samples := m.singboxUserTraffic(ctx); len(samples) != 2 || samples[0].Uplink == 0 || samples[0].Downlink == 0 || samples[1].Uplink == 0 || samples[1].Downlink == 0 {
		t.Fatalf("traffic unavailable: %+v", samples)
	}
	revoke := &v1.EngineSingboxGrantChange{ServiceID: alice.ServiceID, GrantID: alice.GrantID, Version: 2, CredentialVersion: 1, Action: "revoke"}
	failStart = true
	rollback := want(batch('c', "sync", []*v1.EngineSingboxGrantChange{revoke, ensure(carol)}, nil), "rolled_back", 4)
	if len(rollback.Grants) != 1 || rollback.Grants[0].GrantID != alice.GrantID || rollback.Grants[0].Present {
		t.Fatal("rollback did not prove prior withdrawal")
	}
	if conn, err := dial(alice); err == nil {
		conn.Close()
		t.Fatal("rollback revived revoked credential")
	}
	tails := want(batch('d', "collect", nil, nil), "collected", 4).Counters
	if len(tails) != 1 || tails[0].GrantID != alice.GrantID || tails[0].Generation != applied.Grants[0].Meter.Generation || tails[0].Uplink == 0 || tails[0].Downlink == 0 {
		t.Fatalf("unproven tail: %+v", tails)
	}
	altered := *tails[0]
	altered.Uplink++
	if out := batch('e', "settle", nil, []*v1.EngineSingboxCounter{&altered}); out.ErrorCode == "" {
		t.Fatal("accepted mismatched receipt")
	}
	want(batch('f', "settle", nil, tails), "settled", 4)
	want(batch('f', "settle", nil, tails), "settled", 4)
	if out := batch('e', "collect", nil, nil); len(want(out, "collected", 4).Counters) != 0 {
		t.Fatal("acknowledged tail still present")
	}
	stop()
	if _, err := singboxNft(ctx, "", "delete", "table", "inet", singboxMeterTable); err != nil {
		t.Fatal(err)
	}
	if err := launch(); err != nil {
		t.Fatal(err)
	}
	if err := m.healthy(ctx, base); err != nil {
		t.Fatal(err)
	}
	cold := m.singboxUserTraffic(ctx)
	if len(cold) != 1 || cold[0].GrantID != bob.GrantID || cold[0].Generation == applied.Grants[1].Meter.Generation {
		t.Fatal("cold startup did not rebuild the correct active meter")
	}
	if conn, err := dial(alice); err == nil {
		conn.Close()
		t.Fatal("cold startup revived old credential")
	}
	stopCommand := testCommand
	stopCommand.Revision = 3
	stopCommand.RunIntent = "stopped"
	out, err := m.Execute(ctx, "engine", "engine.stop", stopCommand)
	if err != nil || out.ErrorCode != "" || out.Status != "stopped" {
		t.Fatalf("stop %+v %v", out, err)
	}
	testCommand = stopCommand
	want(batch('e', "sync", []*v1.EngineSingboxGrantChange{ensure(carol)}, nil), "applied", 4)
	if process != nil {
		t.Fatal("stopped sync started a process")
	}
	startCommand := testCommand
	startCommand.Revision, startCommand.RunIntent = 4, "running"
	out, err = m.Execute(ctx, "engine", "engine.start", startCommand)
	if err != nil || out.ErrorCode != "" || out.Status != "running" || restarts != 4 {
		t.Fatalf("start after disk-only sync %+v %v", out, err)
	}
	testCommand = startCommand

	// Crash after the withdrawal fence is durable but before changing conf.d.
	// A second lost table must freeze the rebuilt epoch previously exposed by
	// telemetry. Inspection can select the safe rollback once, then only read.
	if _, err := singboxNft(ctx, "", "delete", "table", "inet", singboxMeterTable); err != nil {
		t.Fatal(err)
	}
	st, err := m.state("sing-box")
	if err != nil {
		t.Fatal(err)
	}
	local, err := loadSingboxUserJournal(dir, "engine")
	if err != nil {
		t.Fatal(err)
	}
	bobRevoke := &v1.EngineSingboxGrantChange{ServiceID: bob.ServiceID, GrantID: bob.GrantID, Version: 3, CredentialVersion: 1, Action: "revoke"}
	pendingID := strings.Repeat("1", 32)
	plan, err := local.plan(st.Command, &v1.EngineSingboxUserBatch{BatchID: pendingID, Action: "sync", Changes: []*v1.EngineSingboxGrantChange{bobRevoke}})
	if err != nil {
		t.Fatal(err)
	}
	plan.Candidate.Generation, err = m.stageSingboxUsers(ctx, dir, st.Command, plan.Candidate.grants())
	if err != nil {
		t.Fatal(err)
	}
	plan.Rollback.Generation, err = m.stageSingboxUsers(ctx, dir, st.Command, plan.Rollback.grants())
	if err != nil {
		t.Fatal(err)
	}
	local.Pending = plan
	if err := local.save(ctx, dir); err != nil {
		t.Fatal(err)
	}
	want(batch('1', "inspect", nil, nil), "rolled_back", 5)
	want(batch('1', "inspect", nil, nil), "rolled_back", 5)
	if conn, err := dial(bob); err == nil {
		conn.Close()
		t.Fatal("crash repair retained revoked credential")
	}
	lost := want(batch('2', "collect", nil, nil), "collected", 5).Counters
	if len(lost) != 1 || !lost[0].Missing || lost[0].Generation != cold[0].Generation || lost[0].GrantID != bob.GrantID {
		t.Fatalf("second rebuild lost correct epoch: %+v", lost)
	}

	assertCarolAuthorized := func() {
		t.Helper()
		conn, err := dial(carol)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
			t.Fatal(err)
		}
		const payload = "upgrade traffic"
		if _, err := io.WriteString(conn, payload); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, len(payload))
		if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != payload {
			t.Fatal("echo failed", err)
		}
	}
	assertCarolAuthorized()
	before := m.singboxUserTraffic(ctx)
	if len(before) != 1 || before[0].GrantID != carol.GrantID || before[0].Uplink == 0 || before[0].Downlink == 0 {
		t.Fatalf("missing pre-upgrade counters: %+v", before)
	}
	assertMeterContinuity := func(revision uint64) {
		t.Helper()
		after := m.singboxUserTraffic(ctx)
		if len(after) != 1 || after[0].GrantID != carol.GrantID || *after[0].EngineRevision != revision || after[0].Generation != before[0].Generation || after[0].Uplink < before[0].Uplink || after[0].Downlink < before[0].Downlink {
			t.Fatalf("upgrade changed the active meter: before=%+v after=%+v", before, after)
		}
		before = after
		assertCarolAuthorized()
		if conn, err := dial(bob); err == nil {
			conn.Close()
			t.Fatal("upgrade revived a revoked user")
		}
	}
	upgrade := testCommand
	upgrade.Revision++
	upgrade.Version = "1.14.6"
	upgrade = mockSingboxUpgradeRelease(t, upgrade)
	// Run the real, catalog-pinned executable with a separately staged inode.
	// A mocked version check exposes it as a newer release to the upgrade task.
	native, err := os.ReadFile(binary)
	if err != nil {
		t.Fatal(err)
	}
	m.download = func(_ context.Context, _ v1.EngineRelease, dir string, _ string) (string, error) {
		return stageBinaryFixture(dir, native)
	}
	m.checkVersion = func(ctx context.Context, path string, c v1.EngineCommand) error {
		if c.Version == upgrade.Version {
			c.Version = base.Version
		}
		return checkBinaryVersion(ctx, path, c)
	}
	failStart = true
	out, err = m.Execute(ctx, "engine", "engine.upgrade", upgrade)
	if err != nil || out.ErrorCode != "engine_start_failed" || out.Status != "running" || restarts != 7 {
		t.Fatalf("upgrade rollback failed: %+v %v restarts=%d", out, err, restarts)
	}
	assertMeterContinuity(testCommand.Revision)
	out, err = m.Execute(ctx, "engine", "engine.upgrade", upgrade)
	if err != nil || out.ErrorCode != "" || out.Status != "running" || restarts != 8 {
		t.Fatalf("running shared sing-box upgrade failed: %+v %v restarts=%d", out, err, restarts)
	}
	assertMeterContinuity(upgrade.Revision)
	testCommand.Version, testCommand.Revision = upgrade.Version, upgrade.Revision
	retained := want(batch('2', "collect", nil, nil), "collected", 8).Counters
	if len(retained) != 1 || *retained[0] != *lost[0] {
		t.Fatalf("upgrade changed the unsettled meter tail: %+v", retained)
	}
}
