package network

import (
	"context"
	"errors"
	v1 "github.com/vioira/viorka-agent/protocol/v1"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"time"
)

var ErrProxyAddress = errors.New("download proxy must resolve to public addresses")

// ReleaseProxyTransport checks every resolved address and dials its IP directly,
// retaining TLS hostname verification and bounded redirect policy.
func ReleaseProxyTransport(transport *http.Transport, dns *DNS, prefix string, fallback func(*http.Request, []*http.Request) error) func(*http.Request, []*http.Request) error {
	transport.Proxy = nil
	transport.DialContext = func(ctx context.Context, networkName, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		ips, err := dns.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, err
		}
		if len(ips) == 0 {
			return nil, ErrProxyAddress
		}
		for _, item := range ips {
			ip, ok := netip.AddrFromSlice(item.IP)
			if !ok || item.Zone != "" || !v1.PublicProbeIP(ip) || ip.Unmap().String() == "168.63.129.16" {
				return nil, ErrProxyAddress
			}
		}
		dialer := net.Dialer{Timeout: 10 * time.Second}
		for _, item := range ips {
			var conn net.Conn
			conn, err = dialer.DialContext(ctx, networkName, net.JoinHostPort(item.IP.String(), port))
			if err == nil {
				return conn, nil
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
		}
		return nil, err
	}
	origin, _ := url.Parse(prefix)
	return func(req *http.Request, via []*http.Request) error {
		if len(via) <= 3 && req.URL.Scheme == "https" && req.URL.User == nil && req.URL.Host == origin.Host {
			return nil
		}
		return fallback(req, via)
	}
}
