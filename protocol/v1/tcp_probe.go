package v1

import (
	"fmt"
	"math"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"unicode/utf8"
)

const MaxTCPProbeTargets = 30
const ExpandedTCPProbeCapability = "node.tcp_probe.expanded.v1"

const ICMPProbeCapability = "node.icmp_probe.v1"
const ICMPPrefix = "icmp:"

// TCPOnly projects settings onto the methods understood by older Agents.
func (p TelemetryTCPProbeSettings) TCPOnly() TelemetryTCPProbeSettings {
	out := TelemetryTCPProbeSettings{UseGlobal: p.UseGlobal, Targets: []string{}}
	for i, target := range p.Targets {
		if strings.HasPrefix(target, ICMPPrefix) {
			continue
		}
		out.Targets = append(out.Targets, target)
		if len(p.Names) > 0 {
			out.Names = append(out.Names, p.Names[i])
		}
	}
	return out
}

// ValidateTCPProbeTargets validates both local bootstrap and Panel settings.
func ValidateTCPProbeTargets(targets []string) error {
	if len(targets) > MaxTCPProbeTargets {
		return fmt.Errorf("tcp_probe allows at most %d targets", MaxTCPProbeTargets)
	}
	seen := map[string]bool{}
	for _, target := range targets {
		host, port, err := net.SplitHostPort(target)
		icmp := strings.HasPrefix(target, ICMPPrefix)
		if icmp {
			host, port, err = strings.TrimPrefix(target, ICMPPrefix), "0", nil
		}
		n, e := strconv.Atoi(port)
		if err != nil || e != nil || (!icmp && n < 1) || n < 0 || n > 65535 || len(target) > 259 || host == "" || strings.ContainsAny(host, "/%@\\ \t\r\n") {
			return fmt.Errorf("tcp_probe target must be host:port")
		}
		if ip, err := netip.ParseAddr(host); err == nil {
			if !AllowedProbeIP(ip) {
				return fmt.Errorf("tcp_probe target cannot be an unspecified or multicast address")
			}
			host = ip.Unmap().String()
		} else if !validHostname(host, false) {
			return fmt.Errorf("invalid tcp_probe hostname")
		}
		key := net.JoinHostPort(strings.ToLower(strings.TrimSuffix(host, ".")), strconv.Itoa(n))
		if seen[key] {
			return fmt.Errorf("duplicate tcp_probe target")
		}
		seen[key] = true
	}
	return nil
}

// ValidatePublicHostPort enforces public IP or multi-label DNS host:port targets
// for security-sensitive outbound endpoints such as update/release download proxies.
func ValidatePublicHostPort(target string) error {
	host, port, err := net.SplitHostPort(target)
	n, e := strconv.Atoi(port)
	if err != nil || e != nil || n < 1 || n > 65535 || len(target) > 259 || host == "" || strings.ContainsAny(host, "/%@\\ \t\r\n") {
		return fmt.Errorf("target must be host:port")
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		if !PublicProbeIP(ip) {
			return fmt.Errorf("target must be a public address")
		}
		return nil
	}
	if !validHostname(host, true) {
		return fmt.Errorf("target requires a public DNS hostname")
	}
	return nil
}

func validHostname(host string, requireDot bool) bool {
	trimmed := strings.TrimSuffix(host, ".")
	if len(host) > 253 || trimmed == "" || (requireDot && !strings.Contains(host, ".")) {
		return false
	}
	for _, label := range strings.Split(trimmed, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

// AllowedProbeIP permits unicast probe targets including loopback, private,
// CGNAT and link-local addresses, while rejecting unspecified and multicast IPs.
func AllowedProbeIP(ip netip.Addr) bool {
	if !ip.IsValid() {
		return false
	}
	ip = ip.Unmap()
	return !ip.IsUnspecified() && !ip.IsMulticast()
}

// PublicProbeIP reuses inventory public-address rules and excludes additional
// IPv6 special-purpose ranges before any outbound connection.
func PublicProbeIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	return PublicAddress(ip.String(), ip.Is4()) &&
		!netip.MustParsePrefix("2001::/23").Contains(ip) &&
		!netip.MustParsePrefix("3fff::/20").Contains(ip) &&
		!netip.MustParsePrefix("192.88.99.0/24").Contains(ip)
}

// ValidateTCPProbeNames keeps optional display names aligned with their targets.
func ValidateTCPProbeNames(targets, names []string) error {
	if len(names) != 0 && len(names) != len(targets) {
		return fmt.Errorf("tcp_probe names must match targets")
	}
	for _, name := range names {
		if !utf8.ValidString(name) || utf8.RuneCountInString(name) > 64 || strings.TrimSpace(name) != name {
			return fmt.Errorf("invalid tcp_probe name")
		}
	}
	return nil
}

func ValidateTCPProbeResults(probes []*TelemetryTCPProbe) error {
	if len(probes) == 0 || len(probes) > MaxTCPProbeTargets {
		return fmt.Errorf("invalid TCP probe result count")
	}
	targets := make([]string, 0, len(probes))
	for _, p := range probes {
		if p == nil || math.IsNaN(p.Ping) || p.Ping > 60000 || (p.Ping < 0 && p.Ping != -1) || p.Loss > 100 || (p.Ping == -1) != (p.Loss == 100) {
			return fmt.Errorf("invalid TCP probe observation")
		}
		targets = append(targets, p.Target)
	}
	return ValidateTCPProbeTargets(targets)
}
