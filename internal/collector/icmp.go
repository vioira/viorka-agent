//go:build !windows

package collector

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"time"

	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"
)

var errICMPSocket = errors.New("cannot open ICMP echo socket")

// Send one Echo Request to the address already resolved and checked by measure.
// Datagram ping sockets work without raw-socket privileges on configured Linux hosts.
func echoRTT(ctx context.Context, target net.IPAddr) (float64, error) {
	ip := target.IP
	network, raw, bind, proto := "udp4", "ip4:icmp", "0.0.0.0", 1
	var request, reply icmp.Type = ipv4.ICMPTypeEcho, ipv4.ICMPTypeEchoReply
	if ip.To4() == nil {
		network, raw, bind, proto = "udp6", "ip6:ipv6-icmp", "::", 58
		request, reply = ipv6.ICMPTypeEchoRequest, ipv6.ICMPTypeEchoReply
	}
	var dest net.Addr = &net.UDPAddr{IP: ip, Zone: target.Zone}
	c, err := icmp.ListenPacket(network, bind)
	if err != nil {
		c, err = icmp.ListenPacket(raw, bind)
		if err != nil {
			return 0, fmt.Errorf("%w: %w", errICMPSocket, err)
		}
		dest = &net.IPAddr{IP: ip, Zone: target.Zone}
	}
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	deadline, ok := ctx.Deadline()
	if !ok {
		return 0, fmt.Errorf("ICMP echo requires a deadline")
	}
	if err = c.SetDeadline(deadline); err != nil {
		return 0, err
	}
	var token [16]byte
	rand.Read(token[:])
	seq := int(binary.BigEndian.Uint16(token[:2]))
	msg := icmp.Message{Type: request, Body: &icmp.Echo{ID: int(binary.BigEndian.Uint16(token[2:4])), Seq: seq, Data: token[:]}}
	packet, err := msg.Marshal(nil)
	if err != nil {
		return 0, err
	}
	start := time.Now()
	if _, err = c.WriteTo(packet, dest); err != nil {
		return 0, err
	}
	var buf [1500]byte
	for {
		n, peer, err := c.ReadFrom(buf[:])
		if err != nil {
			return 0, err
		}
		var from net.IP
		var fromZone string
		switch addr := peer.(type) {
		case *net.IPAddr:
			from, fromZone = addr.IP, addr.Zone
		case *net.UDPAddr:
			from, fromZone = addr.IP, addr.Zone
		}
		if !ip.Equal(from) || (target.Zone != "" && fromZone != "" && target.Zone != fromZone) {
			continue
		}
		response, err := icmp.ParseMessage(proto, buf[:n])
		if err != nil || response.Type != reply || response.Code != 0 {
			continue
		}
		body, ok := response.Body.(*icmp.Echo)
		if ok && body.Seq == seq && bytes.Equal(body.Data, token[:]) {
			return time.Since(start).Seconds() * 1000, nil
		}
	}
}
