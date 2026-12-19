package v1

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
)

const (
	EngineSingboxAdmissionCapability = "engine.singbox.admission.v1"
	EngineSingboxAdmissionOperation  = "engine.singbox.admission"
	MaxSingboxBlocks                 = MaxSingboxActiveGrants + 32
)

// Blocks is the complete deny list for one engine. A missing list must never
// be decoded as a request to release everyone. Only the Agent resolves the
// opaque IDs to actual listeners, authenticated users and socket marks.
func (p *EngineSingboxAdmission) Valid() bool {
	if p == nil || p.Sequence == 0 || p.Sequence > 1<<53-1 || p.Blocks == nil || len(p.Blocks) > MaxSingboxBlocks {
		return false
	}
	seen := map[[2]string]bool{}
	services, grants := 0, 0
	for _, b := range p.Blocks {
		if b == nil {
			return false
		}
		k := [2]string{b.ServiceID, b.GrantID}
		if seen[k] {
			return false
		}
		seen[k] = true
		switch b.Reason {
		case "exhausted", "expired", "member_disabled":
		case "listener_meter_waiting", "listener_meter_stale":
			if b.ServiceID == "" {
				return false
			}
		case "grant_meter_stale":
			if b.GrantID == "" {
				return false
			}
		default:
			return false
		}
		if b.GrantID != "" {
			grants++
			if !relayRuleID.MatchString(b.GrantID) || b.ServiceID != "" || b.Assignment != "" || b.Version == nil || b.CredentialVersion == nil || *b.CredentialVersion == 0 || *b.CredentialVersion > *b.Version || *b.Version > 1<<53-1 {
				return false
			}
		} else {
			services++
			if !relayRuleID.MatchString(b.ServiceID) || !singboxBatchID.MatchString(b.Assignment) || b.Version != nil || b.CredentialVersion != nil {
				return false
			}
		}
	}
	raw, err := json.Marshal(p)
	return err == nil && len(raw) <= MaxSingboxUserBatchBytes && services <= 32 && grants <= MaxSingboxActiveGrants
}

// Inspect addresses the same policy as the original mutation.
func (p EngineSingboxAdmission) Digest() string {
	p.Inspect = false
	raw, _ := json.Marshal(p)
	hash := sha256.Sum256(raw)
	return hex.EncodeToString(hash[:])
}

func (r *EngineSingboxAdmissionResult) Valid() bool {
	if r == nil || r.Sequence == 0 || r.Sequence > 1<<53-1 || !ValidEngineReleaseDigest(r.PolicySHA256) || r.SampledAt.IsZero() || len(r.Meters) > MaxSingboxBlocks {
		return false
	}
	if r.ObservedSequence != nil && (r.State != "drift" || *r.ObservedSequence < r.Sequence || *r.ObservedSequence > 1<<53-1) {
		return false
	}
	switch r.State {
	case "applied", "cleanup_pending":
	case "absent", "drift", "meter_pending", "unprotected":
		return len(r.Meters) == 0
	default:
		return false
	}
	seen := map[[2]string]bool{}
	for _, m := range r.Meters {
		if m == nil || !singboxBatchID.MatchString(m.Epoch) || m.Up > math.MaxInt64 || m.Down > math.MaxInt64 {
			return false
		}
		if m.GrantID != "" {
			if m.ServiceID != "" || !relayRuleID.MatchString(m.GrantID) {
				return false
			}
		} else if !relayRuleID.MatchString(m.ServiceID) || m.Down != 0 {
			return false
		}
		k := [2]string{m.ServiceID, m.GrantID}
		if seen[k] {
			return false
		}
		seen[k] = true
	}
	raw, err := json.Marshal(r)
	return err == nil && len(raw) <= MaxSingboxUserBatchBytes
}
