package v1

import "net/netip"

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
