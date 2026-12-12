package collector

import (
	"encoding/binary"
	"fmt"
	"net"
	"os"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

type windowsHost struct{}

func init() { systemMetrics = windowsHost{} }

var (
	kernel          = windows.NewLazySystemDLL("kernel32.dll")
	systemTimes     = kernel.NewProc("GetSystemTimes")
	memoryStatus    = kernel.NewProc("GlobalMemoryStatusEx")
	performanceInfo = kernel.NewProc("K32GetPerformanceInfo")
	ipHelper        = windows.NewLazySystemDLL("iphlpapi.dll")
	tcpTable        = ipHelper.NewProc("GetExtendedTcpTable")
	udpTable        = ipHelper.NewProc("GetExtendedUdpTable")
)

func (windowsHost) cpu() ([]uint64, error) {
	var idle, kernel, user uint64
	ok, _, err := systemTimes.Call(uintptr(unsafe.Pointer(&idle)), uintptr(unsafe.Pointer(&kernel)), uintptr(unsafe.Pointer(&user)))
	if ok == 0 {
		return nil, err
	}
	if kernel < idle {
		return nil, fmt.Errorf("invalid kernel time")
	}
	return []uint64{user, kernel - idle, 0, idle}, nil
}

func (windowsHost) memory() (uint64, uint64, uint64, uint64, error) {
	var status struct {
		length, load     uint32
		total, available uint64
		rest             [5]uint64
	}
	status.length = uint32(unsafe.Sizeof(status))
	ok, _, err := memoryStatus.Call(uintptr(unsafe.Pointer(&status)))
	if ok == 0 {
		return 0, 0, 0, 0, err
	}
	// Commit limit includes physical memory. Use per-pagefile page counts.
	var data [65536]byte
	var n uint32
	if err := windows.NtQuerySystemInformation(windows.SystemPageFileInformation, unsafe.Pointer(&data[0]), uint32(len(data)), &n); err != nil {
		return 0, 0, 0, 0, err
	}
	var total, used uint64
	for off := uint32(0); off < n; {
		if n > uint32(len(data)) || n-off < 16 {
			return 0, 0, 0, 0, fmt.Errorf("short pagefile record")
		}
		row := data[off:n]
		next := binary.LittleEndian.Uint32(row)
		total += uint64(binary.LittleEndian.Uint32(row[4:]))
		used += uint64(binary.LittleEndian.Uint32(row[8:]))
		if next == 0 {
			break
		}
		if next < 16 || next >= n-off {
			return 0, 0, 0, 0, fmt.Errorf("invalid pagefile offset")
		}
		off += next
	}
	page := uint64(os.Getpagesize())
	return status.total, status.total - status.available, total * page, used * page, nil
}

func (windowsHost) processes() (uint64, error) {
	var data struct {
		length                      uint32
		counters                    [10]uintptr
		handles, processes, threads uint32
	}
	data.length = uint32(unsafe.Sizeof(data))
	ok, _, err := performanceInfo.Call(uintptr(unsafe.Pointer(&data)), uintptr(data.length))
	if ok == 0 {
		return 0, err
	}
	return uint64(data.processes), nil
}

func socketCount(table *windows.LazyProc, class uintptr) (uint64, error) {
	var count uint64
	for _, family := range []uintptr{windows.AF_INET, windows.AF_INET6} {
		var size uint32
		var data []byte
		for {
			var ptr *byte
			if len(data) > 0 {
				ptr = &data[0]
			}
			rc, _, _ := table.Call(uintptr(unsafe.Pointer(ptr)), uintptr(unsafe.Pointer(&size)), 0, family, class, 0)
			if rc == 0 && len(data) >= 4 {
				count += uint64(binary.LittleEndian.Uint32(data))
				break
			}
			if rc != uintptr(windows.ERROR_INSUFFICIENT_BUFFER) || size <= uint32(len(data)) || size > 4<<20 {
				return 0, fmt.Errorf("socket table unavailable (%d)", rc)
			}
			data = make([]byte, min(size+4096, 4<<20))
			size = uint32(len(data))
		}
	}
	return count, nil
}

func (windowsHost) sockets() (uint64, uint64, error) {
	tcp, err := socketCount(tcpTable, 5) // TCP_TABLE_OWNER_PID_ALL includes IPv6.
	if err != nil {
		return 0, 0, err
	}
	udp, err := socketCount(udpTable, 1)
	return tcp, udp, err
}

func (windowsHost) network(devices []net.Interface) (map[string][2]uint64, error) {
	out := make(map[string][2]uint64, len(devices))
	for _, d := range devices {
		row := windows.MibIfRow2{InterfaceIndex: uint32(d.Index)}
		if err := windows.GetIfEntry2Ex(windows.MibIfTableNormal, &row); err != nil {
			return nil, err
		}
		out[d.Name] = [2]uint64{row.InOctets, row.OutOctets}
	}
	return out, nil
}

func (windowsHost) boot() (string, error) {
	var info struct {
		ID       windows.GUID
		Firmware uint32
		Flags    uint64
	}
	var n uint32
	if err := windows.NtQuerySystemInformation(windows.SystemBootEnvironmentInformation, unsafe.Pointer(&info), uint32(unsafe.Sizeof(info)), &n); err != nil {
		return "", err
	}
	if n < 16 || info.ID == (windows.GUID{}) {
		return "", fmt.Errorf("missing boot identifier")
	}
	return strings.ToLower(strings.Trim(info.ID.String(), "{}")), nil
}

func (windowsHost) uptime() (float64, error) { return windows.DurationSinceBoot().Seconds(), nil }

func (windowsHost) load() ([3]float64, error) {
	return [3]float64{}, fmt.Errorf("Windows does not provide Unix load averages")
}

func (windowsHost) release() (string, string, string) {
	v := windows.RtlGetVersion()
	version := fmt.Sprintf("%d.%d.%d", v.MajorVersion, v.MinorVersion, v.BuildNumber)
	return "windows", "Windows " + version, version
}

func (windowsHost) capacity() (filesystemCapacity, error) {
	dir, err := windows.GetWindowsDirectory()
	if err != nil {
		return filesystemCapacity{}, err
	}
	path, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return filesystemCapacity{}, err
	}
	var total, free, available uint64
	if err := windows.GetDiskFreeSpaceEx(path, &available, &total, &free); err != nil {
		return filesystemCapacity{}, err
	}
	return capacityFromBlocks(dir, total, free, available, 1)
}
