package config

import (
	"fmt"
	"net/netip"
	"strings"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

// TCPProbe supplies a local timeout and targets for Panels without managed settings.
type TCPProbe struct {
	Targets     []string `json:"targets"`
	TimeoutMS   uint64   `json:"timeout_ms"`
	Concurrency uint64   `json:"-"` // Effective Panel setting, never a local override.
}

func (c Local) LowResource() bool { return c.ProbeOnly || c.Engine != "" }

func (c Local) probeSource(panel *v1.TelemetryTCPProbeSettings) string {
	if panel == nil || c.Engine != "" && panel.UseGlobal {
		return "local"
	}
	if panel.UseGlobal {
		return "global"
	}
	return "node"
}

// ProbeStatus describes the applied policy without disclosing local addresses.
func (c Local) ProbeStatus(panel *v1.TelemetryTCPProbeSettings) *v1.TelemetryProbeStatus {
	return &v1.TelemetryProbeStatus{Source: c.probeSource(panel), Count: uint64(len(c.ProbeSettings(panel).Targets))}
}

// ProbeSettings resolves one profile's managed concurrency independently of
// target inheritance. Engine profiles keep their local targets in global mode.
func (c Local) ProbeSettings(panel *v1.TelemetryTCPProbeSettings) TCPProbe {
	settings := TCPProbe{TimeoutMS: 1000}
	if c.TCPProbe != nil {
		settings = *c.TCPProbe
	}
	if c.probeSource(panel) != "local" {
		settings.Targets = panel.Targets
	}
	if c.LowResource() {
		settings.Concurrency = v1.DefaultLowResourceTCPProbeConcurrency
		if panel != nil && panel.LowResourceConcurrency != 0 {
			settings.Concurrency = panel.LowResourceConcurrency
		}
	} else {
		settings.Concurrency = v1.DefaultTCPProbeConcurrency
		if panel != nil && panel.Concurrency != 0 {
			settings.Concurrency = panel.Concurrency
		}
	}
	return settings
}

func (p TCPProbe) Validate() error {
	if p.TimeoutMS < 100 || p.TimeoutMS > 1000 {
		return fmt.Errorf("tcp_probe requires timeout 100–1000ms")
	}
	for _, target := range p.Targets {
		if strings.HasPrefix(target, v1.ICMPPrefix) {
			return fmt.Errorf("ICMP targets require Panel negotiation")
		}
	}
	return v1.ValidateTCPProbeTargets(p.Targets)
}

// PublicProbeIP reuses inventory public-address rules and excludes additional
// IPv6 special-purpose ranges before any outbound connection.
func PublicProbeIP(ip netip.Addr) bool {
	return v1.PublicProbeIP(ip)
}
