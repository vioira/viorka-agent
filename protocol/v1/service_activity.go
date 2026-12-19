package v1

import (
	"encoding/json"
	"net/netip"
)

const EngineServiceActivityCapability = "engine.service.activity.v1"

func validServiceActivity(samples []*TelemetryEngineServiceActivity) bool {
	seen := make(map[[2]string]bool, len(samples))
	for _, sample := range samples {
		if sample == nil {
			return false
		}
		key := [2]string{sample.EngineID, sample.ServiceID}
		if seen[key] || (sample.PeerCount == nil && len(sample.Peers) > 0) || (sample.PeerCount != nil && uint64(len(sample.Peers)) > *sample.PeerCount) {
			return false
		}
		seen[key] = true
		for _, peer := range sample.Peers {
			ip, err := netip.ParseAddr(peer)
			if err != nil || ip.Zone() != "" || ip.IsUnspecified() || ip.IsMulticast() || ip.Unmap().String() != peer {
				return false
			}
		}
	}
	return true
}

// Multiple versions may drain simultaneously. Duplicate streams within a
// full sample cannot establish separate billing observations.
func validUserTraffic(samples []*EngineUserTraffic) bool {
	type sampleKey struct {
		engine, service, grant string
		version                uint64
	}
	seen := make(map[sampleKey]struct{}, len(samples))
	for _, sample := range samples {
		if sample == nil {
			return false
		}
		key := sampleKey{sample.EngineID, sample.ServiceID, sample.GrantID, sample.Version}
		if (sample.CredentialVersion == nil) != (sample.EngineRevision == nil) || sample.CredentialVersion != nil && *sample.CredentialVersion > sample.Version {
			return false
		}
		if _, ok := seen[key]; ok {
			return false
		}
		seen[key] = struct{}{}
	}
	return true
}

// A negotiated reader can still lack the kernel support or permissions needed
// for a specific listener. Only a complete, fresh result is a billing baseline.
const (
	EngineServiceMeterCapability = "engine.service.meter.v1"
	ServiceMeterReady            = "ready"
	ServiceMeterDenied           = "permission_denied"
	ServiceMeterUnsupported      = "unsupported"
	ServiceMeterTableError       = "table_error"
	ServiceMeterWaiting          = "waiting"
	ServiceMeterMismatch         = "revision_mismatch"
	ServiceMeterBusy             = "busy"
)

func (q TelemetryServiceMeterRequest) Valid() bool {
	raw, err := json.Marshal(q)
	if err != nil || ValidateTelemetryJSON(raw, "TelemetryServiceMeterRequest", false) != nil {
		return false
	}
	seen := make(map[[2]string]bool, len(q.Targets))
	for _, target := range q.Targets {
		key := [2]string{target.EngineID, target.ServiceID}
		if seen[key] {
			return false
		}
		seen[key] = true
	}
	return true
}

// Matches requires a one-to-one response in request order. Validate the raw
// JSON first so that an omitted byte count can never become an observed zero.
func (r TelemetryServiceMeterResult) Matches(q TelemetryServiceMeterRequest) bool {
	if r.Status != ServiceMeterReady {
		return len(r.Samples) == 0
	}
	if len(q.Targets) == 0 || len(r.Samples) != len(q.Targets) {
		return false
	}
	for i, target := range q.Targets {
		s := r.Samples[i]
		if target == nil || s == nil || s.EngineID != target.EngineID || s.ServiceID != target.ServiceID || s.Revision != target.Revision {
			return false
		}
	}
	return true
}
