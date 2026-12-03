package runtime

import (
	"context"
	"encoding/binary"
	"fmt"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/google/nftables/userdata"
	"github.com/mdlayher/netlink"
	"github.com/mdlayher/socket"
	"golang.org/x/sys/unix"
)

// These nft_object_attributes values are absent from x/sys's Linux constants.
const (
	nftObjectHandle   = 6
	nftObjectPad      = 7
	nftObjectUserdata = 8
)

type singboxMeterLayoutEntry struct {
	epoch  string
	active bool
}

type singboxMeterLayout struct {
	kernelGeneration uint32
	tableEpoch       string
	marks            map[uint32]singboxMeterLayoutEntry
}

// Access is serialized by singboxMeterLock. This caches only layout validation;
// subsequent reads always obtain fresh, non-resetting kernel counter values.
var verifiedSingboxMeterLayout *singboxMeterLayout

func readVerifiedSingboxMeter(ctx context.Context) (singboxMeterReading, error) {
	client, err := openSingboxMeterNetlink()
	if err != nil {
		verifiedSingboxMeterLayout = nil
		return readSingboxMeterTable(ctx)
	}
	defer client.conn.Close()
	before, err := client.generation(ctx)
	if err != nil {
		verifiedSingboxMeterLayout = nil
		return readSingboxMeterTable(ctx)
	}
	if layout := verifiedSingboxMeterLayout; layout != nil && layout.kernelGeneration == before {
		current, err := client.counters(ctx, layout)
		if err == nil {
			if after, err := client.generation(ctx); err == nil && after == before {
				return current, nil
			}
		}
		// An aborted multipart dump can leave its replies in this socket. Use a
		// fresh socket to bracket full validation after a transaction or error.
		client.conn.Close()
		client, err = openSingboxMeterNetlink()
		if err != nil {
			verifiedSingboxMeterLayout = nil
			return readSingboxMeterTable(ctx)
		}
		defer client.conn.Close()
		before, err = client.generation(ctx)
		if err != nil {
			verifiedSingboxMeterLayout = nil
			return readSingboxMeterTable(ctx)
		}
	}
	verifiedSingboxMeterLayout = nil
	reading, err := readSingboxMeterTable(ctx)
	if err != nil {
		return singboxMeterReading{}, err
	}
	after, err := client.generation(ctx)
	if err != nil {
		return singboxMeterReading{}, err
	}
	if before != after {
		return singboxMeterReading{}, fmt.Errorf("%w: ruleset changed during validation", errSingboxMeterInconsistent)
	}
	layout := &singboxMeterLayout{kernelGeneration: after, tableEpoch: reading.Generation, marks: make(map[uint32]singboxMeterLayoutEntry, len(reading.Counters))}
	for mark, counter := range reading.Counters {
		layout.marks[mark] = singboxMeterLayoutEntry{epoch: counter.Generation, active: counter.Active}
	}
	verifiedSingboxMeterLayout = layout
	return reading, nil
}

type singboxMeterNetlink struct {
	conn *socket.Conn
	pid  uint32
	seq  uint32
}

func openSingboxMeterNetlink() (*singboxMeterNetlink, error) {
	conn, err := socket.Socket(unix.AF_NETLINK, unix.SOCK_RAW, unix.NETLINK_NETFILTER, "sing-box meter netlink", nil)
	if err != nil {
		return nil, err
	}
	if err = conn.Bind(&unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
		conn.Close()
		return nil, err
	}
	addr, err := conn.Getsockname()
	if err != nil {
		conn.Close()
		return nil, err
	}
	nl, ok := addr.(*unix.SockaddrNetlink)
	if !ok || nl.Pid == 0 {
		conn.Close()
		return nil, errSingboxMeterUnavailable
	}
	return &singboxMeterNetlink{conn: conn, pid: nl.Pid}, nil
}

func (c *singboxMeterNetlink) exchange(ctx context.Context, query, response uint16, dump bool, data, buf []byte, consume func([]byte) error) error {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	c.seq++
	flags := netlink.Request
	if dump {
		flags |= netlink.Dump
	}
	req := netlink.Message{Header: netlink.Header{Length: uint32(unix.NLMSG_HDRLEN + len(data)), Type: netlink.HeaderType(unix.NFNL_SUBSYS_NFTABLES<<8 | query), Flags: flags, Sequence: c.seq, PID: c.pid}, Data: data}
	request, err := req.MarshalBinary()
	if err != nil {
		return err
	}
	if err := c.conn.Sendto(ctx, request, 0, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
		return err
	}
	for {
		n, _, flags, from, err := c.conn.Recvmsg(ctx, buf, nil, 0)
		if err != nil {
			return err
		}
		sender, ok := from.(*unix.SockaddrNetlink)
		if !ok || sender.Pid != 0 || sender.Groups != 0 || flags&unix.MSG_TRUNC != 0 || n < unix.NLMSG_HDRLEN {
			return errSingboxMeterInconsistent
		}
		messages, err := syscall.ParseNetlinkMessage(buf[:n])
		if err != nil || !dump && len(messages) != 1 {
			return errSingboxMeterInconsistent
		}
		parsed := 0
		for _, msg := range messages {
			parsed += (int(msg.Header.Len) + 3) &^ 3
		}
		if parsed != n {
			return errSingboxMeterInconsistent
		}
		for i, msg := range messages {
			h := msg.Header
			if h.Seq != c.seq || h.Pid != 0 && h.Pid != c.pid || h.Flags&unix.NLM_F_DUMP_INTR != 0 {
				return errSingboxMeterInconsistent
			}
			switch h.Type {
			case unix.NLMSG_DONE:
				if !dump || i != len(messages)-1 || len(msg.Data) != 0 && (len(msg.Data) < 4 || binary.NativeEndian.Uint32(msg.Data) != 0) {
					return errSingboxMeterInconsistent
				}
				return nil
			case unix.NLMSG_ERROR:
				if len(msg.Data) < 4 || int32(binary.NativeEndian.Uint32(msg.Data)) >= 0 {
					return errSingboxMeterInconsistent
				}
				return syscall.Errno(-int32(binary.NativeEndian.Uint32(msg.Data)))
			case unix.NFNL_SUBSYS_NFTABLES<<8 | response:
				if dump != (h.Flags&unix.NLM_F_MULTI != 0) {
					return errSingboxMeterInconsistent
				}
				if err := consume(msg.Data); err != nil || !dump {
					return err
				}
			default:
				return errSingboxMeterInconsistent
			}
		}
	}
}

func (c *singboxMeterNetlink) generation(ctx context.Context) (uint32, error) {
	var buf [512]byte
	var generation uint32
	err := c.exchange(ctx, unix.NFT_MSG_GETGEN, unix.NFT_MSG_NEWGEN, false, []byte{unix.NFPROTO_UNSPEC, unix.NFNETLINK_V0, 0, 0}, buf[:], func(data []byte) error {
		if len(data) < 4 || data[1] != unix.NFNETLINK_V0 {
			return errSingboxMeterInconsistent
		}
		ad, err := netlink.NewAttributeDecoder(data[4:])
		if err != nil {
			return err
		}
		ad.ByteOrder = binary.BigEndian
		found := false
		for ad.Next() {
			if ad.Type() == unix.NFTA_GEN_ID {
				if found {
					return errSingboxMeterInconsistent
				}
				generation, found = ad.Uint32(), true
			}
		}
		if !found {
			return errSingboxMeterUnavailable
		}
		return ad.Err()
	})
	return generation, err
}

func (c *singboxMeterNetlink) counters(ctx context.Context, layout *singboxMeterLayout) (singboxMeterReading, error) {
	reading := singboxMeterReading{Generation: layout.tableEpoch, Counters: make(map[uint32]singboxMeterCounter, len(layout.marks))}
	seen := make(map[uint32]uint8, len(layout.marks))
	marker, count := false, 0
	attrs, err := netlink.MarshalAttributes([]netlink.Attribute{{Type: unix.NFTA_OBJ_TABLE, Data: []byte(singboxMeterTable + "\x00")}})
	if err != nil {
		return singboxMeterReading{}, err
	}
	query := append([]byte{unix.NFPROTO_INET, unix.NFNETLINK_V0, 0, 0}, attrs...)
	var buf [32 << 10]byte
	err = c.exchange(ctx, unix.NFT_MSG_GETOBJ, unix.NFT_MSG_NEWOBJ, true, query, buf[:], func(data []byte) error {
		count++
		if count > len(layout.marks)*2+1 {
			return errSingboxMeterInconsistent
		}
		name, epoch, total, err := decodeSingboxNamedCounter(data)
		if err != nil {
			return err
		}
		if name == "generation" {
			if marker || total != 0 || epoch != layout.tableEpoch {
				return errSingboxMeterInconsistent
			}
			marker = true
			return nil
		}
		direction, digits, ok := strings.Cut(name, "_")
		if !ok || len(digits) != 6 || strings.ToLower(digits) != digits {
			return errSingboxMeterInconsistent
		}
		n, err := strconv.ParseUint(digits, 16, 32)
		mark := uint32(n)
		entry, ok := layout.marks[mark]
		if err != nil || !ok || epoch != entry.epoch {
			return errSingboxMeterInconsistent
		}
		counter := reading.Counters[mark]
		counter.Generation, counter.Active = entry.epoch, entry.active
		var bit uint8
		switch direction {
		case "up":
			bit, counter.Uplink = 1, total
		case "down":
			bit, counter.Downlink = 2, total
		default:
			return errSingboxMeterInconsistent
		}
		if seen[mark]&bit != 0 {
			return errSingboxMeterInconsistent
		}
		seen[mark] |= bit
		reading.Counters[mark] = counter
		return nil
	})
	if err != nil {
		return singboxMeterReading{}, err
	}
	if !marker || count != len(layout.marks)*2+1 {
		return singboxMeterReading{}, errSingboxMeterInconsistent
	}
	return reading, nil
}

func decodeSingboxNamedCounter(data []byte) (name, epoch string, total uint64, err error) {
	if len(data) < 4 || data[0] != unix.NFPROTO_INET || data[1] != unix.NFNETLINK_V0 {
		return "", "", 0, errSingboxMeterInconsistent
	}
	ad, err := netlink.NewAttributeDecoder(data[4:])
	if err != nil {
		return "", "", 0, err
	}
	ad.ByteOrder = binary.BigEndian
	const required = 1<<unix.NFTA_OBJ_TABLE | 1<<unix.NFTA_OBJ_NAME | 1<<unix.NFTA_OBJ_TYPE | 1<<unix.NFTA_OBJ_DATA | 1<<nftObjectUserdata
	var seen uint16
	for ad.Next() {
		kind := ad.Type()
		if kind == nftObjectPad {
			continue
		}
		if kind == 0 || kind > nftObjectUserdata || seen&(1<<kind) != 0 {
			return "", "", 0, errSingboxMeterInconsistent
		}
		seen |= 1 << kind
		switch kind {
		case unix.NFTA_OBJ_TABLE:
			if ad.String() != singboxMeterTable {
				return "", "", 0, errSingboxMeterInconsistent
			}
		case unix.NFTA_OBJ_TYPE:
			if ad.Uint32() != unix.NFT_OBJECT_COUNTER {
				return "", "", 0, errSingboxMeterInconsistent
			}
		case unix.NFTA_OBJ_NAME:
			name = ad.String()
		case unix.NFTA_OBJ_DATA:
			ad.Nested(func(inner *netlink.AttributeDecoder) error {
				found := false
				for inner.Next() {
					if inner.Type() == unix.NFTA_COUNTER_BYTES {
						if found {
							return errSingboxMeterInconsistent
						}
						total, found = inner.Uint64(), true
					}
				}
				if !found {
					return errSingboxMeterInconsistent
				}
				return inner.Err()
			})
		case nftObjectUserdata:
			ad.Do(func(raw []byte) error {
				if len(raw) != 2+len(singboxMeterOwner)+32+1 || raw[0] != byte(userdata.TypeComment) || int(raw[1]) != len(raw)-2 || raw[len(raw)-1] != 0 {
					return errSingboxMeterInconsistent
				}
				var ok bool
				epoch, ok = strings.CutPrefix(string(raw[2:len(raw)-1]), singboxMeterOwner)
				if !ok {
					return errSingboxMeterInconsistent
				}
				return nil
			})
		case nftObjectHandle, unix.NFTA_OBJ_USE:
			// Handles and references are verified through the ruleset generation.
		}
	}
	if seen&required != required {
		return "", "", 0, errSingboxMeterInconsistent
	}
	return name, epoch, total, ad.Err()
}
