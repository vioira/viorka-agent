package state

import (
	"fmt"
	"io"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

// ReadTelemetrySettings reads only the fixed v3 settings file. It does not
// relax legacy decoding or permit remotely supplied state paths.
func (s *Store) ReadTelemetrySettings(value any) error {
	f, err := s.openRead("node-telemetry-settings.json", v1.TelemetryMaxFrameBytes)
	if err != nil {
		return err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, v1.TelemetryMaxFrameBytes+1))
	if err != nil {
		return err
	}
	if len(raw) > v1.TelemetryMaxFrameBytes {
		return fmt.Errorf("telemetry settings file too large")
	}
	return v1.DecodeTelemetry(raw, value, false)
}
