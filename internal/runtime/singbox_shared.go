package runtime

import (
	"errors"
	"regexp"
	"slices"
	"strings"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

var (
	singboxGrantID        = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	errInvalidSingboxUser = errors.New("invalid sing-box shared grant")
)

type singboxGrant struct {
	ServiceID, GrantID, Username, Password, UUID string
	Mark                                         uint32
}

func (g singboxGrant) authUser(s *v1.EngineService) string {
	if v1.IsPlainProxyInbound(s.Protocol) {
		return g.Username
	}
	return g.GrantID
}

func singboxGrantsByService(c v1.EngineCommand, grants []singboxGrant) (map[string][]singboxGrant, error) {
	if len(grants) > v1.MaxSingboxActiveGrants {
		return nil, errInvalidSingboxUser
	}
	services := make(map[string]*v1.EngineService, len(c.Services))
	for _, s := range c.Services {
		if s.SharedUsers && s.Enabled {
			services[s.ID] = s
		}
	}
	byService := make(map[string][]singboxGrant, len(services))
	ids := make(map[string]bool, len(grants))
	marks := make(map[uint32]bool, len(grants))
	credentials := make(map[string]bool, len(grants))
	for _, g := range grants {
		s := services[g.ServiceID]
		if s == nil || !singboxGrantID.MatchString(g.GrantID) || ids[g.GrantID] || g.Mark == 0 || g.Mark&^singboxMarkMask != 0 || marks[g.Mark] {
			return nil, errInvalidSingboxUser
		}
		if !v1.ValidSingboxSharedCredentials(s, &v1.EngineSingboxGrantChange{Username: g.Username, Password: g.Password, Uuid: g.UUID}) {
			return nil, errInvalidSingboxUser
		}
		var credential string
		switch s.Protocol {
		case "", "tuic":
			credential = strings.ToLower(g.UUID)
		case "http", "socks5":
			credential = g.Username
		default:
			credential = g.Password
		}
		key := g.ServiceID + "\x00" + credential
		if credentials[key] {
			return nil, errInvalidSingboxUser
		}
		ids[g.GrantID], marks[g.Mark], credentials[key] = true, true, true
		byService[g.ServiceID] = append(byService[g.ServiceID], g)
	}
	for _, users := range byService {
		slices.SortFunc(users, func(a, b singboxGrant) int { return strings.Compare(a.GrantID, b.GrantID) })
	}
	return byService, nil
}

// effectiveSingboxCommand describes native listeners, keeping Panel's published
// listener definitions intact for port reservations and future first grants.
func effectiveSingboxCommand(c v1.EngineCommand, grants []singboxGrant) v1.EngineCommand {
	if !c.UsesSharedUsers() {
		return c
	}
	hasGrant := make(map[string]bool, len(grants))
	for _, g := range grants {
		hasGrant[g.ServiceID] = true
	}
	c.Services = slices.Clone(c.Services)
	for i, s := range c.Services {
		if s == nil || !s.SharedUsers || !s.Enabled || hasGrant[s.ID] {
			continue
		}
		if v1.IsPlainProxyInbound(s.Protocol) || s.Protocol == "shadowsocks" {
			paused := *s
			paused.Enabled = false
			c.Services[i] = &paused
		}
	}
	return c
}

func singboxSharedUsers(s *v1.EngineService, grants []singboxGrant) []map[string]any {
	users := make([]map[string]any, 0, len(grants))
	for _, g := range grants {
		user := map[string]any{"name": g.authUser(s)}
		switch s.Protocol {
		case "":
			user["uuid"], user["flow"] = g.UUID, "xtls-rprx-vision"
		case "tuic":
			user["uuid"], user["password"] = g.UUID, g.Password
		case "http", "socks5":
			user = map[string]any{"username": g.Username, "password": g.Password}
		default:
			user["password"] = g.Password
		}
		users = append(users, user)
	}
	return users
}

func renderSingboxNative(c v1.EngineCommand, grants []singboxGrant) (map[string]any, error) {
	return renderSingboxRoutes(c, grants, nil)
}
func renderSingboxRoutes(c v1.EngineCommand, grants []singboxGrant, ctrl *quotaControl) (map[string]any, error) {
	if c.Name != "sing-box" {
		return nil, errors.New("invalid sing-box command")
	}
	if err := c.Validate("engine.apply"); err != nil {
		return nil, err
	}
	users, err := singboxGrantsByService(c, grants)
	if err != nil {
		return nil, err
	}
	c = effectiveSingboxCommand(c, grants)
	inbounds := make([]map[string]any, 0, len(c.Services))
	for _, s := range c.Services {
		if !s.Enabled {
			continue
		}
		var inbound map[string]any
		switch {
		case v1.IsQUICInbound(s.Protocol):
			inbound = quicInbound(c.Name, s)
			if ctrl != nil && !s.SharedUsers {
				// The API formats an unnamed user differently across protocols.
				// Give the sole identity a stable, non-secret local name.
				inbound["users"].([]any)[0].(map[string]any)["name"] = s.ID
			}
		case v1.IsPlainProxyInbound(s.Protocol):
			inbound = plainProxyInbound(c.Name, s)
		case s.Protocol == "shadowsocks":
			inbound = map[string]any{"type": s.Protocol, "tag": s.ID, "listen": s.ListenHost,
				"listen_port": s.ListenPort, "network": "tcp", "method": s.Method}
			if !s.SharedUsers || v1.ShadowsocksKeySize(s.Method) > 0 {
				inbound["password"] = s.Password
			}
		default:
			inbound = map[string]any{"type": "vless", "tag": s.ID, "listen": s.ListenHost, "listen_port": s.ListenPort,
				"users": []any{map[string]any{"uuid": s.Uuid, "flow": "xtls-rprx-vision"}}, "tls": map[string]any{
					"enabled": true, "server_name": s.ServerName, "reality": map[string]any{"enabled": true,
						"private_key": s.PrivateKey, "short_id": s.ShortIds,
						"handshake": map[string]any{"server": s.TargetHost, "server_port": s.TargetPort}}}}
		}
		if s.SharedUsers {
			inbound["users"] = singboxSharedUsers(s, users[s.ID])
		}
		inbounds = append(inbounds, inbound)
	}
	if ctrl != nil {
		for _, s := range c.Services {
			if s.Enabled && !s.SharedUsers && v1.IsQUICInbound(s.Protocol) {
				mark := ctrl.Marks[s.ID]
				if mark == 0 {
					return nil, errAdmissionDrift
				}
				users[s.ID] = []singboxGrant{{ServiceID: s.ID, Mark: mark}}
			}
		}
	}
	config := singboxSharedEgress(c, users)
	if ctrl != nil {
		route := config["route"].(map[string]any)
		// The loopback API is never a proxy destination.
		reject := map[string]any{"type": "logical", "mode": "and", "rules": []any{map[string]any{"port": ctrl.Port}, map[string]any{"ip_cidr": []string{"127.0.0.0/8", "::1/128"}, "domain": "localhost"}}, "action": "reject"}
		route["rules"] = append([]any{reject}, route["rules"].([]any)...)
	}
	config["log"] = map[string]any{"disabled": true}
	config["inbounds"] = inbounds
	return config, nil
}
