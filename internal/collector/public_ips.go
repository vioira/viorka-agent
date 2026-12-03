package collector

import (
	"context"
	"sync"
	"time"

	"github.com/vioira/viorka-agent/internal/network"
)

type addressObservation struct {
	at    time.Time
	value string
}

type addressFamily struct {
	mu           sync.Mutex
	observation  addressObservation
	until        time.Time
	failureDelay time.Duration
	flight       chan struct{}
}

// PublicIPs is owned by one Agent run. Both reporting protocols observe the
// same fixed-source probes. DNS and network I/O never run under a cache lock.
type PublicIPs struct {
	v4, v6 addressFamily
	lookup func(context.Context, bool) (string, error)
	budget *network.ProbeBudget
}

func NewPublicIPs(servers ...string) *PublicIPs {
	return &PublicIPs{lookup: publicIPLookup(servers)}
}

// WithBudget sets the Agent's diagnostic network budget before sampling starts.
func (p *PublicIPs) WithBudget(budget *network.ProbeBudget) *PublicIPs {
	p.budget = budget
	return p
}

func (p *PublicIPs) lookupWithBudget(ctx context.Context, ipv4 bool) (string, error) {
	if err := p.budget.Acquire(ctx); err != nil {
		return "", err
	}
	defer p.budget.Release()
	return p.lookup(ctx, ipv4)
}

func (p *PublicIPs) family(ctx context.Context, at time.Time, ipv4 bool) addressObservation {
	f := &p.v6
	if ipv4 {
		f = &p.v4
	}
	for ctx.Err() == nil {
		f.mu.Lock()
		if !f.observation.at.IsZero() && at.Before(f.until) {
			value := f.observation
			f.mu.Unlock()
			return value
		}
		if flight := f.flight; flight != nil {
			f.mu.Unlock()
			select {
			case <-flight:
				continue
			case <-ctx.Done():
				return addressObservation{at: at}
			}
		}
		f.flight = make(chan struct{})
		f.mu.Unlock()
		address, err := p.lookupWithBudget(ctx, ipv4)
		observation := addressObservation{at: at}
		if err == nil {
			observation.value = address
		}
		f.mu.Lock()
		if ctx.Err() == nil {
			ttl := 5 * time.Minute
			if err != nil {
				f.failureDelay = min(10*time.Minute, max(ttl, 2*f.failureDelay))
				ttl = f.failureDelay
			} else {
				f.failureDelay = 0
			}
			f.observation = observation
			f.until = at.Add(ttl)
		}
		close(f.flight)
		f.flight = nil
		f.mu.Unlock()
		return observation
	}
	return addressObservation{at: at}
}

// The wire formats have one timestamp for both families. Use the oldest
// successful observation, or the latest failed check when neither is known.
func (p *PublicIPs) sample(ctx context.Context, at time.Time) (ipv4, ipv6 string, sampled time.Time) {
	started := time.Now()
	v4 := p.family(ctx, at, true)
	v6 := p.family(ctx, at.Add(time.Since(started)), false)
	sampled = v4.at
	if v6.value != "" && (v4.value == "" || v6.at.Before(sampled)) ||
		v4.value == "" && v6.value == "" && sampled.Before(v6.at) {
		sampled = v6.at
	}
	return v4.value, v6.value, sampled.UTC()
}
