package connection

import (
	"math/bits"
	"time"
)

// telemetryDeque owns pending samples in delivery order. The oldest timestamp
// can be earlier than any remaining sample after a pop. The next expiration
// pass recomputes it, which lets the normal path skip scanning the queue.
type telemetryDeque struct {
	buf        []telemetrySample
	head, size int
	bytes      int
	counts     [3]int
	meterPages int
	last       [3]uint64 // latest snapshot-eligible sequence of each kind
	features   [8]int
	oldest     time.Time
}

func (q *telemetryDeque) len() int { return q.size }

func (q *telemetryDeque) at(i int) telemetrySample {
	return q.buf[(q.head+i)%len(q.buf)]
}

func (q *telemetryDeque) hasUnsupported(supported telemetryFeatures) bool {
	for mask := ^uint8(supported); mask != 0; mask &= mask - 1 {
		if q.features[bits.TrailingZeros8(mask)] > 0 {
			return true
		}
	}
	return false
}

func (q *telemetryDeque) countFeatures(s telemetrySample, delta int) {
	for mask := uint8(s.features); mask != 0; mask &= mask - 1 {
		q.features[bits.TrailingZeros8(mask)] += delta
	}
}

func (q *telemetryDeque) grow(limit int) {
	if q.size < len(q.buf) {
		return
	}
	buf := make([]telemetrySample, min(limit, max(8, q.size*2)))
	if q.size > 0 {
		n := copy(buf, q.buf[q.head:])
		copy(buf[n:], q.buf[:q.head])
	}
	q.buf, q.head = buf, 0
}

func (q *telemetryDeque) insert(i int, s telemetrySample) {
	q.buf[i] = s
	q.size++
	q.bytes += len(s.raw) + 1
	q.counts[s.kind]++
	if s.meterOnly {
		q.meterPages++
	}
	q.countFeatures(s, 1)
	if q.oldest.IsZero() || s.at.Before(q.oldest) {
		q.oldest = s.at
	}
}

func (q *telemetryDeque) push(s telemetrySample, limit int) {
	q.grow(limit)
	q.insert((q.head+q.size)%len(q.buf), s)
	if !s.meterOnly {
		q.last[s.kind] = s.sequence
	}
}

func (q *telemetryDeque) prepend(s telemetrySample, limit int) {
	q.grow(limit)
	q.head = (q.head + len(q.buf) - 1) % len(q.buf)
	q.insert(q.head, s)
	if !s.meterOnly && q.last[s.kind] == 0 {
		q.last[s.kind] = s.sequence
	}
}

func (q *telemetryDeque) pop() telemetrySample {
	s := q.buf[q.head]
	q.buf[q.head] = telemetrySample{}
	q.head = (q.head + 1) % len(q.buf)
	q.size--
	q.bytes -= len(s.raw) + 1
	q.counts[s.kind]--
	if s.meterOnly {
		q.meterPages--
	}
	q.countFeatures(s, -1)
	if q.last[s.kind] == s.sequence {
		q.last[s.kind] = 0
	}
	if q.size == 0 {
		q.oldest = time.Time{}
	}
	return s
}

// Reinsert retained samples to account for any changes to their bytes and features.
func (q *telemetryDeque) filter(keep func(telemetrySample) (telemetrySample, bool)) uint64 {
	n := q.size
	q.oldest = time.Time{}
	for range n {
		if s, ok := keep(q.pop()); ok {
			q.push(s, len(q.buf))
		}
	}
	return uint64(n - q.size)
}
