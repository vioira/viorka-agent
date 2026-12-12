package collector

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var errICMPSocket = errors.New("cannot open ICMP echo handle")

// The IP Helper API owns request matching. Avoid raw Winsock sockets, which
// require elevation and have different IPv4 and IPv6 receive semantics.
func echoRTT(ctx context.Context, target net.IPAddr) (float64, error) {
	deadline, ok := ctx.Deadline()
	if !ok {
		return 0, fmt.Errorf("ICMP echo requires a deadline")
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	v4 := target.IP.To4()
	open := "IcmpCreateFile"
	if v4 == nil {
		open = "Icmp6CreateFile"
	}
	h, _, err := ipHelper.NewProc(open).Call()
	if h == uintptr(windows.InvalidHandle) {
		return 0, fmt.Errorf("%w: %w", errICMPSocket, err)
	}
	defer ipHelper.NewProc("IcmpCloseHandle").Call(h)
	var token [16]byte
	rand.Read(token[:])
	var reply [512]byte
	ms := time.Until(deadline).Milliseconds()
	if ms < 1 {
		return 0, context.DeadlineExceeded
	}
	start := time.Now()
	var n uintptr
	var status uint32
	if v4 != nil {
		n, _, err = ipHelper.NewProc("IcmpSendEcho").Call(h, uintptr(binary.LittleEndian.Uint32(v4)), uintptr(unsafe.Pointer(&token[0])), 16, 0, uintptr(unsafe.Pointer(&reply[0])), uintptr(len(reply)), uintptr(ms))
		status = binary.LittleEndian.Uint32(reply[4:])
	} else {
		src := windows.RawSockaddrInet6{Family: windows.AF_INET6}
		dst := src
		copy(dst.Addr[:], target.IP.To16())
		if target.Zone != "" {
			dev, e := net.InterfaceByName(target.Zone)
			if e != nil {
				return 0, e
			}
			dst.Scope_id = uint32(dev.Index)
		}
		n, _, err = ipHelper.NewProc("Icmp6SendEcho2").Call(h, 0, 0, 0, uintptr(unsafe.Pointer(&src)), uintptr(unsafe.Pointer(&dst)), uintptr(unsafe.Pointer(&token[0])), 16, 0, uintptr(unsafe.Pointer(&reply[0])), uintptr(len(reply)), uintptr(ms))
		status = binary.LittleEndian.Uint32(reply[28:])
	}
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	if n == 0 {
		return 0, err
	}
	if status != 0 {
		return 0, fmt.Errorf("ICMP reply status %d", status)
	}
	return time.Since(start).Seconds() * 1000, nil
}
