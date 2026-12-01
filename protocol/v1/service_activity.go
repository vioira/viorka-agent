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
