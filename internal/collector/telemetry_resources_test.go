package collector

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCgroupV2EffectiveResources(t *testing.T) {
	dir := t.TempDir()
	proc := filepath.Join(dir, "proc")
	mount := filepath.Join(dir, "mounted group")
	write := func(dir, name, data string) {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(proc, "self/cgroup", "0::/guest/services/agent.service\n")
	write(proc, "1/cgroup", "0::/guest/init.scope\n")
	write(proc, "self/statm", "35 7 2 0 0 0 0\n")
	write(mount, "memory.max", "1000")
	write(mount, "memory.current", "750")
	write(mount, "pids.max", "96")
	write(mount, "pids.current", "52")
	write(mount, "services/agent.service/memory.max", "100")
	write(mount, "services/agent.service/memory.current", "35")
	write(mount, "services/agent.service/pids.max", "max")
	write(mount, "services/agent.service/pids.current", "8")
	mountinfo := fmt.Sprintf("64 15 0:3 /guest %s ro - cgroup2 cgroup rw\n", strings.ReplaceAll(mount, " ", `\040`))
	read := func() (string, uint64, uint64) {
		t.Helper()
		r := sampleResources(t.Context(), &Metrics{root: proc}, mountinfo)
		if r.AgentRssBytes == nil || *r.AgentRssBytes != uint64(7*os.Getpagesize()) || r.Pids == nil || r.Pids.Scope != "node" || *r.Pids.Max != 96 || r.Pids.Current != 52 || r.NodePids != nil {
			t.Fatal(r)
		}
		return r.Memory.Scope, *r.Memory.Max, r.Memory.Current
	}
	if scope, max, current := read(); scope != "service" || max != 100 || current != 35 {
		t.Fatal(scope, max, current)
	}
	r := sampleResources(t.Context(), &Metrics{root: proc}, mountinfo)
	if r.NodeMemory == nil || r.NodeMemory.Scope != "node" || *r.NodeMemory.Max != 1000 || r.NodeMemory.Current != 750 {
		t.Fatal(r.NodeMemory)
	}
	write(mount, "services/agent.service/memory.max", "max")
	if scope, max, current := read(); scope != "node" || max != 1000 || current != 750 {
		t.Fatal(scope, max, current)
	}
	write(mount, "memory.max", "malformed")
	r = sampleResources(t.Context(), &Metrics{root: proc}, mountinfo)
	if r.Memory != nil || r.Pids == nil || r.AgentRssBytes == nil {
		t.Fatal("invalid limit became usable", r)
	}
	write(proc, "self/cgroup", "0::/guest/../../private")
	r = sampleResources(t.Context(), &Metrics{root: proc}, mountinfo)
	if r.Memory != nil || r.Pids != nil {
		t.Fatal("accepted unmappable membership", r)
	}
}
func TestCgroupPrivateNamespaceRoot(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "memory.max"), []byte("max"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "memory.current"), []byte("0"), 0600); err != nil {
		t.Fatal(err)
	}
	r, node := cgroupBudgets(t.Context(), dir, "/", "/", "/", "memory")
	if r == nil || r.Max != nil || r.Current != 0 || r.Scope != "node" || node != nil {
		t.Fatal(r, node)
	}
}

func BenchmarkCPUWithInterruptCounters(b *testing.B) {
	s := "cpu 1 2 3 4 5 6 7 8\ncpu0 1 2 3 4 5 6 7 8\nintr 42" + strings.Repeat(" 0", 4096) + "\n"
	b.ReportAllocs()
	for b.Loop() {
		if _, cores, err := parseCPU(s); err != nil || cores != 1 {
			b.Fatal(cores, err)
		}
	}
}
