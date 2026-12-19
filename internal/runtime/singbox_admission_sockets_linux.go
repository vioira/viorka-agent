package runtime

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/mdlayher/netlink"
	"golang.org/x/sys/unix"
)

// Linux inet_diag_req_v2, inet_diag_msg and INET_DIAG_MARK (linux/inet_diag.h).
// The opaque 48-byte inet_diag_sockid includes the kernel socket cookie. A
// reused port or inode is never enough to identify a socket for destruction.
const (
	quotaDiagRequestSize = 56
	quotaDiagMessageSize = 72
	quotaDiagMark        = 15
	quotaMaxSockets      = 65536
)

type quotaSocket struct {
	family byte
	id     [48]byte
	inode  uint32
}

func quotaSocketInodes(ctx context.Context, proc, process string) (map[uint32]bool, error) {
	pid, ticks, ok := strings.Cut(process, ":")
	n, err := strconv.ParseUint(pid, 10, 31)
	if !ok || err != nil || n == 0 {
		return nil, errAdmissionDrift
	}
	dir := filepath.Join(proc, pid)
	info, err := os.ReadFile(filepath.Join(dir, "stat"))
	if err != nil {
		return nil, err
	}
	i := strings.LastIndexByte(string(info), ')')
	fields := strings.Fields(string(info[i+1:]))
	if i < 0 || len(fields) < 20 || fields[19] != ticks {
		return nil, errAdmissionDrift
	}
	fds, err := boundedEntries(filepath.Join(dir, "fd"), quotaMaxSockets)
	if err != nil {
		return nil, err
	}
	owners := make(map[uint32]bool)
	for _, fd := range fds {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		target, err := os.Readlink(filepath.Join(dir, "fd", fd.Name()))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if strings.HasPrefix(target, "socket:[") && strings.HasSuffix(target, "]") {
			inode, err := strconv.ParseUint(target[8:len(target)-1], 10, 32)
			if err != nil {
				return nil, err
			}
			owners[uint32(inode)] = true
		}
	}
	return owners, nil
}

func (p singboxQuotaPlan) matchSocket(data []byte) (bool, error) {
	var ip netip.Addr
	switch data[0] {
	case unix.AF_INET:
		ip = netip.AddrFrom4([4]byte(data[8:12]))
	case unix.AF_INET6:
		ip = netip.AddrFrom16([16]byte(data[8:24])).Unmap()
	default:
		return false, errAdmissionDrift
	}
	port := binary.BigEndian.Uint16(data[4:6])
	for _, a := range p.TCP {
		host := a.Addr().Unmap()
		if a.Port() == port && (ip == host || host.IsUnspecified() && (host.Is6() || ip.Is4())) {
			return true, nil
		}
	}
	if len(p.Marks) == 0 {
		return false, nil
	}
	ad, err := netlink.NewAttributeDecoder(data[quotaDiagMessageSize:])
	if err != nil {
		return false, err
	}
	var mark uint32
	for ad.Next() {
		if ad.Type() == quotaDiagMark {
			mark = ad.Uint32() & singboxMarkMask
		}
	}
	return slices.Contains(p.Marks, mark), ad.Err()
}

// Stream the dump in bounded chunks, including on hosts with many unrelated
// connections. Never select a listener or a socket owned by another process.
func quotaSocketDump(ctx context.Context, family byte, p singboxQuotaPlan, owned map[uint32]bool) ([]quotaSocket, error) {
	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.NETLINK_SOCK_DIAG)
	if err != nil {
		return nil, err
	}
	defer unix.Close(fd)
	tv := unix.NsecToTimeval(int64(time.Second))
	if err = unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv); err != nil {
		return nil, err
	}
	req := make([]byte, quotaDiagRequestSize)
	req[0], req[1] = family, unix.IPPROTO_TCP
	// Established, SYN_SENT and CLOSE_WAIT. Include half-closed uploads.
	binary.NativeEndian.PutUint32(req[4:], 1<<1|1<<2|1<<8)
	raw, err := (netlink.Message{Header: netlink.Header{Type: unix.SOCK_DIAG_BY_FAMILY, Flags: netlink.Request | netlink.Dump, Length: unix.NLMSG_HDRLEN + quotaDiagRequestSize, Sequence: 1}, Data: req}).MarshalBinary()
	if err != nil {
		return nil, err
	}
	if err = unix.Sendto(fd, raw, 0, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
		return nil, err
	}
	buf := make([]byte, 1<<16)
	var out []quotaSocket
	for count := 0; count < 1<<20; {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		n, _, flags, from, err := unix.Recvmsg(fd, buf, nil, 0)
		if err != nil {
			return nil, err
		}
		peer, ok := from.(*unix.SockaddrNetlink)
		if !ok || peer.Pid != 0 || n == 0 || flags&unix.MSG_TRUNC != 0 {
			return nil, errAdmissionDrift
		}
		msgs, err := syscall.ParseNetlinkMessage(buf[:n])
		if err != nil {
			return nil, err
		}
		for _, msg := range msgs {
			count++
			if msg.Header.Seq != 1 || msg.Header.Flags&unix.NLM_F_DUMP_INTR != 0 {
				return nil, errAdmissionDrift
			}
			if msg.Header.Type == unix.NLMSG_DONE {
				if len(msg.Data) >= 4 && binary.NativeEndian.Uint32(msg.Data) != 0 {
					return nil, errAdmissionDrift
				}
				return out, nil
			}
			if msg.Header.Type != unix.SOCK_DIAG_BY_FAMILY || len(msg.Data) < quotaDiagMessageSize || msg.Data[0] != family {
				return nil, errAdmissionDrift
			}
			inode := binary.NativeEndian.Uint32(msg.Data[68:72])
			if inode == 0 || !owned[inode] {
				continue
			}
			match, err := p.matchSocket(msg.Data)
			if err != nil {
				return nil, err
			}
			if match {
				if len(out) >= quotaMaxSockets || binary.NativeEndian.Uint64(msg.Data[44:52]) == ^uint64(0) {
					return nil, errAdmissionDrift
				}
				out = append(out, quotaSocket{family, [48]byte(msg.Data[4:52]), inode})
			}
		}
	}
	return nil, errAdmissionDrift
}

func closeQuotaSockets(ctx context.Context, proc, process string, p singboxQuotaPlan) error {
	if process == "" || len(p.TCP)+len(p.Marks) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, err := netlink.Dial(unix.NETLINK_SOCK_DIAG, nil)
	if err != nil {
		return err
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	if err = conn.SetDeadline(deadline); err != nil {
		return err
	}
	for pass := 0; pass < 3; pass++ {
		owned, err := quotaSocketInodes(ctx, proc, process)
		if err != nil {
			return err
		}
		var targets []quotaSocket
		for _, f := range []byte{unix.AF_INET, unix.AF_INET6} {
			if f == unix.AF_INET6 {
				if _, err := os.Stat(filepath.Join(proc, "net/tcp6")); os.IsNotExist(err) {
					continue
				}
			}
			list, err := quotaSocketDump(ctx, f, p, owned)
			if err != nil {
				return fmt.Errorf("list managed TCP connections: %w", err)
			}
			targets = append(targets, list...)
		}
		if len(targets) == 0 {
			return nil
		}
		if pass == 2 {
			break
		}
		stillOwned, err := quotaSocketInodes(ctx, proc, process)
		if err != nil {
			return err
		}
		for _, s := range targets {
			if !stillOwned[s.inode] {
				continue
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			data := make([]byte, quotaDiagRequestSize)
			data[0], data[1] = s.family, unix.IPPROTO_TCP
			copy(data[8:], s.id[:])
			_, err = conn.Execute(netlink.Message{Header: netlink.Header{Type: unix.SOCK_DESTROY, Flags: netlink.Request | netlink.Acknowledge}, Data: data})
			if err != nil && !errors.Is(err, unix.ENOENT) && !errors.Is(err, unix.ESRCH) {
				return fmt.Errorf("close managed TCP connection: %w", err)
			}
		}
	}
	return errors.New("managed TCP connections still active")
}
