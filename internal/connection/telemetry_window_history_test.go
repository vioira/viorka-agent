package connection

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

func TestTelemetryHistoryReplayOnlySummarizesUnsentSamples(t *testing.T) {
	fixture := windowFixture(t)
	base := fixture.Fast[0].SampledAt.Truncate(v1.TelemetryHistorySeconds * time.Second)
	sample := fixture.Fast[0]
	w := telemetryWindow{historyEnabled: true}
	add := func(seq uint64, offset time.Duration, cpu float64) {
		t.Helper()
		sample.Sequence, sample.SampledAt, sample.CPUPercent = seq, base.Add(offset), &cpu
		if err := w.add(sample); err != nil {
			t.Fatal(err)
		}
	}
	add(1, 10*time.Second, 90)
	w.complete(w.take(), false) // Its lost receipt did not prove the sample unaccepted.
	add(2, 30*time.Second, 10)
	add(3, 190*time.Second, 30)
	before := base.Add(telemetryHistorySettle - time.Second)
	w.expire(before)
	if f := w.takeWithHistory(before); f != nil {
		t.Fatal("accepted an unsettled bucket")
	}
	now := base.Add(telemetryHistorySettle)
	f := w.takeWithHistory(now)
	if f == nil || !f.historical() || len(f.samples) != 1 {
		t.Fatal("mature history was not selected")
	}
	raw, next, err := f.frame(0, fixture.NodeID, fixture.RunID, "history", now)
	if err != nil || next != 1 {
		t.Fatal(err)
	}
	var frame v1.Envelope
	if err = json.Unmarshal(raw, &frame); err != nil {
		t.Fatal(err)
	}
	batch, err := v1.DecodeTelemetryBatch(frame.Payload, fixture.NodeID, now, 60, false)
	if err != nil || batch.ObservationCount() != 1 || len(batch.History) != 1 || len(batch.Fast) != 0 || len(batch.DailyTraffic) != 0 {
		t.Fatal("history was not encoded as its own observation", batch, err)
	}
	p := batch.History[0]
	if p.FastCount != 2 || *p.Metrics.CPU != (v1.TelemetryHistoryStat{Count: 2, Min: 10, Max: 30, Mean: 20}) ||
		p.FirstSampledAt != base.Add(30*time.Second) || p.LastSampledAt != base.Add(190*time.Second) || p.Quality&v1.TelemetryHistoryGap == 0 {
		t.Fatalf("incorrect history point: %+v, CPU: %+v", p, p.Metrics.CPU)
	}
	saved := bytes.Clone(f.samples[0].raw)
	add(4, 200*time.Second, 80) // Late worker completion after the immutable flight formed.
	w.complete(f, false)
	w.expire(now)
	f = w.takeWithHistory(now)
	if f == nil || !bytes.Equal(f.samples[0].raw, saved) {
		t.Fatal("retry changed a finalized history payload")
	}
	w.release(f)
	if w.historyReady(now) {
		t.Fatal("receipt did not clear acknowledged history")
	}
}
