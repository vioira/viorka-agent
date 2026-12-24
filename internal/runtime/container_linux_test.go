package runtime

import (
	"bytes"
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/vioira/viorka-agent/internal/version"
	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

// External engines use the detached launcher to claim the kernel lock.
func TestMain(m *testing.M) {
	if len(os.Args) == 3 && os.Args[1] == "container-exec" {
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancel()
		if err := LaunchContainerService(ctx, os.Args[2]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
	os.Exit(m.Run())
}

func TestContainerAgentNoNewPrivileges(t *testing.T) {
	if os.Getenv("VIORKA_TEST_DIRECT_CHILD") == "1" {
		value, err := unix.PrctlRetInt(unix.PR_GET_NO_NEW_PRIVS, 0, 0, 0, 0)
		if err != nil || value != 1 {
			t.Fatalf("child no_new_privs = %d, %v", value, err)
		}
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestContainerAgentNoNewPrivileges$")
	cmd.Env = []string{"VIORKA_TEST_DIRECT_CHILD=1"}
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := startContainerAgent(cmd); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("direct child: %v: %s", err, output.String())
	}
}

func TestContainerAgentPRootImage(t *testing.T) {
	dir := t.TempDir()
	proc := filepath.Join(dir, "proc", "5154")
	tracer := filepath.Join(dir, "proc", "4963")
	for _, path := range []string{proc, tracer} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	write := func(path, data string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), 0700); err != nil {
			t.Fatal(err)
		}
	}
	binary := filepath.Join(dir, "viorka-agent")
	write(binary, "old")
	var stat unix.Stat_t
	if err := unix.Stat(binary, &stat); err != nil {
		t.Fatal(err)
	}
	dev := uint64(stat.Dev)
	device := fmt.Sprintf("%02x:%02x", unix.Major(dev), unix.Minor(dev))
	mapping := fmt.Sprintf("00400000-00943000 r-xp 00000000 %s %d /home/container/rootfs%s", device, stat.Ino, binary)
	args := strings.Join([]string{binary, "run", "--config", filepath.Join(dir, "agent.json"), ""}, "\x00")
	const loader = "/tmp/prooted-4963-IsrQ2S"
	const status = "Name:\tviorka-agent\nTracerPid:\t4963\nNSsid:\t5154\nNoNewPrivs:\t1\n"
	check := func(image, comm, flags, maps, cmdline string) error {
		t.Helper()
		exe := filepath.Join(proc, "exe")
		if err := os.Remove(exe); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if err := os.Symlink(image, exe); err != nil {
			t.Fatal(err)
		}
		write(filepath.Join(tracer, "comm"), comm)
		write(filepath.Join(proc, "status"), flags)
		write(filepath.Join(proc, "maps"), maps+"\n")
		write(filepath.Join(proc, "cmdline"), cmdline)
		return checkContainerImage(proc, dir, "agent")
	}
	if err := check(loader, "proot\n", status, mapping, args); err != nil {
		t.Fatal(err)
	}
	if err := checkContainerImage(proc, dir, "realm"); err == nil {
		t.Fatal("accepted PRoot fallback for an engine")
	}
	t.Run("supervisor", func(t *testing.T) {
		helper := filepath.Join(dir, containerSupervisor)
		if err := os.Link(binary, helper); err != nil {
			t.Fatal(err)
		}
		supervisorArgs := helper + "\x00update-supervisor\x00"
		helperMap := strings.Replace(mapping, binary, helper, 1)
		for _, tc := range []struct {
			cmd, maps, flags string
			valid            bool
		}{
			{supervisorArgs, helperMap, status, true},
			{args, helperMap, status, false},
			{supervisorArgs, mapping, status, false},
			{supervisorArgs, helperMap, strings.Replace(status, "4963", "4964", 1), false},
			{supervisorArgs, strings.Replace(helperMap, device, "ff:ffff", 1), status, false},
		} {
			if err := check(loader, "proot\n", tc.flags, tc.maps, tc.cmd); err == nil {
				t.Fatal("supervisor identity accepted as a direct Agent")
			}
			err := checkContainerImage(proc, dir, containerSupervisor)
			if (err == nil) != tc.valid {
				t.Fatalf("supervisor %+v: %v", tc, err)
			}
		}
	})
	for _, tc := range []struct{ name, image, comm, status, maps, args string }{
		{"unrelated-loader", "/tmp/loader", "proot\n", status, mapping, args},
		{"wrong-tracer", loader, "other\n", status, mapping, args},
		{"wrong-pid", loader, "proot\n", strings.ReplaceAll(status, "4963", "49630"), mapping, args},
		{"not-detached", loader, "proot\n", strings.ReplaceAll(status, "5154", "5153"), mapping, args},
		{"privileged", loader, "proot\n", strings.ReplaceAll(status, "\t1\n", "\t0\n"), mapping, args},
		{"wrong-device", loader, "proot\n", status, strings.Replace(mapping, device, "ff:ffff", 1), args},
		{"wrong-file", loader, "proot\n", status, mapping + ".other", args},
		{"non-executable", loader, "proot\n", status, strings.ReplaceAll(mapping, "r-xp", "r--p"), args},
		{"secondary-map", loader, "proot\n", status, "1000-2000 r-xp 00000000 00:01 2 /foreign\n" + mapping, args},
		{"wrong-args", loader, "proot\n", status, mapping, args + "--other\x00"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := check(tc.image, tc.comm, tc.status, tc.maps, tc.args); err == nil {
				t.Fatal("accepted unverified process")
			}
		})
	}
	// Reproduce the installer's hard link, atomic replacement and rollback.
	previous := binary + ".previous"
	if err := os.Link(binary, previous); err != nil {
		t.Fatal(err)
	}
	write(binary+".new", "new")
	if err := os.Rename(binary+".new", binary); err != nil {
		t.Fatal(err)
	}
	if err := check(loader, "proot\n", status, mapping, args); err == nil {
		t.Fatal("accepted the previous inode without a deleted mapping")
	}
	deleted := mapping + " (deleted)"
	if err := check(loader, "proot\n", status, deleted, args); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(previous, binary); err != nil {
		t.Fatal(err)
	}
	if err := check(loader, "proot\n", status, deleted, args); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(binary, binary+".other"); err != nil {
		t.Fatal(err)
	}
	write(binary, "old")
	if err := os.Symlink(binary+".other", previous); err != nil {
		t.Fatal(err)
	}
	if err := check(loader, "proot\n", status, deleted, args); err == nil {
		t.Fatal("accepted a copy or symlink instead of the original inode")
	}
}

// Install using a loopback TLS registration fixture and locally staged release
// assets. The script and Agent both run as separate production processes.
func installContainerAgent(t *testing.T, installer, asset string) func() {
	t.Helper()
	if _, err := os.Lstat(containerAgentDir); !os.IsNotExist(err) {
		t.Fatal("expected empty Agent installation")
	}
	var registrations atomic.Int32
	panel := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/agents/register" {
			registrations.Add(1)
			fmt.Fprint(w, `{"node_id":"fixture","protocol_version":"1.0"}`)
			return
		}
		http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
	}))
	t.Cleanup(panel.Close)
	tmp := t.TempDir()
	ca := filepath.Join(tmp, "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: panel.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	curl := `#!/bin/sh
set -eu
while [ "$1" != --output ]; do shift; done
case "$3" in
 *.sha256) sha256sum < "$TEST_ASSET" | cut -d ' ' -f 1 > "$2" ;;
 *) cp "$TEST_ASSET" "$2" ;;
esac
`
	if err := os.WriteFile(filepath.Join(tmp, "curl"), []byte(curl), 0700); err != nil {
		t.Fatal(err)
	}
	run := func(stdin, path string, args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), path, args...)
		cmd.Stdin = strings.NewReader(stdin)
		cmd.Env = append(os.Environ(), "PATH="+tmp+":"+os.Getenv("PATH"), "TEST_ASSET="+asset)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
	}
	installVersion := "--version=v" + version.Version
	run(strings.Repeat("a", 64)+"\n", "/bin/sh", installer, "install", "--url="+panel.URL, "--ca-file="+ca, installVersion, "--token-stdin")
	bin := filepath.Join(containerAgentDir, "viorka-agent")
	run("", bin, "container-service", "status")
	assertContainerAgent(t)
	run("", bin, "container-service", "restart")
	assertContainerAgent(t)
	lock := filepath.Join(containerAgentDir, ".install-lock")
	if err := os.Mkdir(lock, 0700); err != nil {
		t.Fatal(err)
	}
	if exec.CommandContext(t.Context(), bin, "container-service", "stop").Run() == nil {
		t.Fatal("concurrent stop during install succeeded")
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	run("", bin, "container-service", "status")
	run("", bin, "container-service", "stop")
	status := exec.CommandContext(t.Context(), bin, "container-service", "status").Run()
	var exit *exec.ExitError
	if !errors.As(status, &exit) || exit.ExitCode() != 3 {
		t.Fatalf("expected stopped, got %v", status)
	}
	checkContainerStartFailure(t, bin)
	if name, err := containerAgentName(); err != nil {
		t.Fatal(err)
	} else if name == containerSupervisor {
		checkContainerRecovery(t)
	} else if os.Getenv("VIORKA_TEST_SIGNED_CONTAINER") == "yes" {
		t.Fatal("signed installation fell back to the direct service")
	}
	run("", bin, "container-service", "start")
	run("", "/bin/sh", installer, "install", installVersion)
	identity := filepath.Join(containerAgentDir, "state", "identity.json")
	before, err := os.ReadFile(identity)
	if err != nil || registrations.Load() != 1 {
		t.Fatalf("registered %d times, read identity: %v", registrations.Load(), err)
	}
	return func() {
		run("", "/bin/sh", installer, "uninstall")
		after, err := os.ReadFile(identity)
		if err != nil || !bytes.Equal(before, after) {
			t.Fatal("identity lost at uninstall")
		}
		if _, err := os.Lstat(bin); !os.IsNotExist(err) {
			t.Fatal("agent program still installed")
		}
	}
}

// An interrupted trial can leave both the installer lock and an unexecutable
// main binary. The independent supervisor must recover without running it.
func checkContainerRecovery(t *testing.T) {
	t.Helper()
	dir := containerAgentDir
	bin, helper := filepath.Join(dir, "viorka-agent"), filepath.Join(dir, containerSupervisor)
	journal := filepath.Join(dir, ".agent-update.json")
	lock := filepath.Join(dir, ".install-lock")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	run := func(action string, ok bool) {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), helper, "container-service", action).CombinedOutput()
		if (err == nil) != ok {
			t.Fatalf("recovery %s: %s, %v", action, out, err)
		}
	}
	digest := filepath.Join(dir, ".agent-service-sha256")
	original, err := os.ReadFile(digest)
	must(err)
	must(os.WriteFile(digest, []byte(strings.Repeat("0", 64)), 0600))
	run("start", false)
	must(os.WriteFile(digest, original, 0600))
	must(os.Symlink("unrelated", lock))
	run("start", false)
	must(os.Remove(lock))
	must(os.Symlink(filepath.Base(journal), lock))
	run("start", false)
	must(os.Remove(lock)) // A missing journal must not cause lock removal.
	must(os.Rename(bin, bin+".previous"))
	must(os.WriteFile(bin, []byte("invalid executable"), 0700))
	for _, tc := range []struct{ phase, want string }{
		{"trial", "update_rolled_back"}, {"restoring", "update_rolled_back"}, {"pending", "update_failed"},
	} {
		receipt := fmt.Sprintf(`{"task":"test","node":"fixture","target":{"version":"v99.0.0","sha256":"%s"},"deadline":"2000-01-01T00:00:00Z","phase":"%s"}`, strings.Repeat("a", 64), tc.phase)
		must(os.WriteFile(journal, []byte(receipt), 0600))
		must(os.Symlink(filepath.Base(journal), lock))
		run("start", true)
		deadline := time.Now().Add(10 * time.Second)
		for {
			_, err := os.Lstat(lock)
			if os.IsNotExist(err) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("recovery did not release the installer lock")
			}
			time.Sleep(100 * time.Millisecond)
		}
		data, err := os.ReadFile(journal)
		must(err)
		if !bytes.Contains(data, []byte(`"phase":"`+tc.want+`"`)) {
			t.Fatalf("unexpected recovery result for %s: %s", tc.phase, data)
		}
		assertContainerAgent(t)
		run("stop", true)
	}
}

func assertContainerAgent(t *testing.T) {
	t.Helper()
	lease, err := containerLease(containerAgentDir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	pid, err := containerPID(lease)
	if err != nil {
		t.Fatal(err)
	}
	name, err := containerAgentName()
	if err != nil {
		t.Fatal(err)
	}
	if err := containerImage(containerAgentDir, name, pid); err != nil {
		t.Fatal(err)
	}
	if name == containerSupervisor && !containerWorkerReady(containerAgentDir, pid) {
		t.Fatal("supervisor is missing its ready Agent child")
	}
	if sid, err := unix.Getsid(pid); err != nil || sid != pid {
		t.Fatalf("Agent not in a detached session: sid %d, pid %d: %v", sid, pid, err)
	}
	proc := fmt.Sprintf("/proc/%d/", pid)
	status, err := os.ReadFile(proc + "status")
	if err != nil || !bytes.Contains(status, []byte("NoNewPrivs:\t1\n")) || !bytes.Contains(status, []byte("Umask:\t0077\n")) {
		t.Fatalf("missing Agent process restrictions: %v", err)
	}
	info, err := os.ReadFile(proc + "fdinfo/3")
	if err != nil {
		t.Fatal(err)
	}
	_, flags, ok := strings.Cut(string(info), "flags:")
	var mode uint
	if _, err := fmt.Sscanf(flags, "%o", &mode); err != nil || !ok || mode&syscall.O_CLOEXEC == 0 {
		t.Fatalf("Agent lease can leak to child processes: %s", info)
	}
}

// Simulate a child that exits before logging in the disposable container.
// The controller must log the exit status without relaying arbitrary stderr.
func checkContainerStartFailure(t *testing.T, bin string) {
	t.Helper()
	name, err := containerAgentName()
	if err != nil {
		t.Fatal(err)
	}
	if name == containerSupervisor {
		bin = filepath.Join(containerAgentDir, containerSupervisor)
	}
	controller := bin + ".controller"
	if err := os.Rename(bin, controller); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Rename(controller, bin); err != nil {
			t.Fatal(err)
		}
	}()
	log := filepath.Join(containerAgentDir, "container.log")
	if err := os.Remove(log); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho private-output >&2\nexit 42\n"), 0700); err != nil {
		t.Fatal(err)
	}
	out, err := exec.CommandContext(t.Context(), controller, "container-service", "start").CombinedOutput()
	if err == nil || !bytes.Contains(out, []byte("exit status 42")) {
		t.Fatalf("unexpected startup result: %s, %v", out, err)
	}
	data, err := os.ReadFile(log)
	if err != nil || !bytes.Contains(data, []byte("exit status 42")) || bytes.Contains(append(data, out...), []byte("private-output")) {
		t.Fatalf("missing or unsafe startup diagnostic: %v", err)
	}
}

// Run with release binaries mounted in a disposable container without init.
func TestContainerEngineLifecycle(t *testing.T) {
	if os.Getenv("VIORKA_DISPOSABLE_CONTAINER_TEST") != "yes" {
		t.Skip("requires a disposable root container")
	}
	m := NewManaged()
	if !m.container || !m.supported() {
		t.Fatal("container management unavailable")
	}
	var uninstall func()
	if installer := os.Getenv("VIORKA_TEST_INSTALLER"); installer != "" {
		uninstall = installContainerAgent(t, installer, os.Getenv("VIORKA_TEST_AGENT_BINARY"))
	}
	for _, engine := range []struct{ name, env string }{{"realm", "VIORKA_TEST_REALM"}, {"xray", "VIORKA_TEST_XRAY"}, {"sing-box", "VIORKA_TEST_SINGBOX"}} {
		t.Run(engine.name, func(t *testing.T) {
			source := os.Getenv(engine.env)
			if source == "" {
				t.Skipf("requires %s", engine.env)
			}
			dir := filepath.Join(m.root, engine.name)
			if _, err := os.Lstat(dir); !os.IsNotExist(err) {
				t.Fatal("expected fresh engine directory")
			}
			m.download = func(ctx context.Context, _ v1.EngineRelease, dir string, _ string) (string, error) {
				path := filepath.Join(dir, "fixture-binary")
				return path, copyEngineBinary(ctx, path, source)
			}
			c := v1.EngineCommand{Name: engine.name, Version: v1.EngineMinimumVersion(engine.name), Revision: 1, RunIntent: "stopped"}
			execute := func(op string, command v1.EngineCommand, want string) {
				t.Helper()
				ctx, d := TrackDiagnostics(t.Context(), nil)
				r, err := m.Execute(ctx, "test-"+engine.name, op, command)
				if err != nil || r.ErrorCode != "" || r.Status != want {
					t.Fatalf("%s: %+v %v %+v", op, r, err, d.Result(r.ErrorCode))
				}
			}
			execute("engine.install", installFixtureCommand(t, c), "installed")
			target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "through engine") }))
			defer target.Close()
			address := target.Listener.Addr().(*net.TCPAddr)
			free, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			entry := free.Addr().(*net.TCPAddr)
			free.Close()
			s := &v1.EngineService{ID: "local", Name: "local", Enabled: true, ListenHost: "127.0.0.1", ListenPort: uint64(entry.Port)}
			endpoint := "http://" + entry.String()
			transport := &http.Transport{}
			defer transport.CloseIdleConnections()
			if engine.name == "realm" {
				s.TargetHost, s.TargetPort = "127.0.0.1", uint64(address.Port)
			} else {
				s.Protocol, s.Username, s.Password = "http", "fixture", "fixture-password"
				transport.Proxy = http.ProxyURL(&url.URL{Scheme: "http", Host: entry.String(), User: url.UserPassword(s.Username, s.Password)})
				endpoint = target.URL
			}
			c.Revision++
			c.Services = []*v1.EngineService{s}
			c.RunIntent = "running"
			execute("engine.apply", c, "running")
			c.Services = nil
			c.Revision++
			execute("engine.stop", c, "stopped")
			c.Revision++
			execute("engine.start", c, "running")
			m = NewManaged() // A fresh Agent can inspect and stop the detached process.
			status, code := m.recoveryStatus(t.Context(), engine.name)
			if status != "running" || code != "" {
				t.Fatal(status, code)
			}
			if uninstall != nil {
				uninstall()
				uninstall = nil
			}
			client := http.Client{Timeout: 3 * time.Second, Transport: transport}
			resp, err := client.Get(endpoint)
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil || string(body) != "through engine" {
				t.Fatalf("forwarded response %q, %v", body, err)
			}
			if err := m.UninstallLocal(t.Context(), engine.name, true); err != nil {
				t.Fatal(err)
			}
		})
	}
	if uninstall != nil {
		uninstall()
	}

}

func TestContainerDetectionWithoutMarkers(t *testing.T) {
	const private = "pid:[4026532209]"
	const initial = "pid:[4026531836]"
	for _, tc := range []struct {
		name, init, self string
		private          bool
	}{
		{"missing", "", "", false},
		{"initial", initial, initial, false},
		{"missing-self", private, "", false},
		{"different", private, "pid:[4026532210]", false},
		{"invalid", "pid:[invalid]", "pid:[invalid]", false},
		{"container", private, private, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			for proc, target := range map[string]string{"1": tc.init, "self": tc.self} {
				if target == "" {
					continue
				}
				dir := filepath.Join(root, "proc", proc, "ns")
				if err := os.MkdirAll(dir, 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, filepath.Join(dir, "pid")); err != nil {
					t.Fatal(err)
				}
			}
			if privatePIDNamespace(root) != tc.private {
				t.Fatal("unexpected PID namespace detection")
			}
			want := ""
			if tc.private && supportsPIDFD() {
				want = "container"
			}
			if got := serviceManager(root); got != want {
				t.Fatalf("manager = %q, want %q", got, want)
			}
		})
	}
}
