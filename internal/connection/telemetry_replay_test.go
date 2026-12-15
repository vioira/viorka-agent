package connection

import (
	"fmt"
	"strings"
	"testing"
	"time"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

func TestTelemetryReplayRetentionAndSnapshotOrdering(t *testing.T) {
	b := uploadFixture(t)
	now := b.Fast[0].SampledAt
	var w telemetryWindow
	// An older full group behind a large fast backlog must not be skipped by
	// attaching its latest snapshot to an earlier batch.
	for i := 1; i <= 300; i++ {
		b.Fast[0].Sequence = uint64(i)
		b.Fast[0].SampledAt = now.Add(time.Duration(i-300) * time.Second)
		if err := w.add(b.Fast[0]); err != nil {
			t.Fatal(err)
		}
	}
	for i := 1; i <= 10; i++ {
		b.Full[0].Sequence = uint64(i)
		if err := w.add(b.Full[0]); err != nil {
			t.Fatal(err)
		}
	}
	var high [3]uint64
	for w.pending.len() > 0 {
		f := w.take()
		for _, s := range f.samples {
			if s.sequence != high[s.kind]+1 {
				t.Fatal("skipped sequence", s.kind, s.sequence, high)
			}
			high[s.kind] = s.sequence
		}
		w.release(f)
	}
	if high[0] != 300 || high[1] != 10 {
		t.Fatal(high)
	}
	b.Fast[0].Sequence = 301
	b.Fast[0].SampledAt = now.Add(-301 * time.Second)
	if err := w.add(b.Fast[0]); err != nil {
		t.Fatal(err)
	}
	w.expire(now)
	if w.droppedExpired != 1 || w.latest[0] != nil {
		t.Fatal("stale cache retained")
	}
	ip := &v1.TelemetryPublicIP{Sequence: 1, SampledAt: now.Add(-600 * time.Second), Ipv4: "8.8.8.8", Errors: []string{"ipv6_unavailable"}}
	if err := w.add(ip); err != nil {
		t.Fatal(err)
	}
	w.expire(now)
	if w.latest[2] == nil {
		t.Fatal("IP refresh interval mistaken for offline history")
	}
	w.expire(now.Add(301 * time.Second))
	if w.latest[2] != nil {
		t.Fatal("protocol-expired IP retained")
	}
}

func TestTelemetryReplayBudgetDuringFailure(t *testing.T) {
	for _, limit := range []int{256 << 10, 512 << 10, 1 << 20} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			b := uploadFixture(t)
			// Real schema-valid 64-interface samples exercise the byte budget first.
			base := b.Fast[0].Interfaces[0]
			for len(b.Fast[0].Interfaces) < 64 {
				n := *base
				n.Name = fmt.Sprintf("eth%d", len(b.Fast[0].Interfaces))
				n.Ifindex += uint64(len(b.Fast[0].Interfaces))
				b.Fast[0].Interfaces = append(b.Fast[0].Interfaces, &n)
			}
			w := telemetryWindow{maxBytes: limit}
			for i := 1; i <= 500; i++ {
				b.Fast[0].Sequence = uint64(i)
				if err := w.add(b.Fast[0]); err != nil {
					t.Fatal(err)
				}
				if i == 2 {
					w.take()
				}
				bytes, count := w.usage()
				if bytes > limit || count > limit/(1<<10) {
					t.Fatal("budget overflow", bytes, count)
				}
			}
			if w.droppedLimit == 0 {
				t.Fatal("fixture never reached byte bound")
			}
			f := w.inflight
			first := f.samples[0].sequence
			w.complete(f, false)
			bytes, count := w.usage()
			if bytes > limit || count > limit/(1<<10) {
				t.Fatal("requeue exceeded budget")
			}
			// Capacity pressure may explicitly evict oldest data, never reorder retained data.
			last := first - 1
			for i := range w.pending.len() {
				s := w.pending.at(i)
				if s.sequence <= last {
					t.Fatal("reordered retry")
				}
				last = s.sequence
			}
		})
	}
}

func TestTelemetryReplayDowngradeRespectsByteLimit(t *testing.T) {
	fast := uploadFixture(t).Fast[0]
	fast.Errors = []string{"sockets_unavailable", "traffic_unavailable"}
	for i := 1; i <= 7; i++ {
		nic := *fast.Interfaces[0]
		nic.Name = fmt.Sprintf("eth%d", i)
		nic.Ifindex += uint64(i)
		fast.Interfaces = append(fast.Interfaces, &nic)
	}
	w := telemetryWindow{maxBytes: 256 << 10}
	for seq := 1; seq <= 256; seq++ {
		fast.Sequence = uint64(seq)
		if err := w.add(fast); err != nil {
			t.Fatal(err)
		}
	}
	before := w.droppedLimit
	w.discardUnsupported(0)
	size, count := w.usage()
	if before == 0 || w.droppedLimit <= before || size > w.maxBytes || w.droppedUnsupported != 0 ||
		count != 256-int(w.droppedLimit) || w.pending.at(0).sequence != w.droppedLimit+1 {
		t.Fatal("expanded fast errors were not charged against the FIFO byte budget")
	}
}

func TestTelemetryReplayAfterThreeMinuteDisconnect(t *testing.T) {
	settings := v1.DefaultTelemetrySettings()
	settings.CollectionSeconds = 2
	s, start := scheduleFixture(t, settings)
	s.advance(start)
	drainSchedule(t, s)
	s.baseWanted = true
	first := s.take(start)
	s.finish(first, start, "network_error")
	s.disconnect(start)
	for seconds := 2; seconds <= 180; seconds += 2 {
		s.advance(start.Add(time.Duration(seconds) * time.Second))
		drainSchedule(t, s)
		if s.take(start.Add(time.Duration(seconds)*time.Second)) != nil {
			t.Fatal("disconnected Agent attempted a transmission")
		}
	}
	if err := s.reconnected(2, "next", start.Add(180*time.Second)); err != nil {
		t.Fatal(err)
	}
	send := s.take(start.Add(180 * time.Second))
	if send == nil || send.flight.samples[0].sequence != 1 {
		t.Fatal("reconnect skipped oldest")
	}
	last := uint64(0)
	at := start.Add(180 * time.Second)
	for send != nil {
		for _, sample := range send.flight.samples {
			if sample.sequence != last+1 {
				t.Fatal("lost ordered sample")
			}
			last = sample.sequence
		}
		s.finish(send, at, "")
		if s.window.pending.len() == 0 {
			break
		}
		at = at.Add(time.Duration(settings.HttpReportSeconds) * time.Second)
		s.baseWanted = true
		send = s.take(at)
	}
	if last != 91 {
		t.Fatal("missing offline observations", last)
	}
}

func TestTelemetryReplayOversizedSampleDoesNotPoisonQueue(t *testing.T) {
	batch := uploadFixture(t)
	var w telemetryWindow
	if err := w.add(batch.Fast[0]); err != nil {
		t.Fatal(err)
	}
	original := w.latest[0]
	batch.Fast[0].Sequence++
	batch.Fast[0].Interfaces[0].Name = strings.Repeat("x", telemetryBatchBytes)
	if err := w.add(batch.Fast[0]); err == nil {
		t.Fatal("oversized observation accepted")
	}
	if w.latest[0] != original || w.pending.len() != 1 || w.droppedOversized != 1 {
		t.Fatal("oversize displaced valid history")
	}
	f := w.take()
	if len(f.samples) != 1 || f.samples[0].sequence != original.sequence {
		t.Fatal("valid sample poisoned")
	}
}
