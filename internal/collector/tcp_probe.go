package collector

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/vioira/viorka-agent/internal/config"
	"github.com/vioira/viorka-agent/internal/network"
	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

const TCPProbeInterval = 20 * time.Second
const TCPProbeWindow = 120 * time.Second
const tcpProbeSamples = 6

type tcpObservation struct {
	at     time.Time
	ms     float64
	failed bool
}
type rollingProbeHistory struct{ observations []tcpObservation }

// The full worker samples at a scheduled time. A concurrent probe may
// finish between scheduling and reading the snapshot. Retain one previous
// immutable round from the same configuration for that boundary only.
type probeSnapshots struct {
	latest, previous *v1.TelemetryTCPProbeBatch
}

type TCPProbes struct {
	logger    *slog.Logger
	mu        sync.Mutex
	round     sync.Mutex
	stopRound context.CancelFunc
	revision  uint64
	offset    int
	settings  config.TCPProbe
	histories map[string]*rollingProbeHistory
	next      time.Time
	snapshot  atomic.Pointer[probeSnapshots]
	changed   chan struct{}
	lookup    func(context.Context, string) ([]net.IPAddr, error)
	dial      func(context.Context, string, string) (net.Conn, error)
	now       func() time.Time
	budget    *network.ProbeBudget
}

func NewTCPProbes(settings *config.TCPProbe, servers []string, logger ...*slog.Logger) *TCPProbes {
	p := &TCPProbes{lookup: network.NewDNS(servers).LookupIPAddr, dial: (&net.Dialer{}).DialContext, now: time.Now, changed: make(chan struct{}, 1)}
	if len(logger) > 0 {
		p.logger = logger[0]
	}
	p.Configure(settings)
	return p
}
func (p *TCPProbes) Changes() <-chan struct{} { return p.changed }

// WithBudget sets the Agent's diagnostic network budget before sampling starts.
func (p *TCPProbes) WithBudget(budget *network.ProbeBudget) *TCPProbes {
	p.budget = budget
	return p
}

func (p *TCPProbes) HasTargets() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.settings.Targets) != 0
}

func (p *TCPProbes) Configure(settings *config.TCPProbe) {
	p.mu.Lock()
	defer p.mu.Unlock()
	next := config.TCPProbe{TimeoutMS: 1000}
	if settings != nil {
		next = *settings
		next.Targets = slices.Clone(settings.Targets)
	}
	sameTargets := slices.Equal(p.settings.Targets, next.Targets)
	if sameTargets && p.settings.TimeoutMS == next.TimeoutMS && p.settings.Concurrency == next.Concurrency {
		return
	}
	if p.stopRound != nil {
		p.stopRound()
	}
	if !sameTargets {
		// Match equivalent spellings only on reconfiguration. Samples and
		// published batches remain keyed by the configured target text.
		previous := make(map[string]*rollingProbeHistory, len(p.histories))
		for target, history := range p.histories {
			if key, err := v1.ProbeTargetKey(target); err == nil {
				previous[key] = history
			}
		}
		histories := map[string]*rollingProbeHistory{}
		for _, target := range next.Targets {
			if key, err := v1.ProbeTargetKey(target); err == nil && previous[key] != nil {
				histories[target] = previous[key]
			}
		}
		p.histories = histories
		p.offset = 0
	}
	p.settings = next
	p.revision++
	p.snapshot.Store(nil)
	p.next = time.Time{}
	select {
	case p.changed <- struct{}{}:
	default:
	}
}

// Snapshot never changes the original batch time or performs network I/O.
func (p *TCPProbes) Snapshot(at time.Time) *v1.TelemetryTCPProbeBatch {
	rounds := p.snapshot.Load()
	if rounds == nil {
		return nil
	}
	snapshot := rounds.latest
	if snapshot.SampledAt.After(at) {
		snapshot = rounds.previous
	}
	if snapshot == nil || snapshot.SampledAt.After(at) || at.Sub(snapshot.SampledAt) >= TCPProbeWindow {
		return nil
	}
	return snapshot // Published batches and their targets are immutable.
}

// Sample performs one bounded round and publishes all targets atomically.
func (p *TCPProbes) Sample(ctx context.Context, at time.Time) (*v1.TelemetryTCPProbeBatch, error) {
	if !p.round.TryLock() {
		return p.Snapshot(at), nil
	}
	defer p.round.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p.mu.Lock()
	if at.Before(p.next) || len(p.settings.Targets) == 0 {
		p.mu.Unlock()
		return p.Snapshot(at), nil
	}
	// Register cancellation while reading the revision so Configure cannot
	// miss an old round that is just about to start.
	settings, revision, offset := p.settings, p.revision, p.offset
	roundCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	p.stopRound = cancel
	p.mu.Unlock()
	targets := settings.Targets
	observations := make([]tcpObservation, len(targets))
	localErrors := make([]error, len(targets))
	limit := settings.Concurrency
	if limit == 0 {
		limit = v1.DefaultTCPProbeConcurrency
		if p.budget != nil {
			limit = uint64(p.budget.Limit())
		}
	}
	workers := min(len(targets), int(min(limit, v1.MaxTCPProbeConcurrency)))
	var dedicated *network.ProbeBudget
	if p.budget != nil && workers > p.budget.Limit() {
		// Only line probes may use the extra slots, and only for this round.
		dedicated = network.NewProbeBudget(workers - p.budget.Limit())
	}
	var next atomic.Int32
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for roundCtx.Err() == nil {
				index := int(next.Add(1)) - 1
				if index >= len(targets) {
					return
				}
				i := (index + offset) % len(targets)
				ms, ok, err := p.measure(roundCtx, targets[i], settings.TimeoutMS, dedicated)
				if roundCtx.Err() != nil {
					return
				}
				localErrors[i] = err
				observations[i] = tcpObservation{p.now(), ms, !ok}
			}
		})
	}
	wg.Wait()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stopRound = nil
	roundErr := ctx.Err()
	if roundErr != nil && !errors.Is(roundErr, context.DeadlineExceeded) {
		return nil, roundErr
	}
	if revision != p.revision {
		return nil, nil
	}
	histories := make(map[string]*rollingProbeHistory, len(targets))
	completed := p.now()
	cutoff := completed.Add(-TCPProbeWindow)
	batch := &v1.TelemetryTCPProbeBatch{SampledAt: completed.UTC(), Targets: make([]*v1.TelemetryTCPProbe, 0, len(p.settings.Targets))}
	for i, target := range targets {
		h := p.histories[target]
		if h != nil {
			h.observations = slices.DeleteFunc(h.observations, func(o tcpObservation) bool { return !o.at.After(cutoff) })
		}
		if observations[i].at.IsZero() || localErrors[i] != nil {
			// Keep valid history for recovery without reporting it as a fresh sample.
			if h != nil && len(h.observations) != 0 {
				histories[target] = h
			}
			continue
		}
		if h == nil {
			h = &rollingProbeHistory{}
		}
		h.observations = append(h.observations, observations[i])
		histories[target] = h
		if len(h.observations) > tcpProbeSamples {
			h.observations = slices.Clone(h.observations[len(h.observations)-tcpProbeSamples:])
		}
		values := make([]float64, 0, len(h.observations))
		for _, o := range h.observations {
			if !o.failed {
				values = append(values, o.ms)
			}
		}
		result := &v1.TelemetryTCPProbe{Target: target, Ping: -1, Loss: uint64((len(h.observations) - len(values)) * 100 / len(h.observations))}
		if len(values) > 0 {
			slices.Sort(values)
			mid := len(values) / 2
			result.Ping = values[mid]
			if len(values)%2 == 0 {
				result.Ping = (values[mid-1] + values[mid]) / 2
			}
		}
		batch.Targets = append(batch.Targets, result)
	}
	p.histories = histories
	p.next = at.Add(TCPProbeInterval)
	if roundErr != nil {
		// Resume at the first incomplete attempt. Advancing by one worker
		// would take too many rounds to cover 30 slow targets serially.
		advance := 0
		for advance < len(targets) && !observations[(offset+advance)%len(targets)].at.IsZero() {
			advance++
		}
		p.offset = (offset + max(1, advance)) % len(targets)
	} else if p.budget != nil {
		p.offset = (offset + workers) % len(targets)
	}
	if roundErr != nil && len(batch.Targets) == 0 {
		return p.Snapshot(at), roundErr
	}
	if len(batch.Targets) == 0 {
		batch = nil
		p.snapshot.Store(nil)
	} else {
		rounds := &probeSnapshots{latest: batch}
		if prior := p.snapshot.Load(); prior != nil && prior.latest.SampledAt.Before(batch.SampledAt) {
			rounds.previous = prior.latest
		}
		p.snapshot.Store(rounds)
	}
	return batch, errors.Join(errors.Join(localErrors...), roundErr)
}
func (p *TCPProbes) measure(parent context.Context, target string, timeoutMS uint64, dedicated *network.ProbeBudget) (ms float64, ok bool, localErr error) {
	started := p.now()
	stage := "dns"
	var probeErr error
	var addresses []net.IPAddr
	var selectedIP string
	icmpHost, isICMP := strings.CutPrefix(target, v1.ICMPPrefix)
	var dnsMS, connectMS float64
	defer func() {
		if p.logger == nil || !p.logger.Enabled(parent, slog.LevelDebug) {
			return
		}
		ips := make([]string, 0, len(addresses))
		for _, address := range addresses {
			ips = append(ips, address.String())
		}
		outcome := "failed"
		if ok {
			outcome = "succeeded"
		} else if localErr != nil {
			outcome = "local_error"
		}
		if parent.Err() != nil {
			outcome = "canceled"
		}
		message, metric := "TCP probe", "connect_ms"
		if isICMP {
			message, metric = "ICMP probe", "echo_ms"
		}
		attrs := []any{"target", target, "resolved_ips", ips, "selected_ip", selectedIP,
			"stage", stage, "outcome", outcome, "timeout_ms", timeoutMS,
			"dns_ms", dnsMS, metric, connectMS, "total_ms", p.now().Sub(started).Seconds() * 1000}
		if probeErr != nil {
			attrs = append(attrs, "error", probeErr)
		}
		p.logger.DebugContext(parent, message, attrs...)
	}()
	if p.budget != nil {
		slot, err := p.budget.AcquireWith(parent, dedicated)
		if err != nil {
			stage, probeErr = "budget", err
			return 0, false, err
		}
		defer slot.Release()
		started = p.now()
	}
	host, port, _ := net.SplitHostPort(target)
	if isICMP {
		host = icmpHost
	}
	ctx, cancel := context.WithTimeout(parent, time.Duration(timeoutMS)*time.Millisecond)
	defer cancel()
	// Cancellation can race with taking a target or acquiring a budget slot.
	if probeErr = ctx.Err(); probeErr != nil {
		return 0, false, probeErr
	}
	addresses, probeErr = p.lookup(ctx, host)
	dnsMS = p.now().Sub(started).Seconds() * 1000
	if probeErr != nil || len(addresses) == 0 {
		if probeErr == nil {
			probeErr = fmt.Errorf("DNS returned no addresses")
		}
		return 0, false, localProbeError(probeErr)
	}
	stage = "address_validation"
	var selected net.IPAddr
	var hasSelected bool
	for _, address := range addresses {
		ip, ok := netip.AddrFromSlice(address.IP)
		if !ok || !v1.AllowedProbeIP(ip) {
			continue
		}
		selected = address
		hasSelected = true
		break
	}
	if !hasSelected {
		probeErr = fmt.Errorf("probe address rejected: %s", addresses[0].String())
		return 0, false, nil
	}
	// One resolved address and one connection attempt per target per tick. DNS is
	// outside the timer; no TLS/HTTP/application payload or retry biases the sample.
	if ctx.Err() != nil {
		probeErr = ctx.Err()
		return 0, false, nil
	}
	stage = "connect"
	selectedIP = selected.String()
	if isICMP {
		stage = "icmp_echo"
		connectMS, probeErr = echoRTT(ctx, selected)
		return connectMS, probeErr == nil, localProbeError(probeErr)
	}
	start := p.now()
	conn, err := p.dial(ctx, "tcp", net.JoinHostPort(selected.String(), port))
	connectMS = p.now().Sub(start).Seconds() * 1000
	probeErr = err
	if err != nil {
		return 0, false, localProbeError(err)
	}
	conn.Close()
	return connectMS, true, nil
}

// A local resource failure tells us nothing about the target. Only exclude
// definite local errors, leaving refusals, timeouts and DNS failures as loss.
func localProbeError(err error) error {
	if err == nil || errors.Is(err, errICMPSocket) {
		return err
	}
	for _, code := range probeResourceErrors {
		if errors.Is(err, code) {
			return err
		}
	}
	return nil
}
