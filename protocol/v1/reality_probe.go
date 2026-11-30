package v1

import (
	_ "embed"
	"encoding/json"
	"net"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const RealityProbeCapability = "engine.reality.probe.v1"

//go:embed reality-catalog.json
var realityCatalogJSON []byte

type RealityCandidate struct {
	Domain   string `json:"domain"`
	Category string `json:"category"`
}

var RealityCatalog = func() []RealityCandidate {
	var entries []RealityCandidate
	if err := json.Unmarshal(realityCatalogJSON, &entries); err != nil {
		panic(err)
	}
	return entries
}()

var numericRealityHost = regexp.MustCompile(`(?i)^([0-9]+|0x[0-9a-f]+)(\.([0-9]+|0x[0-9a-f]+))*$`)

func RealityDNSName(name string) bool {
	if numericRealityHost.MatchString(name) || !engineHost(name) || !strings.Contains(name, ".") || strings.Contains(name, ":") {
		return false
	}
	last := name[strings.LastIndexByte(name, '.')+1:]
	// Require a DNS suffix rather than a numeric IP spelling.
	for _, c := range last {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' {
			return true
		}
	}
	return false
}

func (q RealityProbeRequest) Valid() bool {
	host, port, err := net.SplitHostPort(q.Target)
	n, e := strconv.ParseUint(port, 10, 16)
	if err != nil || e != nil || n == 0 || net.JoinHostPort(host, port) != q.Target {
		return false
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		if !RealityPublicIP(ip) {
			return false
		}
	} else if !RealityDNSName(host) {
		return false
	}
	if q.ServerName != "" && !RealityDNSName(q.ServerName) {
		return false
	}
	return !q.Catalog || (q.ServerName == "" && port == "443" && slices.ContainsFunc(RealityCatalog, func(c RealityCandidate) bool { return c.Domain == host }))
}

func RealityPublicIP(ip netip.Addr) bool {
	if !PublicAddress(ip.String(), ip.Is4()) {
		return false
	}
	for _, cidr := range []string{"192.88.99.0/24", "168.63.129.16/32", "2001::/23", "3fff::/20"} {
		if netip.MustParsePrefix(cidr).Contains(ip) {
			return false
		}
	}
	return true
}

func (r RealityProbeResult) Valid(q RealityProbeRequest) bool {
	rounds := uint64(1)
	if q.Catalog {
		rounds = 3
	}
	if r.Successes > rounds || r.AverageMs > 2000 || r.Names == nil || len(r.Names) > 64 || (r.Successes > 0) != (len(r.Names) > 0) || (r.Successes > 0) != (r.AverageMs > 0) {
		return false
	}
	if r.Successes > 0 {
		expected := q.ServerName
		if expected == "" {
			host, _, _ := net.SplitHostPort(q.Target)
			if RealityDNSName(host) {
				expected = host
			}
		}
		if expected != "" && !strings.EqualFold(expected, r.Names[0]) {
			return false
		}
	}
	for _, name := range r.Names {
		if !RealityDNSName(name) {
			return false
		}
	}
	switch r.Failure {
	case "":
		return r.Successes == rounds
	case "dns", "address", "connect", "timeout", "tls", "certificate", "h2", "busy", "names":
		return r.Successes < rounds
	}
	return false
}
