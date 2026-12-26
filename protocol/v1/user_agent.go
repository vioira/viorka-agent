package v1

import "strings"

// This optional control exchange is only sent to Agents advertising the capability.
const (
	PanelUserAgentCapability = "panel.user_agent.v1"
	PanelUserAgentType       = "panel.user_agent"
	PanelUserAgentResultType = "panel.user_agent_result"
	MaxPanelUserAgentBytes   = 192
)

// An explicit empty value restores the transport default. A missing value never clears it.
type PanelUserAgent struct {
	Revision int64   `json:"revision"`
	Value    *string `json:"value"`
}

type PanelUserAgentResult struct {
	Revision int64  `json:"revision"`
	State    string `json:"state"`
}

// Restrict values to a single printable ASCII header and a safe Cloudflare string literal.
func ValidPanelUserAgent(value string) bool {
	if value == "" || len(value) > MaxPanelUserAgentBytes || strings.TrimSpace(value) != value {
		return false
	}
	for _, c := range value {
		if c < 0x20 || c > 0x7e || c == '"' || c == '\\' {
			return false
		}
	}
	return true
}
