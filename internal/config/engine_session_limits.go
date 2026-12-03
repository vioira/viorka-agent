package config

import "fmt"

// EngineSessionLimits is an opt-in local policy for the selected engine.
// A zero field leaves the matching native or kernel behavior in place.
type EngineSessionLimits struct {
	TCPFlowsPerListener uint32 `json:"tcp_flows_per_listener,omitempty"`
	UDPFlowsPerListener uint32 `json:"udp_flows_per_listener,omitempty"`
	TCPIdleSeconds      uint32 `json:"tcp_idle_seconds,omitempty"`
	UDPIdleSeconds      uint32 `json:"udp_idle_seconds,omitempty"`
}

func (p *EngineSessionLimits) Validate(engine string) error {
	if p == nil {
		return nil
	}
	if *p == (EngineSessionLimits{}) {
		return fmt.Errorf("engine_session_limits must set a nonzero limit")
	}
	if p.TCPFlowsPerListener > 4096 || p.UDPFlowsPerListener > 4096 {
		return fmt.Errorf("engine_session_limits flow ceilings must be between 1 and 4096")
	}
	if p.TCPIdleSeconds > 900 || p.UDPIdleSeconds > 900 {
		return fmt.Errorf("engine_session_limits idle seconds must be between 1 and 900")
	}
	switch engine {
	case "realm":
		if p.TCPIdleSeconds == 0 {
			return nil
		}
		return fmt.Errorf("Realm supports TCP/UDP flow ceilings and UDP idle expiry")
	case "xray":
		if p.TCPFlowsPerListener == 0 && p.UDPFlowsPerListener == 0 && p.UDPIdleSeconds == 0 {
			return nil
		}
		return fmt.Errorf("Xray session policy supports TCP idle expiry for HTTP and SOCKS5")
	default:
		return fmt.Errorf("engine_session_limits requires engine realm or xray")
	}
}
