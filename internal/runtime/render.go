package runtime

import (
	"encoding/json"
	"fmt"
	"net"
	"path/filepath"
	"strconv"
	"strings"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

// Render accepts only the bounded structured protocol, never native config text.
func Render(c v1.EngineCommand) ([]byte, error) {
	return renderWithGrants(c, filepath.Join(managedRoot, c.Name), nil)
}

func renderWithGrants(c v1.EngineCommand, dir string, grants map[string]v1.EngineUserChange) ([]byte, error) {
	if err := c.Validate("engine.apply"); err != nil {
		return nil, err
	}
	if c.Name == "realm" {
		var b strings.Builder
		b.WriteString("[log]\nlevel = \"off\"\n[network]\nno_tcp = false\nuse_udp = false\n")
		for _, s := range c.Services {
			if s.Enabled {
				fmt.Fprintf(&b, "\n[[endpoints]]\nlisten = %q\nremote = %q\n", net.JoinHostPort(s.ListenHost, strconv.FormatUint(s.ListenPort, 10)), net.JoinHostPort(s.TargetHost, strconv.FormatUint(s.TargetPort, 10)))
				if s.Protocol == "udp" {
					b.WriteString("network = { no_tcp = true, use_udp = true }\n")
				}
			}
		}
		return []byte(b.String()), nil
	}
	inbounds := []any{}
	for _, s := range c.Services {
		if !s.Enabled {
			continue
		}
		if v1.IsQUICInbound(s.Protocol) {
			inbounds = append(inbounds, quicInbound(c.Name, s))
		} else if v1.IsPlainProxyInbound(s.Protocol) {
			inbounds = append(inbounds, plainProxyInbound(c.Name, s))
		} else if s.Protocol == "shadowsocks" {
			if c.Name == "sing-box" {
				inbounds = append(inbounds, map[string]any{"type": s.Protocol, "tag": s.ID, "listen": s.ListenHost, "listen_port": s.ListenPort, "network": "tcp", "method": s.Method, "password": s.Password})
			} else {
				inbounds = append(inbounds, map[string]any{"protocol": s.Protocol, "tag": s.ID, "listen": s.ListenHost, "port": s.ListenPort, "settings": map[string]any{"network": "tcp", "method": s.Method, "password": s.Password}})
			}
		} else if c.Name == "sing-box" {
			inbounds = append(inbounds, map[string]any{"type": "vless", "tag": s.ID, "listen": s.ListenHost, "listen_port": s.ListenPort, "users": []any{map[string]any{"uuid": s.Uuid, "flow": "xtls-rprx-vision"}}, "tls": map[string]any{"enabled": true, "server_name": s.ServerName, "reality": map[string]any{"enabled": true, "private_key": s.PrivateKey, "short_id": s.ShortIds, "handshake": map[string]any{"server": s.TargetHost, "server_port": s.TargetPort}}}})
		} else {
			var clients any = []any{map[string]any{"id": s.Uuid, "flow": "xtls-rprx-vision"}}
			if s.SharedUsers {
				clients = sharedClients(grants, s.ID)
			}
			inbounds = append(inbounds, map[string]any{"tag": s.ID, "listen": s.ListenHost, "port": s.ListenPort, "protocol": "vless", "settings": map[string]any{"decryption": "none", "clients": clients}, "streamSettings": map[string]any{"network": "raw", "security": "reality", "realitySettings": map[string]any{"show": false, "target": net.JoinHostPort(s.TargetHost, strconv.FormatUint(s.TargetPort, 10)), "serverNames": []string{s.ServerName}, "privateKey": s.PrivateKey, "shortIds": s.ShortIds}}})
		}
	}
	if c.Name == "sing-box" {
		config := singboxEgress(c)
		config["log"] = map[string]any{"disabled": true}
		config["inbounds"] = inbounds
		return json.Marshal(config)
	}
	config := map[string]any{"log": map[string]any{"access": "none", "error": "none", "loglevel": "none"}, "inbounds": inbounds, "outbounds": []any{map[string]any{"protocol": "freedom", "tag": "direct"}}}
	if c.UsesSharedUsers() {
		config["api"] = map[string]any{"tag": "viorka:api", "listen": filepath.Join(dir, "users-api.sock") + ",0600", "services": []string{"HandlerService", "StatsService"}}
		config["stats"] = map[string]any{}
		config["policy"] = map[string]any{"levels": map[string]any{"1": map[string]bool{"statsUserUplink": true, "statsUserDownlink": true}}}
		config["inbounds"] = append(inbounds, map[string]any{"tag": meterTag, "listen": filepath.Join(dir, "users-meter.sock") + ",0600", "protocol": "vless", "settings": map[string]any{"decryption": "none", "clients": []any{}}})
		config["outbounds"] = append(config["outbounds"].([]any), map[string]any{"tag": "viorka:discard", "protocol": "blackhole"})
		config["routing"] = map[string]any{"rules": []any{map[string]any{"type": "field", "inboundTag": []string{meterTag}, "outboundTag": "viorka:discard"}}}
	}
	return json.Marshal(config)
}

func plainProxyInbound(engine string, s *v1.EngineService) map[string]any {
	protocol := s.Protocol
	if protocol == "socks5" {
		protocol = "socks"
	}
	if engine == "sing-box" {
		return map[string]any{
			"type": protocol, "tag": s.ID, "listen": s.ListenHost, "listen_port": s.ListenPort,
			"users": []any{map[string]string{"username": s.Username, "password": s.Password}},
		}
	}
	settings := map[string]any{"accounts": []any{map[string]string{"user": s.Username, "pass": s.Password}}}
	if protocol == "socks" {
		settings["auth"] = "password"
		settings["udp"] = false
	}
	return map[string]any{
		"protocol": protocol, "tag": s.ID, "listen": s.ListenHost, "port": s.ListenPort, "settings": settings,
	}
}
