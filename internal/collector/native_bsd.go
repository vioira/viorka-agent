//go:build darwin || freebsd

package collector

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"time"

	"golang.org/x/net/route"
	"golang.org/x/sys/unix"
)

type bsdHost struct{}

func init() { systemMetrics = bsdHost{} }

var nativeEndian = binary.NativeEndian

func (bsdHost) uptime() (float64, error) {
	tv, err := unix.SysctlTimeval("kern.boottime")
	if err != nil {
		return 0, err
	}
	return time.Since(time.Unix(tv.Unix())).Seconds(), nil
}

func (bsdHost) sockets() (uint64, uint64, error) {
	tcp, e1 := unix.SysctlUint32("net.inet.tcp.pcbcount")
	udp, e2 := unix.SysctlUint32("net.inet.udp.pcbcount")
	return uint64(tcp), uint64(udp), errors.Join(e1, e2)
}

func (bsdHost) load() ([3]float64, error) {
	var out [3]float64
	raw, err := unix.SysctlRaw("vm.loadavg")
	if err != nil {
		return out, err
	}
	if len(raw) < 16 {
		return out, fmt.Errorf("short load averages")
	}
	scale := float64(nativeEndian.Uint32(raw[12:]))
	if len(raw) >= 24 {
		scale = float64(nativeEndian.Uint64(raw[16:]))
	}
	if scale == 0 {
		return out, fmt.Errorf("invalid load scale")
	}
	for i := range out {
		out[i] = float64(nativeEndian.Uint32(raw[4*i:])) / scale
	}
	return out, nil
}

func (bsdHost) capacity() (filesystemCapacity, error) {
	var s unix.Statfs_t
	if err := unix.Statfs("/", &s); err != nil {
		return filesystemCapacity{}, err
	}
	return capacityFromBlocks("/", s.Blocks, s.Bfree, uint64(s.Bavail), uint64(s.Bsize))
}

// Use 64-bit routing statistics. The legacy Darwin if_msghdr wraps at 4 GiB.
func (bsdHost) network(devices []net.Interface) (map[string][2]uint64, error) {
	data, err := route.FetchRIB(0, interfaceList, 0)
	if err != nil {
		return nil, err
	}
	return routeCounters(data, devices)
}

func routeCounters(data []byte, devices []net.Interface) (map[string][2]uint64, error) {
	names := make(map[uint16]string, len(devices))
	for _, d := range devices {
		if d.Index <= 0 || d.Index > 65535 {
			return nil, fmt.Errorf("invalid routing index")
		}
		names[uint16(d.Index)] = d.Name
	}
	out := make(map[string][2]uint64, len(devices))
	for len(data) > 0 {
		if len(data) < 4 {
			return nil, fmt.Errorf("truncated route header")
		}
		n := int(nativeEndian.Uint16(data))
		if n < 4 || n > len(data) {
			return nil, fmt.Errorf("invalid route length")
		}
		msg := data[:n]
		data = data[n:]
		if msg[3] != interfaceInfo {
			continue
		}
		if n < 20 || msg[2] != unix.RTM_VERSION {
			return nil, fmt.Errorf("invalid interface header")
		}
		name := names[nativeEndian.Uint16(msg[12:])]
		if _, dup := out[name]; name == "" || dup {
			return nil, fmt.Errorf("interface changed during sample")
		}
		off := interfaceBytesOffset(msg)
		if off < 20 || off+16 > n {
			return nil, fmt.Errorf("truncated interface counters")
		}
		out[name] = [2]uint64{nativeEndian.Uint64(msg[off:]), nativeEndian.Uint64(msg[off+8:])}
	}
	return out, nil
}
