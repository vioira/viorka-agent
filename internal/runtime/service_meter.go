package runtime

import (
	"context"
	"time"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

// ServiceMeterStatus describes the last kernel observation, independently of
// peer discovery and of per-user traffic collected by the proxy itself.
func (m *Managed) ServiceMeterStatus() string {
	if m != nil {
		if status := m.meterStatus.Load(); status != nil {
			return *status
		}
	}
	return v1.ServiceMeterWaiting
}

func (m *Managed) rememberMeterStatus(status string) {
	if status == v1.ServiceMeterMismatch || status == v1.ServiceMeterBusy || m.ServiceMeterStatus() == status {
		return
	}
	m.meterStatus.Store(&status)
}

// ReadServiceMeters is read-only. In particular a request cannot install
// rules, choose a file path or cause a counter reset.
func (m *Managed) ReadServiceMeters(ctx context.Context, q v1.TelemetryServiceMeterRequest) v1.TelemetryServiceMeterResult {
	result := v1.TelemetryServiceMeterResult{Status: v1.ServiceMeterWaiting}
	if m != nil && q.Valid() {
		result.Status, result.Samples = m.readServiceMeters(ctx, q)
		m.rememberMeterStatus(result.Status)
	}
	result.SampledAt = time.Now().UTC()
	return result
}
