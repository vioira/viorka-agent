// Package config provides strictly local non-secret bootstrap configuration.
package config

import (
	"encoding/json"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"

	"golang.org/x/net/idna"
)

type Local struct {
	TelemetryBufferBytes int                  `json:"telemetry_buffer_bytes,omitempty"`
	TCPProbe             *TCPProbe            `json:"tcp_probe,omitempty"`
	DNSFallbackServers   []string             `json:"dns_fallback_servers,omitempty"`
	TelemetryV3          bool                 `json:"telemetry_v3"`
	NetworkFilter        NetworkFilter        `json:"network_filter,omitempty"`
	PanelURL             string               `json:"panel_url"`
	NodeName             string               `json:"node_name"`
	StateDir             string               `json:"state_dir"`
	LogLevel             string               `json:"log_level"`
	CAFile               string               `json:"ca_file,omitempty"`
	ProbeOnly            bool                 `json:"probe_only,omitempty"`
	Engine               string               `json:"engine,omitempty"`
	EngineSessionLimits  *EngineSessionLimits `json:"engine_session_limits,omitempty"`
}

func LoadFile(path string) (Local, error) {
	f, err := os.Open(path)
	if err != nil {
		return Local{}, err
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields()
	cfg := Local{TelemetryV3: true, LogLevel: "warn"}
	if err := dec.Decode(&cfg); err != nil {
		return Local{}, err
	}
	var rest any
	if err := dec.Decode(&rest); err != io.EOF {
		return Local{}, fmt.Errorf("unexpected trailing JSON content")
	}
	return cfg, cfg.Validate()
}

func (c Local) Validate() error {
	if c.ProbeOnly && (c.Engine != "" || c.EngineSessionLimits != nil) {
		return fmt.Errorf("probe_only cannot be combined with engine or engine_session_limits")
	}
	switch c.Engine {
	case "", "realm", "sing-box", "xray":
	default:
		return fmt.Errorf("engine must be realm, sing-box or xray")
	}
	if err := c.EngineSessionLimits.Validate(c.Engine); err != nil {
		return err
	}
	if c.TelemetryBufferBytes != 0 && c.TelemetryBufferBytes != 256<<10 && c.TelemetryBufferBytes != 512<<10 && c.TelemetryBufferBytes != 1<<20 {
		return fmt.Errorf("telemetry_buffer_bytes must be 262144, 524288 or 1048576 (0 uses 524288)")
	}
	if c.TCPProbe != nil {
		if err := c.TCPProbe.Validate(); err != nil {
			return err
		}
	}
	if len(c.DNSFallbackServers) > 3 {
		return fmt.Errorf("dns_fallback_servers allows at most 3 servers")
	}
	seen := make(map[netip.AddrPort]bool)
	for _, server := range c.DNSFallbackServers {
		addr, err := netip.ParseAddrPort(server)
		ip := addr.Addr().Unmap()
		if err != nil || addr.Port() == 0 || ip.IsUnspecified() || ip.IsMulticast() || ip == netip.AddrFrom4([4]byte{255, 255, 255, 255}) || ip.Zone() != "" {
			return fmt.Errorf("dns_fallback_servers requires unicast IP:port addresses with ports 1–65535")
		}
		addr = netip.AddrPortFrom(addr.Addr().Unmap(), addr.Port())
		if seen[addr] {
			return fmt.Errorf("duplicate dns_fallback_servers address")
		}
		seen[addr] = true
	}

	if err := c.NetworkFilter.Validate(); err != nil {
		return err
	}
	if !ValidPanelOrigin(c.PanelURL) {
		return fmt.Errorf("panel_url must be an HTTPS origin with a valid host and optional port 1–65535")
	}
	if strings.TrimSpace(c.NodeName) == "" || strings.TrimSpace(c.StateDir) == "" {
		return fmt.Errorf("node_name and state_dir are required")
	}
	if c.LogLevel != "" && c.LogLevel != "debug" && c.LogLevel != "info" && c.LogLevel != "warn" && c.LogLevel != "error" {
		return fmt.Errorf("unsupported log_level")
	}
	return nil
}

var panelDNSName = idna.New(idna.MapForLookup(), idna.BidiRule(), idna.VerifyDNSLength(true))

// ValidPanelOrigin checks the exact prefix used to construct HTTPS and WSS
// endpoints. URL fields alone lose an empty fragment or query delimiter.
func ValidPanelOrigin(value string) bool {
	if len(value) > 2048 {
		return false
	}
	u, err := url.Parse(value)
	if err != nil || u.Hostname() == "" || value != "https://"+u.Host || strings.HasSuffix(u.Host, ":") {
		return false
	}
	if port := u.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return false
		}
	}
	host := u.Hostname()
	if strings.HasPrefix(u.Host, "[") {
		ip, err := netip.ParseAddr(host)
		return err == nil && ip.Is6() && ip.Zone() == ""
	}
	ascii, err := panelDNSName.ToASCII(host)
	// IDNA can accept two trailing separators, including mapped Unicode dots.
	return err == nil && !strings.HasSuffix(ascii, "..")
}
