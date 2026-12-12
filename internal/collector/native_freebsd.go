package collector

import (
	"crypto/sha256"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

const interfaceList = unix.NET_RT_IFLISTL
const interfaceInfo = unix.RTM_IFINFO

func interfaceBytesOffset(msg []byte) int {
	// if_msghdrl.ifm_data_off points at the current if_data (not the
	// compatibility layout). ifi_ibytes follows baudrate and five counters.
	off := int(nativeEndian.Uint16(msg[18:]))
	if off < 20 {
		return -1
	}
	return off + 64
}

func (bsdHost) cpu() ([]uint64, error) {
	raw, err := unix.SysctlRaw("kern.cp_time")
	if err != nil || len(raw) != 40 {
		return nil, fmt.Errorf("invalid kern.cp_time: %v", err)
	}
	// CP_USER, CP_NICE, CP_SYS, CP_INTR, CP_IDLE
	return []uint64{nativeEndian.Uint64(raw), nativeEndian.Uint64(raw[8:]), nativeEndian.Uint64(raw[16:]), nativeEndian.Uint64(raw[32:]), 0, nativeEndian.Uint64(raw[24:])}, nil
}

func (bsdHost) memory() (uint64, uint64, uint64, uint64, error) {
	total, err := unix.SysctlUint64("hw.physmem")
	if err != nil {
		return 0, 0, 0, 0, err
	}
	var available, swap, used uint64
	page := uint64(os.Getpagesize())
	for _, field := range []string{"v_free_count", "v_inactive_count", "v_laundry_count"} {
		n, err := unix.SysctlUint32("vm.stats.vm." + field)
		if err != nil {
			return 0, 0, 0, 0, err
		}
		available += uint64(n) * page
	}
	n, err := unix.SysctlUint32("vm.nswapdev")
	if err != nil || n > 128 {
		return 0, 0, 0, 0, fmt.Errorf("invalid swap device count: %v", err)
	}
	for i := 0; i < int(n); i++ {
		raw, err := unix.SysctlRaw("vm.swap_info", i)
		if err != nil || len(raw) < 28 || nativeEndian.Uint32(raw) != 2 {
			return 0, 0, 0, 0, fmt.Errorf("invalid xswdev: %v", err)
		}
		swap += uint64(nativeEndian.Uint32(raw[20:])) * page
		used += uint64(nativeEndian.Uint32(raw[24:])) * page
	}
	return total, total - available, swap, used, nil
}

func (bsdHost) boot() (string, error) {
	tv, err := unix.SysctlTimeval("kern.boottime")
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(fmt.Appendf(nil, "freebsd:%d:%d", tv.Sec, tv.Usec))
	return fmt.Sprintf("%x-%x-%x-%x-%x", sum[:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16]), nil
}

func (bsdHost) release() (string, string, string) {
	version, err := unix.Sysctl("kern.osrelease")
	if err != nil || version == "" || len(version) > 64 {
		return "", "", ""
	}
	return "freebsd", "FreeBSD " + version, version
}

func (bsdHost) processes() (uint64, error) {
	// KERN_PROC_PROC returns one kinfo_proc per process, excluding threads.
	data, err := unix.SysctlRaw("kern.proc.proc", 0)
	if err != nil {
		return 0, err
	}
	var n uint64
	for len(data) > 0 {
		if len(data) < 4 {
			return 0, fmt.Errorf("short kinfo_proc")
		}
		size := int(nativeEndian.Uint32(data))
		if size < 4 || size > len(data) {
			return 0, fmt.Errorf("invalid kinfo_proc")
		}
		data = data[size:]
		n++
	}
	return n, nil
}
