package connection

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

// The scheduler owns this bounded queue. Raw observations are immutable and
// shared with latest snapshots; the sender only publishes acknowledged progress
// before returning its result. Never send a group's latest value ahead of backlog.
const (
	telemetryWindowReserve = 8192
	telemetryBufferBytes   = 512 << 10
	telemetryBufferSamples = 512
	telemetryBatchBytes    = v1.TelemetryMaxFrameBytes
	telemetrySampleBytes   = telemetryBatchBytes - telemetryWindowReserve
	telemetryRetention     = 5 * time.Minute
)

type telemetrySample struct {
	kind      int
	sequence  uint64
	at        time.Time
	raw       json.RawMessage
	features  telemetryFeatures
	meterOnly bool
	sent      bool // An attempt may have been accepted even when its receipt was lost.
}
type telemetryWindow struct {
	restoreLatest                 bool // Include cached groups once after reconnect.
	pending                       telemetryDeque
	latest                        [3]*telemetrySample
	sequence                      [3]uint64
	maxBytes                      int
	inflight                      *telemetryFlight
	history                       telemetryHistoryCache
	historyEnabled, preferHistory bool

	droppedLimit, droppedExpired, droppedOversized, droppedUnsupported, retried, acknowledged uint64
	acknowledgedBytes, acknowledgedBatches, retryBatches                                      uint64
}
type telemetryFlight struct {
	samples []telemetrySample
	daily   []*v1.TelemetryDailyTraffic
	bytes   int
	last    [3]uint64
	// Written only by the sender; read only after the result channel handoff.
	acknowledged int
}

func (w *telemetryWindow) limits() (int, int) {
	switch w.maxBytes {
	case 256 << 10:
		return 256 << 10, 256
	case 1 << 20:
		return 1 << 20, 1024
	default:
		return telemetryBufferBytes, telemetryBufferSamples
	}
}
func (w *telemetryWindow) usage() (bytes, count int) {
	bytes, count = w.pending.bytes, w.pending.len()
	var inFlight [3]uint64
	if w.inflight != nil && !w.inflight.historical() {
		bytes += w.inflight.bytes
		count += len(w.inflight.samples)
		inFlight = w.inflight.last
	}
	for kind, s := range w.latest {
		if s != nil && s.sequence != w.pending.last[kind] && s.sequence != inFlight[kind] {
			bytes += len(s.raw) + 1
			count++
		}
	}
	return
}
func (w *telemetryWindow) trim() {
	maxBytes, maxCount := w.limits()
	for {
		bytes, count := w.usage()
		if bytes <= maxBytes && count <= maxCount {
			return
		}
		if w.pending.len() == 0 {
			return
		} // flight <=56 KiB plus three bounded snapshots
		w.compact(w.pending.pop())
		w.droppedLimit++
	}
}
func (w *telemetryWindow) add(value any) error {
	var sample telemetrySample
	var batch v1.TelemetryBatch
	switch s := value.(type) {
	case *v1.TelemetryFast:
		if s == nil {
			return fmt.Errorf("nil fast sample")
		}
		sample.kind, sample.sequence, sample.at = 0, s.Sequence, s.SampledAt
		if s.UptimeSeconds == nil && !slices.Contains(s.Errors, "uptime_unavailable") && !slices.Contains(s.Errors, "unsupported_platform") {
			sample.features |= telemetrySlowUptime
		}
		if s.Interfaces == nil || len(s.Interfaces) > 64 || s.Errors == nil || s.ElapsedSeconds < 0 || s.ElapsedSeconds > 600 {
			return v1.ErrTelemetryPayload
		}
		batch.Fast = []*v1.TelemetryFast{s}
	case *v1.TelemetryFull:
		if s == nil {
			return fmt.Errorf("nil full sample")
		}
		sample.kind, sample.sequence, sample.at = 1, s.Sequence, s.SampledAt
		sample.meterOnly = s.UserTrafficOnly
		if s.Resources != nil {
			sample.features |= telemetryResources
		}
		if len(s.ServiceActivity) > 0 {
			sample.features |= telemetryServiceActivity
		}
		if len(s.UserTraffic) > 0 {
			sample.features |= telemetryUserTraffic
		}
		if s.TcpProbes != nil {
			if s.TcpProbes.SampledAt.IsZero() || s.TcpProbes.SampledAt.After(s.SampledAt) || s.SampledAt.Sub(s.TcpProbes.SampledAt) >= 120*time.Second || v1.ValidateTCPProbeResults(s.TcpProbes.Targets) != nil {
				return v1.ErrTelemetryPayload
			}
			sample.features |= telemetryTCPProbe
			for _, p := range s.TcpProbes.Targets {
				if strings.HasPrefix(p.Target, v1.ICMPPrefix) {
					sample.features |= telemetryICMPProbe
					break
				}
			}
		}
		if s.Errors == nil || s.ElapsedSeconds < 0 || s.ElapsedSeconds > 600 || len(s.ServiceActivity) > 96 || len(s.UserTraffic) > 96 {
			return v1.ErrTelemetryPayload
		}
		batch.Full = []*v1.TelemetryFull{s}
	case *v1.TelemetryPublicIP:
		if s == nil {
			return fmt.Errorf("nil IP sample")
		}
		sample.kind, sample.sequence, sample.at = 2, s.Sequence, s.SampledAt
		if s.Uptime != nil {
			sample.features |= telemetrySlowUptime
		}
		if s.Errors == nil {
			return v1.ErrTelemetryPayload
		}
		batch.PublicIp = []*v1.TelemetryPublicIP{s}
	default:
		return fmt.Errorf("unknown telemetry sample")
	}
	if sample.sequence <= w.sequence[sample.kind] || sample.sequence > math.MaxInt64 || sample.at.IsZero() {
		return fmt.Errorf("invalid telemetry sample identity")
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if len(raw)+1 > telemetrySampleBytes {
		w.droppedOversized++
		return fmt.Errorf("telemetry sample exceeds batch")
	}
	if err := batch.ValidateSemantics(sample.features&telemetrySlowUptime != 0); err != nil {
		return err
	}
	sample.raw = raw
	kind := sample.kind
	w.sequence[kind] = sample.sequence
	if !sample.meterOnly {
		w.latest[kind] = &sample
	}
	_, maxCount := w.limits()
	w.pending.push(sample, maxCount+1)
	w.trim()
	return nil
}

// expire uses observation time, never retimestamps replay. Leave at least 30s
// of protocol admission headroom for the bounded 15s upload. IP snapshots are
// refreshed every 600s and have a separate 915s protocol age allowance.
func (w *telemetryWindow) expire(now time.Time) {
	cutoff := now.Add(-telemetryRetention)
	if !w.pending.oldest.IsZero() && w.pending.oldest.Before(cutoff) {
		w.droppedExpired += w.pending.filter(func(s telemetrySample) (telemetrySample, bool) {
			if !s.at.Before(cutoff) {
				return s, true
			}
			w.compact(s)
			return s, false
		})
	}
	w.history.expire(now)
	for kind, s := range w.latest {
		age := telemetryRetention
		if kind == 2 {
			age = 900 * time.Second
		}
		if s != nil && now.Sub(s.at) > age {
			w.latest[kind] = nil
		}
	}
}

func (w *telemetryWindow) compact(s telemetrySample) {
	if !w.historyEnabled || s.sent || s.meterOnly || s.kind > 1 {
		return
	}
	if w.history.compact(s) && w.latest[s.kind] != nil && w.latest[s.kind].sequence == s.sequence {
		// A retained raw snapshot cannot also be sent as part of an aggregate.
		w.latest[s.kind] = nil
	}
}

// Only adapt extensions with a defined fallback. Decode the original typed
// observation so integer counters, sequence and sample time survive replay.
func (s telemetrySample) downgrade(features telemetryFeatures) (telemetrySample, bool) {
	missing := s.features &^ features
	if missing == 0 {
		return s, true
	}
	var value any
	switch s.kind {
	case 0:
		var fast v1.TelemetryFast
		if missing != telemetrySlowUptime || json.Unmarshal(s.raw, &fast) != nil {
			return s, false
		}
		fast.Errors = append(fast.Errors, "uptime_unavailable")
		value = &fast
	case 1:
		var full v1.TelemetryFull
		if missing&^(telemetryResources|telemetryTCPProbe|telemetryICMPProbe) != 0 || json.Unmarshal(s.raw, &full) != nil {
			return s, false
		}
		if missing&telemetryResources != 0 {
			full.Resources = nil
		}
		if missing&telemetryTCPProbe != 0 {
			full.TcpProbes = nil
		} else if probes := full.TcpProbes; probes != nil && missing&telemetryICMPProbe != 0 {
			probes.Targets = slices.DeleteFunc(probes.Targets, func(p *v1.TelemetryTCPProbe) bool {
				return strings.HasPrefix(p.Target, v1.ICMPPrefix)
			})
			if len(probes.Targets) == 0 {
				full.TcpProbes = nil
			}
		}
		if full.TcpProbes == nil {
			s.features &^= telemetryTCPProbe | telemetryICMPProbe
		}
		value = &full
	case 2:
		var ip v1.TelemetryPublicIP
		if missing != telemetrySlowUptime || json.Unmarshal(s.raw, &ip) != nil {
			return s, false
		}
		ip.Uptime = nil
		value = &ip
	default:
		return s, false
	}
	raw, err := json.Marshal(value)
	if err != nil || len(raw)+1 > telemetrySampleBytes {
		return s, false
	}
	s.raw = raw
	s.features &^= missing
	return s, true
}

func (w *telemetryWindow) discardUnsupported(features telemetryFeatures) {
	for kind, cached := range w.latest {
		if cached != nil && cached.features&^features != 0 {
			if s, ok := cached.downgrade(features); ok {
				*cached = s
			} else {
				w.latest[kind] = nil
			}
		}
	}
	if w.pending.hasUnsupported(features) {
		w.droppedUnsupported += w.pending.filter(func(s telemetrySample) (telemetrySample, bool) {
			if cached := w.latest[s.kind]; cached != nil && cached.sequence == s.sequence {
				return *cached, true // Keep a single copy of the encoded snapshot.
			}
			return s.downgrade(features)
		})
	}
	// Marking missing uptime can increase the encoded size of each fast sample.
	w.trim()
}

func (f *telemetryFlight) add(s telemetrySample) {
	s.sent = true
	f.samples = append(f.samples, s)
	f.bytes += len(s.raw) + 1
	if !s.meterOnly && s.kind < len(f.last) {
		f.last[s.kind] = s.sequence
	}
}

func (f *telemetryFlight) historical() bool {
	return len(f.samples) > 0 && f.samples[0].kind == telemetrySampleHistoryKind
}

func (w *telemetryWindow) historyReady(now time.Time) bool {
	return w.historyEnabled && w.history.ready(now)
}

func (w *telemetryWindow) takeWithHistory(now time.Time) *telemetryFlight {
	if w.inflight != nil {
		return nil
	}
	if w.historyReady(now) && (w.preferHistory || w.pending.len() == 0 && !w.restoreLatest) {
		if f := w.history.take(now); f != nil {
			w.preferHistory = false
			w.inflight = f
			return f
		}
	}
	if f := w.take(); f != nil {
		w.preferHistory = true
		return f
	}
	return w.takeHistory(now)
}

func (w *telemetryWindow) takeHistory(now time.Time) *telemetryFlight {
	if w.inflight != nil || !w.historyReady(now) {
		return nil
	}
	w.inflight = w.history.take(now)
	return w.inflight
}

func (w *telemetryWindow) take() *telemetryFlight {
	return w.takeThrough(w.sequence)
}

// Freeze the eligible FIFO prefix by identity. A pending count would also
// admit newer arrivals if old samples expired or were evicted during an ACK.
func (w *telemetryWindow) takeThrough(through [3]uint64) *telemetryFlight {
	if w.inflight != nil {
		return nil
	}
	f := &telemetryFlight{}
	var counts [3]int
	var retry bool
	for w.pending.len() > 0 {
		s := w.pending.at(0)
		if s.sequence > through[s.kind] || f.bytes+len(s.raw)+1 > telemetrySampleBytes || counts[s.kind] == [3]int{300, 8, 2}[s.kind] {
			break
		}
		retry = retry || s.sent
		f.add(w.pending.pop())
		if cached := w.latest[s.kind]; cached != nil && cached.sequence == s.sequence {
			cached.sent = true
		}
		counts[s.kind]++
	}
	if retry {
		w.retryBatches++
	}
	if w.restoreLatest {
		w.restoreLatest = false
		// Only attach a cached group when none of that group's unsent observations
		// remain. Otherwise a higher watermark would make subsequent replay disappear.
		for kind, s := range w.latest {
			if s != nil && counts[kind] == 0 && w.pending.counts[kind] == 0 && f.bytes+len(s.raw)+1 <= telemetrySampleBytes {
				f.add(*s)
				s.sent = true
			}
		}
	}
	if len(f.samples) == 0 {
		return nil
	}
	w.inflight = f
	return w.inflight
}

// complete is called only after the sole sender returns. An unconfirmed suffix
// goes before new observations, including when acceptance's receipt was lost.
func (w *telemetryWindow) complete(f *telemetryFlight, success bool) bool {
	if f == nil || w.inflight != f {
		return false
	}
	ack := f.acknowledged
	if success {
		ack = len(f.samples)
		w.acknowledgedBatches++
		w.acknowledgedBytes += uint64(f.bytes)
	} else {
		for _, sample := range f.samples[:ack] {
			w.acknowledgedBytes += uint64(len(sample.raw) + 1)
		}
	}
	w.acknowledged += uint64(ack)
	if f.historical() {
		for _, sample := range f.samples[:ack] {
			delete(w.history.buckets, sample.sequence)
		}
		w.retried += uint64(len(f.samples) - ack)
	} else if ack < len(f.samples) {
		remaining := f.samples[ack:]
		_, maxCount := w.limits()
		for i := len(remaining) - 1; i >= 0; i-- {
			w.pending.prepend(remaining[i], maxCount+1)
		}
		w.retried += uint64(len(remaining))
	}
	f.samples = nil
	w.inflight = nil
	w.trim()
	return true
}
func (w *telemetryWindow) release(f *telemetryFlight) bool { return w.complete(f, true) }

type telemetryWireBatch struct {
	NodeID   string                      `json:"node_id"`
	RunID    string                      `json:"run_id"`
	BatchID  string                      `json:"batch_id"`
	Fast     []json.RawMessage           `json:"fast"`
	Full     []json.RawMessage           `json:"full"`
	PublicIP []json.RawMessage           `json:"public_ip"`
	Daily    []*v1.TelemetryDailyTraffic `json:"daily_traffic,omitempty"`
	History  []json.RawMessage           `json:"history,omitempty"`
}

func encodeTelemetryWindow(samples []telemetrySample, node, run, id string, daily ...*v1.TelemetryDailyTraffic) ([]byte, error) {
	if len(node) > 128 || len(run) > 128 || !v1.ValidTelemetryID(id) {
		return nil, fmt.Errorf("telemetry identity exceeds bound")
	}
	b := telemetryWireBatch{NodeID: node, RunID: run, BatchID: id, Fast: []json.RawMessage{}, Full: []json.RawMessage{}, PublicIP: []json.RawMessage{}, Daily: daily}
	for _, s := range samples {
		switch s.kind {
		case 0:
			b.Fast = append(b.Fast, s.raw)
		case 1:
			b.Full = append(b.Full, s.raw)
		case 2:
			b.PublicIP = append(b.PublicIP, s.raw)
		case telemetrySampleHistoryKind:
			b.History = append(b.History, s.raw)
		}
	}
	raw, err := json.Marshal(b)
	if err == nil && len(raw) > v1.TelemetryMaxBodyBytes {
		return nil, fmt.Errorf("telemetry body exceeds bound")
	}
	return raw, err
}

// frame encodes just the next frame, never a second full-window copy or an
// unbounded list of encoded frames. The caller awaits its receipt before moving
// offset forward. A failure retains the unconfirmed suffix for the scheduler.
func (f *telemetryFlight) frame(offset int, node, run, id string, now time.Time) ([]byte, int, error) {
	if offset < 0 || offset >= len(f.samples) {
		return nil, offset, fmt.Errorf("invalid telemetry frame offset")
	}
	// Measure the actual empty envelope once. Samples are already canonical
	// json.Marshal output, so their bytes and per-array commas give exact size.
	empty, err := encodeTelemetryWindow(nil, node, run, id, f.daily...)
	if err != nil {
		return nil, offset, err
	}
	envelope := v1.Envelope{Version: v1.Version, MessageID: id, NodeID: node, Type: "node.metrics.v3", SentAt: now, Payload: empty}
	header, err := json.Marshal(envelope)
	if err != nil {
		return nil, offset, err
	}
	end, size := offset, len(header)
	var counts [4]int
	for end < len(f.samples) {
		s := f.samples[end]
		cost := len(s.raw)
		if counts[s.kind] > 0 {
			cost++
		}
		if size+cost > v1.TelemetryMaxFrameBytes {
			break
		}
		size += cost
		counts[s.kind]++
		end++
	}
	if end == offset {
		return nil, offset, fmt.Errorf("single telemetry sample exceeds WSS frame")
	}
	body, err := encodeTelemetryWindow(f.samples[offset:end], node, run, id, f.daily...)
	if err != nil {
		return nil, offset, err
	}
	envelope.Payload = body
	raw, err := json.Marshal(envelope)
	if err != nil {
		return nil, offset, err
	}
	if len(raw) > v1.TelemetryMaxFrameBytes {
		return nil, offset, fmt.Errorf("telemetry envelope exceeds frame bound")
	}
	return raw, end, nil
}
