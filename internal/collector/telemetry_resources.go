package collector

import (
	"context"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

// Resource counters are collected at the full cadence. Never expose membership
// paths (which can contain container IDs and service names) on the wire.
func sampleResources(ctx context.Context, m *Metrics, mounts string) *v1.TelemetryResources {
	r := &v1.TelemetryResources{}
	if data, err := m.read(ctx, "self/statm"); err == nil {
		fields := strings.Fields(data)
		if len(fields) >= 2 {
			pages, err := strconv.ParseUint(fields[1], 10, 63)
			size := uint64(os.Getpagesize())
			if err == nil && pages <= math.MaxInt64/size {
				rss := pages * size
				r.AgentRssBytes = &rss
			}
		}
	}
	member, err := m.read(ctx, "self/cgroup")
	if group, ok := unifiedGroup(member); err == nil && ok {
		initData, _ := m.read(ctx, "1/cgroup")
		initGroup, _ := unifiedGroup(initData)
		if root, point := cgroupMount(mounts, group); point != "" {
			r.Memory, r.NodeMemory = cgroupBudgets(ctx, point, root, group, initGroup, "memory")
			r.Pids, r.NodePids = cgroupBudgets(ctx, point, root, group, initGroup, "pids")
		}
	}
	if r.AgentRssBytes == nil && r.Memory == nil && r.Pids == nil {
		return nil
	}
	return r
}

func unifiedGroup(data string) (string, bool) {
	for line := range strings.SplitSeq(data, "\n") {
		if group, ok := strings.CutPrefix(line, "0::"); ok && len(group) <= 4096 && filepath.IsAbs(group) && filepath.Clean(group) == group {
			return group, true
		}
	}
	return "", false
}
func underGroup(group, root string) bool {
	return group != "" && (root == "/" || group == root || strings.HasPrefix(group, root+"/"))
}

// Prefer the broadest visible mount to include ancestor limits. Paths in
// mountinfo and /proc/*/cgroup are interpreted in the reader's namespaces.
func cgroupMount(mounts, group string) (root, point string) {
	for line := range strings.SplitSeq(mounts, "\n") {
		before, after, ok := strings.Cut(line, " - cgroup2 ")
		if !ok || after == "" {
			continue
		}
		fields := strings.Fields(before)
		if len(fields) < 6 {
			continue
		}
		r, err := mountPath(fields[3])
		p, pathErr := mountPath(fields[4])
		if err == nil && pathErr == nil && underGroup(group, r) && (point == "" || len(r) < len(root)) {
			root, point = r, p
		}
	}
	return root, point
}

var errInvalidCgroupCounter = errors.New("invalid cgroup counter")

// The kernel implements these as small text files. A missing max at the root
// or a non-delegated controller is normal. Other read failures make the
// effective limit unknown.
func cgroupCounter(path string, allowMax bool) (*uint64, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 33))
	if err != nil {
		return nil, err
	}
	if len(data) > 32 {
		return nil, errInvalidCgroupCounter
	}
	raw := strings.TrimSpace(string(data))
	if allowMax && raw == "max" {
		return nil, nil
	}
	n, err := strconv.ParseUint(raw, 10, 63)
	if err != nil {
		return nil, err
	}
	return &n, nil
}

// Keep the visible node quota too when a tighter service or subgroup limit
// governs the Agent. Current usage always comes from the owner of its limit.
func cgroupBudgets(ctx context.Context, point, root, group, initGroup, controller string) (effective, node *v1.TelemetryCgroupBudget) {
	type budget struct {
		group string
		max   *uint64
	}
	var selected, nodeLimit budget
	for depth := 0; ; depth++ {
		if depth >= 64 || ctx.Err() != nil {
			return nil, nil
		}
		dir := filepath.Join(point, strings.TrimPrefix(group, root))
		maximum, err := cgroupCounter(filepath.Join(dir, controller+".max"), true)
		if err != nil && !os.IsNotExist(err) {
			return nil, nil
		}
		if err == nil {
			if selected.group == "" || maximum != nil && (selected.max == nil || *maximum <= *selected.max) {
				selected = budget{group, maximum}
			}
			if underGroup(initGroup, group) && maximum != nil && (nodeLimit.max == nil || *maximum <= *nodeLimit.max) {
				nodeLimit = budget{group, maximum}
			}
		}
		if group == root {
			break
		}
		group = filepath.Dir(group)
	}
	read := func(b budget) *v1.TelemetryCgroupBudget {
		if b.group == "" {
			return nil
		}
		dir := filepath.Join(point, strings.TrimPrefix(b.group, root))
		current, err := cgroupCounter(filepath.Join(dir, controller+".current"), false)
		if err != nil {
			return nil
		}
		scope := "group"
		switch {
		case underGroup(initGroup, b.group):
			scope = "node"
		case strings.HasSuffix(b.group, ".service"), strings.Contains(b.group, ".service/"):
			scope = "service"
		}
		return &v1.TelemetryCgroupBudget{Scope: scope, Current: *current, Max: b.max}
	}
	effective = read(selected)
	if effective != nil && nodeLimit.group != selected.group {
		node = read(nodeLimit)
	}
	return effective, node
}
