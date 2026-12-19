package runtime

import (
	"fmt"
	"maps"
	"net/url"
	"slices"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

const (
	singboxGeoIPRevision   = "66c864fcfe1535549e0658569cb514dbd35756ba"
	singboxGeoSiteRevision = "d5d86605baca4b3941a4a4b3403aca36df2f4adf"
)

type singboxGeoRuleSets struct {
	definitions []any
	seen        map[string]bool
}

func (sets *singboxGeoRuleSets) condition(kind, revision string, codes []string) map[string]any {
	tags := []string{}
	for _, code := range codes {
		if kind == "geoip" && code == "private" {
			continue
		}
		tag := kind + "-" + code
		if slices.Contains(tags, tag) {
			continue
		}
		tags = append(tags, tag)
		if !sets.seen[tag] {
			sets.seen[tag] = true
			sets.definitions = append(sets.definitions, map[string]any{
				"type": "remote", "format": "binary", "tag": tag,
				"url":         "https://raw.githubusercontent.com/SagerNet/sing-" + kind + "/" + revision + "/" + url.PathEscape(tag) + ".srs",
				"http_client": map[string]any{"version": 2, "detour": "sb-egress-direct"},
			})
		}
	}
	if kind == "geoip" && slices.Contains(codes, "private") {
		private := map[string]any{"ip_is_private": true}
		if len(tags) == 0 {
			return private
		}
		return map[string]any{
			"type": "logical", "mode": "or", "rules": []any{private, map[string]any{"rule_set": tags}},
		}
	}
	return map[string]any{"rule_set": tags}
}

func singboxEgress(c v1.EngineCommand) map[string]any {
	return singboxSharedEgress(c, nil)
}

func singboxSharedEgress(c v1.EngineCommand, users map[string][]singboxGrant) map[string]any {
	tag := func(id string) string {
		if id == "direct" {
			return "sb-egress-direct"
		}
		return "egress-" + id
	}
	outbounds := []any{map[string]any{"type": "direct", "tag": "sb-egress-direct", "domain_resolver": "sb-egress-dns"}}
	for _, o := range c.Outbounds {
		out := map[string]any{"type": o.Type, "tag": tag(o.ID), "server": o.Server, "server_port": o.ServerPort, "domain_resolver": "sb-egress-dns"}
		if o.Type == "shadowsocks" {
			out["method"] = o.Method
			out["password"] = o.Password
		}
		if o.Type == "socks" {
			out["version"] = "5"
		}
		if o.Username != "" {
			out["username"] = o.Username
			out["password"] = o.Password
		}
		if o.Type == "vless" {
			out["uuid"] = o.Uuid
			if o.Flow != "" {
				out["flow"] = o.Flow
			}
		}
		if o.Tls {
			tls := map[string]any{"enabled": true}
			if o.ServerName != "" {
				tls["server_name"] = o.ServerName
			}
			if o.Type == "vless" {
				tls["utls"] = map[string]any{"enabled": true, "fingerprint": o.Fingerprint}
				tls["reality"] = map[string]any{"enabled": true, "public_key": o.PublicKey, "short_id": o.ShortID}
			}
			out["tls"] = tls
		}
		outbounds = append(outbounds, out)
	}
	dns := map[string]any{"servers": []any{map[string]any{"type": "local", "tag": "sb-egress-dns"}}}
	rules := []any{}
	if c.OutboundIpMode == v1.OutboundIPv4Only {
		// The default strategy covers direct dials, upstream server names and
		// resolve actions. Literal IPv6 destinations bypass DNS entirely.
		dns["strategy"] = "ipv4_only"
		rules = append(rules, map[string]any{"ip_version": 6, "action": "reject"})
	}
	enabled := map[string]bool{}
	tags := []string{}
	var tcpInbounds, sharedTags []string
	for _, s := range c.Services {
		if s.Enabled {
			tags = append(tags, s.ID)
			enabled[s.ID] = true
			if s.Protocol == "socks5" || s.Protocol == "shadowsocks" && s.SharedUsers {
				tcpInbounds = append(tcpInbounds, s.ID)
			}
			if s.SharedUsers || len(users[s.ID]) > 0 {
				sharedTags = append(sharedTags, s.ID)
			}
		}
	}
	// SOCKS accepts UDP ASSOCIATE, and Shadowsocks can carry UDP over TCP.
	if len(tcpInbounds) > 0 {
		rules = append(rules, map[string]any{"inbound": tcpInbounds, "network": "udp", "action": "reject"})
	}
	if len(tags) > 0 && c.Routing != nil && c.Routing.Sniff {
		rules = append(rules, map[string]any{"inbound": tags, "action": "sniff", "timeout": "300ms"})
	}
	final := "direct"
	originals := make(map[string]map[string]any, len(outbounds))
	for _, item := range outbounds {
		out := item.(map[string]any)
		originals[out["tag"].(string)] = out
	}
	knownMarked := map[string]bool{}
	covered := map[string]bool{}
	markedTag := func(outbound string, mark uint32) string {
		name := fmt.Sprintf("sb-shared-%08x-%s", mark, outbound)
		if !knownMarked[name] {
			config := maps.Clone(originals[outbound])
			config["tag"], config["routing_mark"] = name, mark
			outbounds = append(outbounds, config)
			knownMarked[name] = true
		}
		return name
	}
	appendRoutes := func(rule map[string]any, selected []string, outbound string, withOrdinary bool) {
		if len(sharedTags) == 0 {
			rule["action"], rule["outbound"] = "route", outbound
			rules = append(rules, rule)
			return
		}
		var ordinary []string
		for _, service := range c.Services {
			if !service.Enabled || len(selected) > 0 && !slices.Contains(selected, service.ID) {
				continue
			}
			if !service.SharedUsers && len(users[service.ID]) == 0 {
				ordinary = append(ordinary, service.ID)
				continue
			}
			if covered[service.ID] {
				continue
			}
			for _, g := range users[service.ID] {
				match := map[string]any{"inbound": service.ID}
				if service.SharedUsers {
					match["auth_user"] = g.authUser(service)
				}
				marked := singboxAndCondition(match, rule)
				marked["action"], marked["outbound"] = "route", markedTag(outbound, g.Mark)
				rules = append(rules, marked)
			}
		}
		// Only known managed ordinary inbounds can take unmetered routes.
		// A shared inbound without the expected auth_user is fail-closed.
		if withOrdinary && len(ordinary) > 0 {
			plain := singboxAndCondition(map[string]any{"inbound": ordinary}, rule)
			plain["action"], plain["outbound"] = "route", outbound
			rules = append(rules, plain)
		}
	}
	geo := singboxGeoRuleSets{seen: map[string]bool{}}
	if c.Routing != nil {
		final = c.Routing.Final
		for _, r := range c.Routing.Rules {
			if r.Enabled && (len(r.IpCidr) > 0 || len(r.Geoip) > 0) &&
				(len(r.Inbound) == 0 || slices.ContainsFunc(r.Inbound, func(id string) bool { return enabled[id] })) {
				rules = append(rules, map[string]any{"action": "resolve", "server": "sb-egress-dns"})
				break
			}
		}

		for _, r := range c.Routing.Rules {
			if !r.Enabled {
				continue
			}
			rule := map[string]any{}
			var selected []string
			if len(r.Inbound) > 0 {
				for _, id := range r.Inbound {
					if enabled[id] {
						selected = append(selected, id)
					}
				}
				if len(selected) == 0 {
					continue
				}
				rule["inbound"] = selected
			}
			if len(r.Domain) > 0 {
				rule["domain"] = r.Domain
			}
			if len(r.DomainSuffix) > 0 {
				rule["domain_suffix"] = r.DomainSuffix
			}
			if len(r.IpCidr) > 0 {
				rule["ip_cidr"] = r.IpCidr
			}
			if len(r.Port) > 0 {
				rule["port"] = r.Port
			}
			if len(r.PortRange) > 0 {
				rule["port_range"] = r.PortRange
			}
			if len(r.Network) > 0 {
				rule["network"] = r.Network
			}
			// sing-box default rules group some address fields with OR. Explicit
			// logical AND keeps the visual editor's different-field semantics.
			conditions := []map[string]any{}
			for _, key := range []string{"inbound", "domain", "domain_suffix", "ip_cidr", "port", "port_range", "network"} {
				if value, ok := rule[key]; ok {
					conditions = append(conditions, map[string]any{key: value})
				}
			}
			if len(r.Geoip) > 0 {
				conditions = append(conditions, geo.condition("geoip", singboxGeoIPRevision, r.Geoip))
			}
			if len(r.Geosite) > 0 {
				conditions = append(conditions, geo.condition("geosite", singboxGeoSiteRevision, r.Geosite))
			}
			inboundOnly := len(conditions) == 0 || len(conditions) == 1 && len(selected) > 0
			switch len(conditions) {
			case 0:
			case 1:
				rule = conditions[0]
			default:
				rule = map[string]any{"type": "logical", "mode": "and", "rules": conditions}
			}
			if r.Outbound == "reject" {
				rule["action"] = "reject"
				rules = append(rules, rule)
			} else {
				appendRoutes(rule, selected, tag(r.Outbound), true)
			}
			if inboundOnly {
				for _, id := range sharedTags {
					if len(selected) == 0 || slices.Contains(selected, id) {
						covered[id] = true
					}
				}
			}
		}
	}
	if final == "reject" {
		rules = append(rules, map[string]any{"action": "reject"})
		final = "direct"
	} else if len(sharedTags) > 0 {
		appendRoutes(nil, nil, tag(final), false)
		rules = append(rules, map[string]any{"inbound": sharedTags, "action": "reject"})
	}
	route := map[string]any{"rules": rules, "final": tag(final), "default_domain_resolver": "sb-egress-dns"}
	if len(geo.definitions) > 0 {
		route["rule_set"] = geo.definitions
	}
	return map[string]any{"outbounds": outbounds, "dns": dns, "route": route}
}

func singboxAndCondition(match, other map[string]any) map[string]any {
	if len(other) == 0 {
		return match
	}
	return map[string]any{"type": "logical", "mode": "and", "rules": []map[string]any{match, other}}
}
