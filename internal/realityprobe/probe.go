// Package realityprobe checks the TLS endpoint from the local network.
package realityprobe

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/netip"
	"slices"
	"strings"
	"time"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

func Measure(ctx context.Context, q v1.RealityProbeRequest) v1.RealityProbeResult {
	r := v1.RealityProbeResult{Names: []string{}}
	if !q.Valid() {
		r.Failure = "address"
		return r
	}
	rounds := 1
	if q.Catalog {
		rounds = 3
	}
	var elapsed time.Duration
	for range rounds {
		started := time.Now()
		work, stop := context.WithTimeout(ctx, 2*time.Second)
		names, code := handshake(work, q)
		if work.Err() != nil {
			code = "timeout"
		}
		stop()
		if code != "" {
			r.Failure = code
		} else {
			elapsed += time.Since(started)
			r.Successes++
			r.Names = names
		}
		if ctx.Err() != nil {
			break
		}
	}
	if r.Successes > 0 {
		r.AverageMs = uint64(max(1, min(2000, (elapsed/time.Duration(r.Successes)).Round(time.Millisecond).Milliseconds())))
	}
	return r
}

func handshake(ctx context.Context, q v1.RealityProbeRequest) ([]string, string) {
	host, port, _ := net.SplitHostPort(q.Target)
	ip, err := netip.ParseAddr(host)
	ips := []netip.Addr{ip}
	if err != nil {
		for _, suffix := range []string{".localhost", ".local", ".internal", ".arpa", ".onion"} {
			if strings.HasSuffix(strings.ToLower(host), suffix) {
				return nil, "address"
			}
		}
		ips, err = net.DefaultResolver.LookupNetIP(ctx, "ip", host+".")
		if err != nil || len(ips) == 0 {
			return nil, "dns"
		}
	}
	local, err := net.InterfaceAddrs()
	if err != nil {
		return nil, "address"
	}
	for i, ip := range ips {
		ip = ip.Unmap()
		if !v1.RealityPublicIP(ip) {
			return nil, "address"
		}
		for _, addr := range local {
			if prefix, e := netip.ParsePrefix(addr.String()); e == nil && prefix.Addr().Unmap() == ip {
				return nil, "address"
			}
		}
		ips[i] = ip
	}
	var conn net.Conn
	for _, ip := range ips {
		conn, err = new(net.Dialer).DialContext(ctx, "tcp", net.JoinHostPort(ip.String(), port))
		if err == nil {
			break
		}
	}
	if err != nil {
		return nil, "connect"
	}
	defer conn.Close()
	name := q.ServerName
	if name == "" && v1.RealityDNSName(host) {
		name = host
	}
	return handshakeNames(ctx, conn, name, nil)
}

// roots is nil for the system trust store.
func handshakeNames(ctx context.Context, conn net.Conn, name string, roots *x509.CertPool) ([]string, string) {
	cfg := &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13, CurvePreferences: []tls.CurveID{tls.X25519}, NextProtos: []string{"h2"}, ServerName: name}
	// An IP target may not have a DNS name until we see its certificate.
	// Verify the chain during this handshake, then offer only concrete SANs.
	if name == "" {
		cfg.InsecureSkipVerify = true
		cfg.VerifyConnection = func(s tls.ConnectionState) error {
			pool := x509.NewCertPool()
			for _, cert := range s.PeerCertificates[1:] {
				pool.AddCert(cert)
			}
			_, err := s.PeerCertificates[0].Verify(x509.VerifyOptions{Roots: roots, Intermediates: pool})
			return err
		}
	}
	client := tls.Client(conn, cfg)
	if err := client.HandshakeContext(ctx); err != nil {
		var verification *tls.CertificateVerificationError
		var authority x509.UnknownAuthorityError
		var invalid x509.CertificateInvalidError
		if errors.As(err, &verification) || errors.As(err, &authority) || errors.As(err, &invalid) {
			return nil, "certificate"
		}
		return nil, "tls"
	}
	state := client.ConnectionState()
	if state.NegotiatedProtocol != "h2" {
		return nil, "h2"
	}
	names := []string{}
	if name != "" {
		names = append(names, strings.ToLower(name))
	}
	for _, san := range state.PeerCertificates[0].DNSNames {
		san = strings.ToLower(san)
		if v1.RealityDNSName(san) && !slices.Contains(names, san) {
			names = append(names, san)
		}
		if len(names) == 64 {
			break
		}
	}
	if len(names) == 0 {
		return nil, "names"
	}
	return names, ""
}
