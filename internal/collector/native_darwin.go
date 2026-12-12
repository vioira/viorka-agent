package collector

import (
	"fmt"
	"os"
	"strings"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
	"golang.org/x/sys/unix"
)

const interfaceList = unix.NET_RT_IFLIST2
const interfaceInfo = unix.RTM_IFINFO2

func interfaceBytesOffset([]byte) int {
	var h unix.IfMsghdr2
	return int(unsafe.Offsetof(h.Data) + unsafe.Offsetof(h.Data.Ibytes))
}

// Retain a single send right to the host port for the process lifetime.
type machHost struct {
	port       uint32
	statistics func(uint32, int32, *uint32, *uint32) int32
}

var mach = sync.OnceValues(func() (machHost, error) {
	var h machHost
	lib, err := purego.Dlopen("/usr/lib/libSystem.B.dylib", purego.RTLD_NOW)
	if err != nil {
		return h, err
	}
	self, err := purego.Dlsym(lib, "mach_host_self")
	if err != nil {
		return h, err
	}
	stat, err := purego.Dlsym(lib, "host_statistics")
	if err != nil {
		return h, err
	}
	var port func() uint32
	purego.RegisterFunc(&port, self)
	purego.RegisterFunc(&h.statistics, stat)
	h.port = port()
	return h, nil
})

func machCounters(flavor int32) ([32]uint32, error) {
	var data [32]uint32
	h, err := mach()
	if err != nil {
		return data, err
	}
	count := uint32(len(data))
	if status := h.statistics(h.port, flavor, &data[0], &count); status != 0 || count < 4 {
		return data, fmt.Errorf("host_statistics(%d): %d", flavor, status)
	}
	return data, nil
}

func (bsdHost) cpu() ([]uint64, error) {
	v, err := machCounters(3) // HOST_CPU_LOAD_INFO: user, system, idle, nice
	return []uint64{uint64(v[0]), uint64(v[1]), uint64(v[3]), uint64(v[2])}, err
}

func (bsdHost) memory() (uint64, uint64, uint64, uint64, error) {
	total, err := unix.SysctlUint64("hw.memsize")
	if err != nil {
		return 0, 0, 0, 0, err
	}
	v, err := machCounters(2) // HOST_VM_INFO
	if err != nil {
		return 0, 0, 0, 0, err
	}
	available := (uint64(v[0]) + uint64(v[2])) * uint64(os.Getpagesize())
	swap, err := unix.SysctlRaw("vm.swapusage")
	if err != nil || len(swap) != 32 {
		return 0, 0, 0, 0, fmt.Errorf("invalid vm.swapusage: %v", err)
	}
	return total, total - available, nativeEndian.Uint64(swap), nativeEndian.Uint64(swap[16:]), nil
}

func (bsdHost) boot() (string, error) {
	id, err := unix.Sysctl("kern.bootsessionuuid")
	return strings.ToLower(id), err
}

func (bsdHost) release() (string, string, string) {
	version, err := unix.Sysctl("kern.osproductversion")
	if err != nil || len(version) > 64 || version == "" {
		return "", "", ""
	}
	return "darwin", "macOS " + version, version
}

func (bsdHost) processes() (uint64, error) {
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	return uint64(len(procs)), err
}
