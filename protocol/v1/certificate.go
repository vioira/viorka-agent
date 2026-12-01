package v1

import (
	"errors"
	"regexp"
	"slices"
	"time"
)

const (
	CertificateCapability       = "engine.certificate.v1"
	CertificateSyncOperation    = "certificate.sync"
	CertificateInspectOperation = "certificate.inspect"
)

var certificateDigest = regexp.MustCompile("^[0-9a-f]{64}$")
var certificateID = regexp.MustCompile("^cert_[A-Za-z0-9_-]{1,59}$")

func SupportsCertificateManagement(h Hello) bool {
	return h.OS == "linux" && slices.Contains(h.Capabilities, EngineCapability) && slices.Contains(h.Capabilities, CertificateCapability)
}

func (s EngineService) validCertificateReference() bool {
	switch s.CertificateSource {
	case "", "local":
		return (s.CertificateSource == "" || IsQUICInbound(s.Protocol)) &&
			s.CertificateVersion == nil && s.CertificateSHA256 == ""
	case "panel":
		return IsQUICInbound(s.Protocol) && certificateID.MatchString(s.CertificateID) &&
			s.CertificateVersion != nil && *s.CertificateVersion > 0 && *s.CertificateVersion <= 1<<53-1 &&
			certificateDigest.MatchString(s.CertificateSHA256)
	default:
		return false
	}
}

func (c EngineCommand) UsesPanelCertificate() bool {
	for _, s := range c.Services {
		if s != nil && s.CertificateSource == "panel" {
			return true
		}
	}
	return false
}

func CertificateErrorCode(code string) bool {
	switch code {
	case "cert_invalid_payload", "cert_io_failed", "cert_revision_mismatch", "cert_engine_busy",
		"cert_apply_failed", "cert_handshake_mismatch", "cert_rollback_failed", "cert_result_unknown":
		return true
	}
	return false
}

// ValidateCertificateDispatch binds private material and observations to one
// certificate and one leased task. The envelope separately binds the node.
func (d TaskDispatch) ValidateCertificateDispatch(now time.Time) error {
	bad := errors.New("invalid certificate dispatch")
	if d.ResourceKind != "certificate" || !certificateID.MatchString(d.ResourceID) ||
		d.Attempt == nil || *d.Attempt == 0 || len(d.TaskID) == 0 || len(d.TaskID) > 128 ||
		len(d.IdempotencyKey) == 0 || len(d.IdempotencyKey) > 128 || d.DeadlineAt.IsZero() ||
		d.DeadlineAt.After(now.Add(10*time.Minute)) || d.ConfigSHA256 != "" ||
		d.Engine != nil || d.AgentUpdate != nil || d.UpdateDelivery != nil || d.TrafficCalibration != nil {
		return bad
	}
	switch d.Operation {
	case CertificateInspectOperation:
		c := d.CertificateInspect
		if d.CertificateSync != nil || c == nil || len(c.CertificateIds) != 1 || c.CertificateIds[0] != d.ResourceID {
			return bad
		}
	case CertificateSyncOperation:
		if d.CertificateInspect != nil || !d.CertificateSync.Valid() || d.CertificateSync.CertificateID != d.ResourceID {
			return bad
		}
	default:
		return bad
	}
	return nil
}

func ValidCertificateID(id string) bool { return certificateID.MatchString(id) }

func (c *CertificateSyncCommand) Valid() bool {
	if c == nil || !ValidCertificateID(c.CertificateID) || c.Version == 0 || c.Version > 1<<53-1 ||
		!certificateDigest.MatchString(c.LeafSHA256) || len(c.FullchainPem) == 0 || len(c.FullchainPem) > 64<<10 ||
		len(c.PrivkeyPem) == 0 || len(c.PrivkeyPem) > 16<<10 || c.Engines == nil || len(c.Engines) > 2 || len(c.RevokedVersions) > 1024 {
		return false
	}
	seenVersions := map[uint64]bool{}
	for _, v := range c.RevokedVersions {
		if v == 0 || v > 1<<53-1 || v == c.Version || seenVersions[v] {
			return false
		}
		seenVersions[v] = true
	}
	engines := map[string]bool{}
	for _, e := range c.Engines {
		if e == nil || !relayRuleID.MatchString(e.EngineID) || (e.Name != "sing-box" && e.Name != "xray") || engines[e.Name] || e.ExpectedRevision == 0 || e.ExpectedRevision > 1<<53-1 ||
			(e.RunIntent != "running" && e.RunIntent != "stopped") || len(e.ServiceIds) == 0 || len(e.ServiceIds) > 32 {
			return false
		}
		engines[e.Name] = true
		services := map[string]bool{}
		for _, id := range e.ServiceIds {
			if !relayRuleID.MatchString(id) || services[id] {
				return false
			}
			services[id] = true
		}
	}
	return true
}
