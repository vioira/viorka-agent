package connection

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

func uploadFixture(t *testing.T) v1.TelemetryBatch {
	t.Helper()
	raw, err := os.ReadFile("../../protocol/v1/testdata/node.metrics.v3.json")
	if err != nil {
		t.Fatal(err)
	}
	var e struct {
		Payload v1.TelemetryBatch `json:"payload"`
	}
	if err = json.Unmarshal(raw, &e); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	e.Payload.Fast[0].SampledAt = now
	e.Payload.Full[0].SampledAt = now
	return e.Payload
}
