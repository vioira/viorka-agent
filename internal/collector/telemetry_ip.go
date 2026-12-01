package collector

import (
	"context"
	"fmt"
	"math"
	"time"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

// TelemetryPublicIP owns the slow address cache independently of OS/full
// collection. Call from its own bounded worker, never the fast sampler/writer.
type TelemetryPublicIP struct {
	readUptime  func(context.Context) *v1.TelemetryUptime
	addresses   *PublicIPs
	lastRefresh time.Time
	cached      *v1.TelemetryPublicIP
	sequence    uint64
}

func NewTelemetryPublicIP(addresses *PublicIPs) *TelemetryPublicIP {
	return &TelemetryPublicIP{addresses: addresses, readUptime: NewMetrics().sampleUptime}
}
func (t *TelemetryPublicIP) Sample(ctx context.Context, at time.Time) (*v1.TelemetryPublicIP, error) {
	return t.SampleWithUptime(ctx, at, false)
}
func (t *TelemetryPublicIP) SampleWithUptime(ctx context.Context, at time.Time, includeUptime bool) (*v1.TelemetryPublicIP, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if at.IsZero() {
		return nil, fmt.Errorf("missing public IP sample time")
	}
	copyResult := func() *v1.TelemetryPublicIP {
		v := *t.cached
		v.Errors = append([]string{}, v.Errors...)
		if v.Uptime != nil {
			sample := *v.Uptime
			if sample.Seconds != nil {
				seconds := *sample.Seconds
				sample.Seconds = &seconds
			}
			v.Uptime = &sample
		}
		return &v
	}
	if t.cached != nil && at.Sub(t.lastRefresh) >= 0 && at.Sub(t.lastRefresh) < 600*time.Second {
		return copyResult(), nil
	}
	if t.sequence >= math.MaxInt64 {
		return nil, fmt.Errorf("public IP sequence exhausted")
	}
	// The existing fixed-source HTTP probes have TLS validation and timeouts.
	// Bound the whole two-family refresh as well, including cancellation.
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, 22*time.Second)
	defer cancel()
	v := &v1.TelemetryPublicIP{SampledAt: at.UTC(), Errors: []string{}}
	if includeUptime {
		v.Uptime = t.readUptime(ctx)
	}
	v.Ipv4, v.Ipv6, v.SampledAt = t.addresses.sample(ctx, at)
	if v.Ipv4 == "" {
		v.Errors = append(v.Errors, "ipv4_unavailable")
	}
	if v.Ipv6 == "" {
		v.Errors = append(v.Errors, "ipv6_unavailable")
	}
	if err := parent.Err(); err != nil && (v.Uptime == nil || err == context.Canceled) {
		return nil, err
	}
	t.sequence++
	v.Sequence = t.sequence
	t.cached = v
	t.lastRefresh = at
	return copyResult(), nil
}
