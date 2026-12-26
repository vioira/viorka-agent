package runtime

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/netip"
	"strconv"
	"time"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

func preflight(ctx context.Context, c, old v1.EngineCommand, running bool) error {
	if err := checkMasqueradeOrigins(ctx, c); err != nil {
		return err
	}
	listeners := []io.Closer{}
	defer func() {
		for _, l := range listeners {
			l.Close()
		}
	}()
	for _, s := range c.Services {
		if !s.Enabled {
			if v1.IsQUICInbound(s.Protocol) && validateCertificate(s) != nil {
				return errors.New("engine_invalid_config")
			}
			continue
		}
		reused := false
		if running {
			for _, previous := range old.Services {
				if previous.Enabled && v1.InboundNetwork(s.Protocol) == v1.InboundNetwork(previous.Protocol) && s.ListenHost == previous.ListenHost && s.ListenPort == previous.ListenPort {
					reused = true
				}
			}
		}
		if !reused {
			lc := net.ListenConfig{}
			var l io.Closer
			var err error
			addr := net.JoinHostPort(s.ListenHost, strconv.FormatUint(s.ListenPort, 10))
			if v1.InboundNetwork(s.Protocol) == "udp" {
				l, err = lc.ListenPacket(ctx, "udp", addr)
			} else {
				l, err = lc.Listen(ctx, "tcp", addr)
			}
			if err != nil {
				return errors.New("engine_port_conflict")
			}
			listeners = append(listeners, l)
		}
		if v1.IsQUICInbound(s.Protocol) {
			if err := validateCertificate(s); err != nil {
				reportReason(ctx, "面板证书不可用，请检查下发版本、文件权限、证书链和 SNI", nil)
				return errors.New("engine_invalid_config")
			}
			continue
		}
		if s.Protocol == "shadowsocks" || v1.IsPlainProxyInbound(s.Protocol) {
			continue
		}
		check, cancel := context.WithTimeout(ctx, 5*time.Second)
		ips, err := net.DefaultResolver.LookupNetIP(check, "ip", s.TargetHost)
		if err == nil {
			local, _ := net.InterfaceAddrs()
			for _, ip := range ips {
				for _, a := range local {
					prefix, e := netip.ParsePrefix(a.String())
					if e == nil && prefix.Addr().Unmap() == ip.Unmap() && s.TargetPort == s.ListenPort {
						cancel()
						return errors.New("engine_invalid_config")
					}
				}
			}
		}
		// UDP has no connection handshake. DNS and loop checks above still apply.
		if err == nil && s.Protocol != "udp" {
			addr := net.JoinHostPort(s.TargetHost, strconv.FormatUint(s.TargetPort, 10))
			dialer := net.Dialer{Timeout: 3 * time.Second}
			if c.Name == "realm" {
				conn, e := dialer.DialContext(check, "tcp", addr)
				err = e
				if conn != nil {
					conn.Close()
				}
			} else {
				td := tls.Dialer{NetDialer: &dialer, Config: &tls.Config{MinVersion: tls.VersionTLS13, ServerName: s.ServerName}}
				conn, e := td.DialContext(check, "tcp", addr)
				err = e
				if conn != nil {
					conn.Close()
				}
			}
		}
		cancel()
		if err != nil && !(c.Name == "realm" && c.AllowUnreachable) {
			return errors.New("engine_target_unreachable")
		}
	}
	return nil
}

// An HTTPS origin is effectively a public HTTP handler on the node. Reject
// mixed, local and special-use answers even if another address is usable.
func allowedMasqueradeAddresses(ips []netip.Addr, local []net.Addr) bool {
	if len(ips) == 0 || len(ips) > 32 {
		return false
	}
	for _, ip := range ips {
		ip = ip.Unmap()
		if !v1.RealityPublicIP(ip) {
			return false
		}
		for _, addr := range local {
			if prefix, err := netip.ParsePrefix(addr.String()); err == nil && prefix.Addr().Unmap() == ip {
				return false
			}
		}
	}
	return true
}

func checkMasqueradeOrigins(ctx context.Context, c v1.EngineCommand) error {
	checked := make(map[string]bool)
	for _, s := range c.Services {
		if !s.Enabled || s.Masquerade != "proxy" {
			continue
		}
		host := v1.MasqueradeHost(s.MasqueradeUrl)
		if host == "" {
			return errors.New("engine_invalid_config")
		}
		if checked[host] {
			continue
		}
		check, cancel := context.WithTimeout(ctx, 5*time.Second)
		ips, err := net.DefaultResolver.LookupNetIP(check, "ip", host)
		cancel()
		if err != nil || len(ips) == 0 {
			reportReason(ctx, "网站伪装域名解析失败，请检查 DNS 和反向代理地址", nil)
			return errors.New("engine_target_unreachable")
		}
		local, err := net.InterfaceAddrs()
		if err != nil || !allowedMasqueradeAddresses(ips, local) {
			reportReason(ctx, "网站伪装目标必须仅解析到其他主机的公网地址", nil)
			return errors.New("engine_invalid_config")
		}
		checked[host] = true
	}
	return nil
}
