package collector

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"unicode"
)

type filesystemCapacity struct {
	identity, device       string
	total, used, available uint64
}
type telemetryFilesystemStat func(string) (filesystemCapacity, error)

func capacityFromBlocks(identity string, blocks, free, available, size uint64) (filesystemCapacity, error) {
	if identity == "" || size == 0 || blocks == 0 || free > blocks || available > free || blocks > math.MaxInt64/size {
		return filesystemCapacity{}, fmt.Errorf("invalid filesystem capacity")
	}
	return filesystemCapacity{identity: identity, total: blocks * size, used: (blocks - free) * size, available: available * size}, nil
}

func (t *TelemetryFull) collectCapacity(ctx context.Context, data string, err error) (uint64, uint64, uint64, error) {
	var mounts []filesystemMount
	if err == nil {
		mounts, err = parseFilesystemMounts(data, true)
	}
	if err != nil {
		data, err = t.source.read(ctx, "mounts")
		if err != nil {
			return 0, 0, 0, err
		}
		mounts, err = parseFilesystemMounts(data, false)
		if err != nil {
			return 0, 0, 0, err
		}
	}
	return sumTelemetryCapacity(ctx, mounts, t.stat)
}

func sumTelemetryCapacity(ctx context.Context, mounts []filesystemMount, stat telemetryFilesystemStat) (uint64, uint64, uint64, error) {
	devices, ids, sources, points := map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]bool{}
	failed := map[string]error{}
	var total, used, available uint64
	var overlay filesystemCapacity
	count := 0
	for _, mount := range mounts {
		if err := ctx.Err(); err != nil {
			return 0, 0, 0, err
		}
		if devices[mount.device] || (mount.kind == "btrfs" && sources[mount.source]) {
			continue
		}
		value, e := stat(mount.point)
		if errors.Is(e, errNotFilesystemDirectory) {
			continue
		}
		if e != nil {
			// Another bind mount may still expose the complete filesystem.
			failed[mount.device] = e
			continue
		}
		if value.identity == "" || len(value.identity) > 256 || strings.IndexFunc(value.identity, unicode.IsControl) >= 0 || value.total == 0 || value.total > math.MaxInt64 || value.used > value.total || value.available > value.total-value.used {
			return 0, 0, 0, fmt.Errorf("invalid filesystem observation")
		}
		// In a remapped container, the visible root may already be the
		// bind volume listed at an inaccessible outer path in mountinfo.
		if value.device == "" {
			value.device = mount.device
		}
		seen := devices[value.device]
		delete(failed, mount.device)
		delete(failed, value.device)
		devices[mount.device], devices[value.device] = true, true
		if mount.kind == "btrfs" {
			sources[mount.source] = true
		}
		if seen || ids[value.identity] {
			continue
		}
		ids[value.identity] = true
		if points[mount.point] {
			return 0, 0, 0, fmt.Errorf("ambiguous mount point")
		}
		points[mount.point] = true
		// A container overlay can have a synthetic fsid but expose the exact
		// counters of a bind-mounted backing disk. Only fold one such view.
		if (mount.kind == "overlay" || mount.kind == "overlayfs") && strings.HasPrefix(value.device, "0:") {
			overlay = value
		} else if overlay.total != 0 && !strings.HasPrefix(value.device, "0:") &&
			overlay.total == value.total && overlay.used == value.used && overlay.available == value.available {
			overlay = filesystemCapacity{}
			continue
		}
		if value.total > math.MaxInt64-total {
			return 0, 0, 0, fmt.Errorf("filesystem aggregate overflow")
		}
		total += value.total
		used += value.used
		available += value.available
		count++
		if count > 32 {
			return 0, 0, 0, fmt.Errorf("filesystem budget exceeded")
		}
	}
	if err := ctx.Err(); err != nil {
		return 0, 0, 0, err
	}
	for _, err := range failed {
		return 0, 0, 0, err
	}
	if total == 0 {
		return 0, 0, 0, fmt.Errorf("no local filesystem capacity")
	}
	return total, used, available, nil
}
