package v1

import (
	"crypto/ecdh"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

const RelayProbeCapability = "engine.relay.probe.v1"
const EngineRelayAdmissionCapability = "engine.relay.admission.v1"
const RealmUDPCapability = "engine.relay.udp.v1"

var relayRuleID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func ValidRelayProbeResult(request *RelayProbe, result *RelayProbeResult) bool {
	if request == nil || result == nil || result.RuleID != request.RuleID || result.AppliedRevision != request.AppliedRevision {
		return false
	}
	switch result.Listen {
	case "passed", "timeout", "refused", "unreachable":
	default:
		return false
	}
	switch result.Dial {
	case "passed", "dns", "timeout", "refused", "unreachable":
		return true
	}
	return false
}

const Hysteria2Capability = "engine.inbound.hysteria2.v1"
const Hysteria2OptionsCapability = "engine.inbound.hysteria2.options.v1"

func (c EngineCommand) UsesHysteria2Options() bool {
	for _, s := range c.Services {
		if s != nil && (s.Masquerade != "" || s.Obfs != "") {
			return true
		}
	}
	return false
}

// ValidHysteria2Options checks the non-secret settings shared by drafts and
// engine commands. Page text is plain text, never a URL, path or HTML template.
func ValidHysteria2Options(protocol, page, title, body, origin, obfs string) bool {
	if page != "static" && (title != "" || body != "") || page != "proxy" && origin != "" ||
		obfs != "" && obfs != "salamander" || protocol != "hysteria2" && (page != "" || obfs != "") {
		return false
	}
	switch page {
	case "":
		return true
	case "static":
		return utf8.ValidString(title) && utf8.ValidString(body) &&
			utf8.RuneCountInString(title) <= 80 && utf8.RuneCountInString(body) <= 400 &&
			strings.IndexFunc(title, unicode.IsControl) < 0 &&
			strings.IndexFunc(body, func(r rune) bool { return r != '\n' && unicode.IsControl(r) }) < 0
	case "proxy":
		return MasqueradeHost(origin) != ""
	default:
		return false
	}
}

// MasqueradeHost accepts only a bare HTTPS DNS origin. Check resolved
// addresses again on the host that will actually run the inbound.
func MasqueradeHost(origin string) string {
	if len(origin) > 269 || !strings.HasPrefix(origin, "https://") || strings.ContainsAny(origin, "?#") {
		return ""
	}
	u, err := url.Parse(origin)
	if err != nil || u.User != nil || u.Path != "" && u.Path != "/" || u.RawPath != "" ||
		u.Host != u.Hostname() && u.Host != u.Hostname()+":443" || !RealityDNSName(u.Hostname()) {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	for _, suffix := range []string{".localhost", ".local", ".lan", ".internal", ".localdomain", ".arpa", ".onion", ".invalid", ".test", ".example"} {
		if strings.HasSuffix(host, suffix) {
			return ""
		}
	}
	return host
}

var salamanderPassword = regexp.MustCompile("^[0-9a-f]{64}$")

func ValidHysteria2ObfsPassword(password string) bool {
	return salamanderPassword.MatchString(password)
}

const TUICCapability = "engine.inbound.tuic.v1"

func IsQUICInbound(protocol string) bool { return protocol == "hysteria2" || protocol == "tuic" }

func InboundNetwork(protocol string) string {
	if IsQUICInbound(protocol) || protocol == "udp" {
		return "udp"
	}
	return "tcp"
}

var tuicUUID = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

const SOCKS5InboundCapability = "engine.inbound.socks5.v1"
const HTTPInboundCapability = "engine.inbound.http.v1"

func IsPlainProxyInbound(protocol string) bool { return protocol == "socks5" || protocol == "http" }

// The SOCKS5 username/password subnegotiation uses one-octet lengths, and
// HTTP Basic uses a colon to separate the username from the password.
var plainProxyCredential = regexp.MustCompile(`^[!-~]{1,255}$`)

func validPlainProxyCredentials(s *EngineService) bool {
	return plainProxyCredential.MatchString(s.Username) && !strings.Contains(s.Username, ":") && plainProxyCredential.MatchString(s.Password)
}

const ShadowsocksInboundCapability = "engine.inbound.shadowsocks.v1"

const ShadowsocksOutboundCapability = "engine.outbound.shadowsocks.v1"
const EngineOutboundIPModeCapability = "engine.outbound.ip_mode.v1"

const EngineCapability = "engine.manage.v9"
const EngineUserCapability = "engine.user.xray.v1"
const EngineUserListOperation = "engine.user.list"
const EngineUserOperation = "engine.user.change"
const EngineSingboxUserCapability = "engine.user.singbox.v1"
const EngineSingboxUserOperation = "engine.singbox.users"

const MaxSingboxUserChanges = 96
const MaxSingboxActiveGrants = 256

// Leave room for the management envelope, task metadata and engine revision.
const MaxSingboxUserBatchBytes = 56 << 10

var singboxBatchID = regexp.MustCompile(`^[0-9a-f]{32}$`)

// SingboxSharedServiceSupported is the pinned engine's personal credential matrix.
// VLESS REALITY uses the implicit protocol in EngineService.
func SingboxSharedServiceSupported(protocol, method string) bool {
	switch protocol {
	case "", "hysteria2", "tuic", "socks5", "http":
		return method == ""
	case "shadowsocks":
		return ShadowsocksKeySize(method) >= 0 && method != "2022-blake3-chacha20-poly1305"
	}
	return false
}

// ValidSingboxSharedCredentials checks the credential against the published
// service after the Agent has verified the batch and found the service.
func ValidSingboxSharedCredentials(service *EngineService, grant *EngineSingboxGrantChange) bool {
	if service == nil || grant == nil || !service.SharedUsers || !SingboxSharedServiceSupported(service.Protocol, service.Method) {
		return false
	}
	user, password, uuid := grant.Username, grant.Password, grant.Uuid
	if service.Protocol == "socks5" || service.Protocol == "http" {
		return uuid == "" && plainProxyCredential.MatchString(user) && !strings.Contains(user, ":") && plainProxyCredential.MatchString(password)
	}
	if user != "" {
		return false
	}
	switch service.Protocol {
	case "":
		return password == "" && tuicUUID.MatchString(uuid)
	case "hysteria2":
		return uuid == "" && len(password) > 0 && len(password) <= 1024
	case "tuic":
		return tuicUUID.MatchString(uuid) && len(password) > 0 && len(password) <= 1024
	case "shadowsocks":
		return uuid == "" && ValidShadowsocksPassword(service.Method, password) && password != service.Password
	}
	return false
}

func validSingboxUserBatch(batch *EngineSingboxUserBatch) bool {
	if !singboxBatchID.MatchString(batch.BatchID) {
		return false
	}
	switch batch.Action {
	case "inspect", "collect":
		return len(batch.Changes) == 0 && len(batch.Settled) == 0
	case "settle":
		return len(batch.Changes) == 0 && len(batch.Settled) > 0 && validSingboxCounters(batch.Settled)
	case "sync":
	default:
		return false
	}
	if len(batch.Settled) != 0 || len(batch.Changes) == 0 || len(batch.Changes) > MaxSingboxUserChanges {
		return false
	}
	seen := make(map[string]bool, len(batch.Changes))
	for _, grant := range batch.Changes {
		if grant == nil || !relayRuleID.MatchString(grant.GrantID) || seen[grant.GrantID] || !relayRuleID.MatchString(grant.ServiceID) ||
			grant.Version == 0 || grant.Version > 1<<53-1 || grant.CredentialVersion == 0 || grant.CredentialVersion > grant.Version {
			return false
		}
		seen[grant.GrantID] = true
		switch grant.Action {
		case "ensure":
			if grant.Uuid == "" && grant.Password == "" || grant.Uuid != "" && !tuicUUID.MatchString(grant.Uuid) ||
				len(grant.Password) > 1024 || grant.Username != "" && (!plainProxyCredential.MatchString(grant.Username) || strings.Contains(grant.Username, ":")) {
				return false
			}
		case "revoke":
			if grant.Uuid != "" || grant.Username != "" || grant.Password != "" {
				return false
			}
		default:
			return false
		}
	}
	encoded, err := json.Marshal(batch)
	return err == nil && len(encoded) <= MaxSingboxUserBatchBytes
}

func ValidSingboxCounter(sample *EngineSingboxCounter) bool {
	return sample != nil && relayRuleID.MatchString(sample.ServiceID) && relayRuleID.MatchString(sample.GrantID) &&
		sample.CredentialVersion > 0 && sample.CredentialVersion <= 1<<53-1 && singboxBatchID.MatchString(sample.Generation) &&
		sample.Uplink <= math.MaxInt64 && sample.Downlink <= math.MaxInt64 && (!sample.Missing || sample.Uplink == 0 && sample.Downlink == 0)
}

func validSingboxCounters(samples []*EngineSingboxCounter) bool {
	if len(samples) > MaxSingboxUserChanges {
		return false
	}
	type identity struct {
		grant, generation string
		credential        uint64
	}
	seen := make(map[identity]bool, len(samples))
	for _, sample := range samples {
		if !ValidSingboxCounter(sample) {
			return false
		}
		key := identity{sample.GrantID, sample.Generation, sample.CredentialVersion}
		if seen[key] {
			return false
		}
		seen[key] = true
	}
	return true
}

// ValidSingboxBatchResult checks reply shape. The receiver also matches every
// result to the authenticated node, dispatched attempt and persisted intent.
func ValidSingboxBatchResult(result *EngineSingboxBatchResult) bool {
	if result == nil || !singboxBatchID.MatchString(result.BatchID) {
		return false
	}
	switch result.State {
	case "absent", "pending", "settled":
		return len(result.Grants) == 0 && len(result.Counters) == 0
	case "collected":
		return len(result.Grants) == 0 && validSingboxCounters(result.Counters)
	case "applied", "rolled_back":
	default:
		return false
	}
	if len(result.Counters) != 0 || len(result.Grants) > MaxSingboxUserChanges {
		return false
	}
	seen := make(map[string]bool, len(result.Grants))
	for _, grant := range result.Grants {
		if grant == nil || !relayRuleID.MatchString(grant.ServiceID) || !relayRuleID.MatchString(grant.GrantID) || seen[grant.GrantID] ||
			grant.Version == 0 || grant.Version > 1<<53-1 || grant.CredentialVersion == 0 || grant.CredentialVersion > grant.Version || grant.Present != (grant.Meter != nil) {
			return false
		}
		if meter := grant.Meter; meter != nil && (!ValidSingboxCounter(meter) || meter.Missing || meter.ServiceID != grant.ServiceID ||
			meter.GrantID != grant.GrantID || meter.CredentialVersion != grant.CredentialVersion) {
			return false
		}
		seen[grant.GrantID] = true
	}
	return true
}

type EngineUserTraffic = TelemetryEngineUserTraffic

const EngineRecoveryCapability = "engine.recovery.v1"
const EngineRecoverOperation = "engine.recover"

func (c EngineCommand) UsesSharedUsers() bool {
	for _, svc := range c.Services {
		if svc != nil && svc.SharedUsers {
			return true
		}
	}
	return false
}

func EngineOperation(op string) bool {
	switch op {
	case "engine.install", "engine.upgrade", "engine.start", "engine.stop", "engine.uninstall", "engine.apply", "engine.inspect", EngineRecoverOperation, EngineUserOperation, EngineUserListOperation, EngineSingboxUserOperation, EngineSingboxAdmissionOperation:
		return true
	}
	return false
}

func (u EngineUserChange) Valid() bool {
	if !relayRuleID.MatchString(u.GrantID) || !relayRuleID.MatchString(u.ServiceID) || u.Version == 0 || u.Version > 1<<53-1 {
		return false
	}
	switch u.Action {
	case "ensure":
		return tuicUUID.MatchString(u.Uuid)
	case "revoke", "inspect":
		return u.Uuid == ""
	}
	return false
}

func (c EngineCommand) InspectInstalledRevision(operation string) bool {
	return operation == "engine.inspect" && !c.IncludeConfig && !c.RecoveryCheck && c.RelayProbe == nil
}

const EngineDownloadProxyCapability = "engine.download.proxy.v1"

func (c EngineCommand) Validate(operation string) error {
	bad := errors.New("invalid engine command")
	if !EngineVersionSupported(c.Name, c.Version) {
		return bad
	}
	download := operation == "engine.install" || operation == "engine.upgrade"
	if c.ReleaseProxy != "" && (!download || !ValidUpdateProxy(c.ReleaseProxy)) {
		return bad
	}
	if download && !ValidEngineReleaseDigest(c.ReleaseSHA256) || !download && c.ReleaseSHA256 != "" {
		return bad
	}
	if c.RelayAdmissionOnly && (operation != "engine.apply" || c.Name != "realm") {
		return bad
	}
	singbox := c.Name == "sing-box"
	if c.SingboxMetering && (!singbox || operation != "engine.install" && operation != "engine.apply") {
		return bad
	}
	if (operation == EngineSingboxAdmissionOperation) != (c.SingboxAdmission != nil) || c.SingboxAdmission != nil && (!singbox || c.Revision == 0 || c.AllowUnreachable || !c.SingboxAdmission.Valid()) {
		return bad
	}
	if (operation == EngineSingboxUserOperation) != (c.SingboxUsers != nil) {
		return bad
	}
	if batch := c.SingboxUsers; batch != nil && (!singbox || c.Revision == 0 || c.AllowUnreachable || !validSingboxUserBatch(batch)) {
		return bad
	}
	if (operation == EngineUserListOperation) != (c.UserList != nil) {
		return bad
	}
	if l := c.UserList; l != nil {
		if c.Name != "xray" || c.Revision == 0 || c.RunIntent != "running" || c.AllowUnreachable || (l.After == "") != (l.Generation == "") {
			return bad
		}
		if l.After != "" && (!relayRuleID.MatchString(l.After) || len(l.Generation) != 32 || strings.ToLower(l.Generation) != l.Generation) {
			return bad
		}
		if _, err := hex.DecodeString(l.Generation); err != nil {
			return bad
		}
	}
	if (operation == EngineUserOperation) != (c.UserChange != nil) {
		return bad
	}
	if c.UserChange != nil && (c.Name != "xray" || c.Revision == 0 || c.RunIntent != "running" || c.AllowUnreachable || !c.UserChange.Valid()) {
		return bad
	}
	if operation == EngineRecoverOperation && (c.Revision != 0 || c.RunIntent != "running" || c.AllowUnreachable) {
		return bad
	}
	if p := c.RelayProbe; p != nil && (operation != "engine.inspect" || c.Name != "realm" || c.IncludeConfig || c.RecoveryCheck || c.AllowUnreachable || !relayRuleID.MatchString(p.RuleID) || p.AppliedRevision == 0 || p.AppliedRevision >= c.Revision) {
		return bad
	}
	if (c.IncludeConfig || c.RecoveryCheck) && operation != "engine.inspect" || c.IncludeConfig && c.RecoveryCheck {
		return bad
	}
	if err := c.ValidateRouting(operation); err != nil {
		return err
	}
	if !EngineOperation(operation) || c.Revision > 1<<53-1 || (c.RunIntent != "running" && c.RunIntent != "stopped") || len(c.Services) > 32 {
		return bad
	}
	if operation != "engine.apply" && len(c.Services) != 0 {
		return bad
	}
	if operation == "engine.apply" && c.Revision == 0 {
		return bad
	}
	seen := map[string]bool{}
	for index, s := range c.Services {
		if s == nil || len(s.ID) < 1 || len(s.ID) > 64 || seen[s.ID] || len(s.Name) < 1 || len(s.Name) > 128 {
			return bad
		}
		seen[s.ID] = true
		for _, ch := range s.ID {
			if !(ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || ch == '-' || ch == '_') {
				return bad
			}
		}
		a, e := netip.ParseAddr(s.ListenHost)
		if e != nil || a.Zone() != "" || a.Is4In6() || a.IsMulticast() || s.ListenPort < 1 || s.ListenPort > 65535 {
			return bad
		}
		if !ValidHysteria2Options(s.Protocol, s.Masquerade, s.MasqueradeTitle, s.MasqueradeBody, s.MasqueradeUrl, s.Obfs) ||
			(s.Obfs == "") != (s.ObfsPassword == "") ||
			s.Obfs != "" && (!ValidHysteria2ObfsPassword(s.ObfsPassword) || s.ObfsPassword == s.Password) {
			return bad
		}
		if s.HoppingPorts != "" {
			if _, ok := ParseHoppingPorts(s.HoppingPorts); !ok || s.Protocol != "hysteria2" || a.IsLoopback() {
				return bad
			}
		}
		for _, other := range c.Services[:index] {
			if other == nil {
				return bad
			}
			if InboundNetwork(s.Protocol) == InboundNetwork(other.Protocol) && PortSetsOverlap(int(s.ListenPort), s.HoppingPorts, int(other.ListenPort), other.HoppingPorts) {
				b, _ := netip.ParseAddr(other.ListenHost)
				if a == b || a == netip.IPv6Unspecified() || b == netip.IPv6Unspecified() || a.Is4() == b.Is4() && (a.IsUnspecified() || b.IsUnspecified()) {
					return bad
				}
			}
		}
		if s.AdmissionBlocked && c.Name != "realm" {
			return bad
		}
		if s.SharedUsers {
			switch c.Name {
			case "xray":
				if s.Protocol != "" || s.Uuid != "" {
					return bad
				}
			case "sing-box":
				if !singbox || !c.SingboxMetering || !SingboxSharedServiceSupported(s.Protocol, s.Method) || s.Username != "" || s.Uuid != "" {
					return bad
				}
				if s.Protocol == "shadowsocks" && ShadowsocksKeySize(s.Method) > 0 {
					if !ValidShadowsocksPassword(s.Method, s.Password) {
						return bad
					}
				} else if s.Password != "" {
					return bad
				}
			default:
				return bad
			}
		}
		if !s.validCertificateReference() {
			return bad
		}
		if IsPlainProxyInbound(s.Protocol) {
			if c.Name == "realm" || !s.SharedUsers && !validPlainProxyCredentials(s) ||
				s.Method != "" || s.CertificateID != "" || s.TargetHost != "" || s.TargetPort != 0 ||
				s.ServerName != "" || s.PrivateKey != "" || s.Uuid != "" || len(s.ShortIds) != 0 {
				return bad
			}
			continue
		}
		if s.Username != "" {
			return bad
		}
		if IsQUICInbound(s.Protocol) {
			if c.Name == "realm" || s.Protocol == "tuic" && c.Name != "sing-box" || !engineHost(s.ServerName) || s.Method != "" || s.TargetHost != "" || s.TargetPort != 0 || s.PrivateKey != "" || len(s.ShortIds) != 0 ||
				!s.SharedUsers && (len(s.Password) == 0 || len(s.Password) > 1024 || s.Protocol == "tuic" && !tuicUUID.MatchString(s.Uuid) || s.Protocol == "hysteria2" && s.Uuid != "") {
				return bad
			}
			if _, err := netip.ParseAddr(s.ServerName); err == nil {
				return bad
			}
			continue
		}
		if s.CertificateID != "" {
			return bad
		}
		if s.Protocol == "shadowsocks" {
			if c.Name == "realm" || !s.SharedUsers && !ValidShadowsocksPassword(s.Method, s.Password) || s.TargetHost != "" || s.TargetPort != 0 || s.ServerName != "" || s.PrivateKey != "" || s.Uuid != "" || len(s.ShortIds) != 0 {
				return bad
			}
			continue
		}
		if (s.Protocol != "" && !(c.Name == "realm" && s.Protocol == "udp")) || s.Method != "" || s.Password != "" || s.TargetPort < 1 || s.TargetPort > 65535 || !engineHost(s.TargetHost) {
			return bad
		}
		if c.Name == "realm" {
			if s.Uuid != "" || s.PrivateKey != "" || len(s.ShortIds) != 0 || s.ServerName != "" {
				return bad
			}
		} else {
			if !engineHost(s.ServerName) {
				return bad
			}
			if _, err := netip.ParseAddr(s.ServerName); err == nil {
				return bad
			}
			if !s.SharedUsers && !tuicUUID.MatchString(s.Uuid) {
				return bad
			}
			key, err := base64.RawURLEncoding.DecodeString(s.PrivateKey)
			if err != nil {
				return bad
			}
			if _, err = ecdh.X25519().NewPrivateKey(key); err != nil {
				return bad
			}
			if len(s.ShortIds) < 1 || len(s.ShortIds) > 8 {
				return bad
			}
			seenIDs := map[string]bool{}
			for _, id := range s.ShortIds {
				short, err := hex.DecodeString(id)
				if err != nil || len(short) < 1 || len(short) > 8 || seenIDs[strings.ToLower(id)] {
					return bad
				}
				seenIDs[strings.ToLower(id)] = true
			}
		}
	}
	return nil
}
func engineHost(s string) bool {
	if a, e := netip.ParseAddr(s); e == nil {
		return a.Zone() == "" && !a.IsUnspecified() && !a.IsMulticast()
	}
	if len(s) < 1 || len(s) > 253 {
		return false
	}
	for _, l := range strings.Split(s, ".") {
		if len(l) < 1 || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
			return false
		}
		for _, c := range l {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

func EngineErrorCode(code string) bool {
	switch code {
	case "engine_config_unavailable", "engine_dependency_missing", "engine_dependency_install_failed", "engine_binary_unusable", "engine_unsupported", "engine_external", "engine_download_failed", "engine_checksum", "engine_invalid_config", "engine_target_unreachable", "engine_port_conflict", "engine_start_failed", "engine_rollback_failed", "engine_io_failed", "engine_meter_counters_remaining", "engine_admission_unavailable", "engine_admission_mismatch", "engine_result_unknown", "deadline_exceeded":
		return true
	}
	return false
}

// ValidEngineDiagnostic bounds untrusted node diagnostics before persistence.
func ValidEngineDiagnostic(d *EngineDiagnostic) bool {
	if d == nil {
		return true
	}
	switch d.Stage {
	case "verify_binary", "install_dependencies", "prepare", "download", "checksum", "extract", "install_binary", "install_service", "backup", "validate", "preflight", "apply_config", "start", "stop", "enable", "disable", "inspect", "health", "rollback", "persist_state", "persist_result":
	default:
		return false
	}
	if !utf8.ValidString(d.Message) || utf8.RuneCountInString(d.Message) < 1 || utf8.RuneCountInString(d.Message) > 512 {
		return false
	}
	for _, r := range d.Message {
		if unicode.IsControl(r) {
			return false
		}
	}
	return (d.HttpStatus == nil || *d.HttpStatus >= 100 && *d.HttpStatus <= 599) && (d.ExitCode == nil || *d.ExitCode <= 255)
}

// ValidateEngineRecovery validates a managed runtime snapshot.
func ValidateEngineRecovery(items []*EngineRecovery) error {
	bad := errors.New("invalid engine recovery")
	if len(items) > 3 {
		return bad
	}
	names, ids := map[string]bool{}, map[string]bool{}
	for _, item := range items {
		if item == nil || item.Command == nil || len(item.EngineID) < 1 || len(item.EngineID) > 64 || ids[item.EngineID] || names[item.Command.Name] || (item.Status != "running" && item.Status != "stopped") {
			return bad
		}
		for _, c := range item.EngineID {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
				return bad
			}
		}
		if item.Command.Validate("engine.apply") != nil || item.Unconfigured && (item.Status != "stopped" || len(item.Command.Services) != 0 || item.Command.Routing != nil || item.Command.OutboundIpMode != "" || len(item.Command.Outbounds) != 0 || item.EndpointBackup != nil) || item.EndpointBackup != nil && !item.EndpointBackup.Matches(item.EngineID, *item.Command) {
			return bad
		}
		names[item.Command.Name] = true
		ids[item.EngineID] = true
	}
	return nil
}
