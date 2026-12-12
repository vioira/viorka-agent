package collector

import (
	"context"
	"net"
	"runtime"
	"strconv"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

// Host counters use the same sampling, reset detection and accounting path as
// procfs. Linux fixtures set only Metrics.root, even on other test hosts.
type nativeMetrics interface {
	cpu() ([]uint64, error) // idle is element 3
	memory() (total, used, swap, swapUsed uint64, err error)
	sockets() (uint64, uint64, error)
	uptime() (float64, error)
	boot() (string, error)
	network([]net.Interface) (map[string][2]uint64, error)
	release() (string, string, string)
	load() ([3]float64, error)
	processes() (uint64, error)
	capacity() (filesystemCapacity, error)
}

var systemMetrics nativeMetrics

func hostInterfaces() ([]net.Interface, error) {
	devices, err := net.Interfaces()
	// Windows aliases can contain spaces, commas or non-ASCII characters.
	// The protocol selects interfaces by an ASCII identifier, never a label.
	if runtime.GOOS == "windows" {
		for i, d := range devices {
			devices[i].Name = "if" + strconv.Itoa(d.Index)
			if d.Flags&net.FlagLoopback != 0 {
				devices[i].Name = "lo"
			}
		}
	}
	return devices, err
}

func (m *Metrics) cpuCounters(ctx context.Context) ([]uint64, error) {
	if m.host != nil {
		return m.host.cpu()
	}
	data, err := m.read(ctx, "stat")
	if err != nil {
		return nil, err
	}
	cpu, _, err := parseCPU(data)
	return cpu, err
}

func (m *Metrics) memoryCounters(ctx context.Context) (uint64, uint64, uint64, uint64, error) {
	if m.host != nil {
		return m.host.memory()
	}
	data, err := m.read(ctx, "meminfo")
	if err != nil {
		return 0, 0, 0, 0, err
	}
	return parseTelemetryMemory(data)
}

func (m *Metrics) bootIdentity(ctx context.Context) (string, error) {
	if m.host != nil {
		return m.host.boot()
	}
	return m.read(ctx, "sys/kernel/random/boot_id")
}

func (m *Metrics) networkCounters(ctx context.Context, devices []net.Interface) (map[string][2]uint64, error) {
	if m.host != nil {
		return m.host.network(devices)
	}
	data, err := m.read(ctx, "net/dev")
	if err != nil {
		return nil, err
	}
	return parseNetworkCounters(data, true)
}

func (m *Metrics) sampleNativeFull(f *v1.TelemetryFull) {
	f.OSID, f.OSName, f.OSVersion = m.host.release()
	if f.OSName == "" {
		f.Errors = append(f.Errors, "os_unavailable")
	}
	if load, err := m.host.load(); err == nil {
		f.Load1, f.Load5, f.Load15 = &load[0], &load[1], &load[2]
	} else {
		f.Errors = append(f.Errors, "load_unavailable")
	}
	if count, err := m.host.processes(); err == nil && count > 0 && count <= 65536 {
		f.Processes = &count
	} else {
		f.Errors = append(f.Errors, "processes_unavailable")
	}
	if disk, err := m.host.capacity(); err == nil {
		f.DiskTotal, f.DiskUsed, f.DiskAvailable = &disk.total, &disk.used, &disk.available
	} else {
		f.Errors = append(f.Errors, "disk_unavailable")
	}
	// No whole-device I/O baseline equivalent to Linux diskstats on these hosts.
	f.Errors = append(f.Errors, "disk_io_unavailable")
}
