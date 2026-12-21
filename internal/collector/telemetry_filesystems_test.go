package collector

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func collectTelemetryCapacity(ctx context.Context, data string, stat telemetryFilesystemStat) (uint64, uint64, uint64, error) {
	mounts, err := parseFilesystemMounts(data, true)
	if err != nil {
		return 0, 0, 0, err
	}
	return sumTelemetryCapacity(ctx, mounts, stat)
}

func TestTelemetryMountsFallback(t *testing.T) {
	m, write := fixtureMetrics(t)
	if err := os.MkdirAll(filepath.Join(m.root, "self"), 0700); err != nil {
		t.Fatal(err)
	}
	full := NewTelemetryFull()
	full.source = m
	full.disk.source = m
	full.stat = func(p string) (filesystemCapacity, error) {
		switch p {
		case "/":
			return capacityFromBlocks("root", 100, 30, 20, 4096)
		case "/data disk":
			return capacityFromBlocks("data", 50, 25, 25, 4096)
		default:
			t.Fatalf("unexpected stat of %q", p)
			return filesystemCapacity{}, nil
		}
	}
	write("mounts", "overlay / overlay rw 0 0\n/dev/vdb /data\\040disk ext4 rw 0 0\nserver:/share /remote nfs4 rw 0 0\n")
	for _, data := range []string{"", "broken\n", strings.Repeat("x", 262145)} {
		if data != "" {
			write("self/mountinfo", data)
		}
		sample, err := full.SampleWithResources(t.Context(), time.Now(), true)
		if err != nil || sample.DiskTotal == nil || sample.DiskUsed == nil || sample.DiskAvailable == nil || *sample.DiskTotal != 150*4096 || *sample.DiskUsed != 95*4096 || *sample.DiskAvailable != 45*4096 || slices.Contains(sample.Errors, "disk_unavailable") {
			t.Fatalf("mountinfo bytes=%d: %+v %v", len(data), sample, err)
		}
	}
}

func TestTelemetryMountFallbackLimits(t *testing.T) {
	for _, data := range []string{
		"bad line\n",
		"/dev/vda /data/../remote ext4 rw 0 0\n",
		strings.Repeat("/dev/vda /data ext4 rw 0 0\n", 129),
		strings.Repeat("tmpfs /tmp tmpfs rw 0 0\n", 4097),
		strings.Repeat("x", 262145),
	} {
		if _, err := parseFilesystemMounts(data, false); err == nil {
			t.Fatalf("accepted invalid mount table of %d bytes", len(data))
		}
	}
}

func TestTelemetryMountAliases(t *testing.T) {
	data := mountLine(1, "8:1", "/", "ext4") + mountLine(2, "8:2", "/bad", "xfs") + mountLine(3, "8:2", "/good", "xfs")
	total, _, _, err := collectTelemetryCapacity(t.Context(), data, func(p string) (filesystemCapacity, error) {
		if p == "/bad" {
			return filesystemCapacity{}, os.ErrPermission
		}
		return capacityFromBlocks(p, 100, 50, 40, 1)
	})
	if err != nil || total != 200 {
		t.Fatal(total, err)
	}
	_, _, _, err = collectTelemetryCapacity(t.Context(), data, func(p string) (filesystemCapacity, error) {
		if p != "/" {
			return filesystemCapacity{}, os.ErrPermission
		}
		return capacityFromBlocks(p, 100, 50, 40, 1)
	})
	if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("lost device error: %v", err)
	}
}

func TestTelemetryOverlayBackingAndIndependentDevices(t *testing.T) {
	data := mountLine(1, "0:1", "/", "overlay") + mountLine(2, "8:2", "/data", "ext4") + mountLine(3, "8:3", "/other", "xfs")
	for _, tc := range []struct{ free, want uint64 }{{50, 200}, {40, 300}} {
		total, _, _, err := collectTelemetryCapacity(t.Context(), data, func(p string) (filesystemCapacity, error) {
			if p == "/" {
				return capacityFromBlocks(p, 100, tc.free, 30, 1)
			}
			return capacityFromBlocks(p, 100, 50, 30, 1)
		})
		if err != nil || total != tc.want {
			t.Fatal(total, err)
		}
	}
}

func TestTelemetryNoDiskIsUnavailable(t *testing.T) {
	for _, kind := range []string{"nfs4", "autofs", "tmpfs", "fuse.sshfs", "cifs"} {
		_, _, _, err := collectTelemetryCapacity(t.Context(), mountLine(1, "0:1", "/", kind), func(p string) (filesystemCapacity, error) {
			t.Fatalf("probed %s", kind)
			return filesystemCapacity{}, nil
		})
		if err == nil {
			t.Fatalf("%s reported zero capacity as valid", kind)
		}
	}
}

// A container can see its outer mount table even though "/" is already
// rooted in the volume listed as /home/container in that table.
func TestTelemetryRemappedContainerRoot(t *testing.T) {
	data := mountLine(1, "0:4218", "/", "overlay") +
		mountLine(2, "254:3", "/home/container", "ext4") +
		mountLine(3, "254:3", "/etc/resolv.conf", "ext4") +
		mountLine(4, "254:3", "/etc/hostname", "ext4") +
		mountLine(5, "254:3", "/etc/hosts", "ext4")
	var paths []string
	total, used, available, err := collectTelemetryCapacity(t.Context(), data, func(p string) (filesystemCapacity, error) {
		paths = append(paths, p)
		switch p {
		case "/":
			value, err := capacityFromBlocks("root", 825964677, 569882035, 536321270, 4096)
			value.device = "254:3"
			return value, err
		case "/home/container":
			return filesystemCapacity{}, os.ErrNotExist
		default:
			return filesystemCapacity{}, errNotFilesystemDirectory
		}
	})
	if err != nil || total != 3383151316992 || used != 1048914501632 || available != 2196771921920 || !slices.Equal(paths, []string{"/"}) {
		t.Fatalf("got %d/%d/%d, paths %v: %v", total, used, available, paths, err)
	}
}
