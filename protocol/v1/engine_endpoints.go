package v1

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

const EngineEndpointsCapability = "engine.endpoints.v1"

// EndpointCommandDigest binds addresses to the deployed services and credentials.
// Lifecycle operations preserve their mapping across revisions and upgrades.
func EndpointCommandDigest(c EngineCommand) string {
	c.ReleaseSHA256 = ""
	c.RelayAdmissionOnly = false
	c.Revision, c.Version, c.RunIntent, c.AllowUnreachable = 0, "", "", false
	// A certificate rotation preserves the endpoint mapping at the same engine revision.
	if c.UsesPanelCertificate() {
		c.Services = append([]*EngineService(nil), c.Services...)
		for i, service := range c.Services {
			if service != nil && service.CertificateSource == "panel" {
				copy := *service
				copy.CertificateVersion = nil
				copy.CertificateSHA256 = ""
				c.Services[i] = &copy
			}
		}
	}
	raw, _ := json.Marshal(c)
	hash := sha256.Sum256(raw)
	return hex.EncodeToString(hash[:])
}

func (b EngineEndpointBackup) Matches(id string, c EngineCommand) bool {
	if id != b.EngineID || c.Name != b.Name || b.CommandSHA256 != EndpointCommandDigest(c) || b.Endpoints == nil || len(b.Endpoints) > len(c.Services) {
		return false
	}
	services := make(map[string]*EngineService, len(c.Services))
	for _, s := range c.Services {
		if s == nil {
			return false
		}
		services[s.ID] = s
	}
	for _, ep := range b.Endpoints {
		if ep == nil || services[ep.ServiceID] == nil || !engineHost(ep.Host) || ep.Port < 1 || ep.Port > 65535 {
			return false
		}
		svc := services[ep.ServiceID]
		if svc.HoppingPorts != "" || ep.HoppingPorts != "" || ep.HopInterval != 0 {
			public, ok := ParseHoppingPorts(ep.HoppingPorts)
			local, mapped := ParseHoppingPorts(svc.HoppingPorts)
			if !ok || !mapped || svc.Protocol != "hysteria2" || len(public) != len(local) || ep.HopInterval < 5 || ep.HopInterval > 86400 {
				return false
			}
			for i, r := range public {
				if r.End-r.Start != local[i].End-local[i].Start {
					return false
				}
			}
		}
		delete(services, ep.ServiceID)
	}
	return true
}
