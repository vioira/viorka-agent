package state

import (
	"fmt"
	"io"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

const (
	TelemetrySettingsFile            = "node-telemetry-settings.json"
	TelemetryConcurrencySettingsFile = "node-telemetry-settings-concurrency.json"
)

func (s *Store) ReadTelemetrySettings(value any) error {
	return s.readTelemetrySettings(TelemetrySettingsFile, value)
}

func (s *Store) ReadTelemetryConcurrencySettings(value any) error {
	return s.readTelemetrySettings(TelemetryConcurrencySettingsFile, value)
}

// Both fixed v3 snapshots use the same private-file and strict decoding rules.
func (s *Store) readTelemetrySettings(name string, value any) error {
	f, err := s.openRead(name, v1.TelemetryMaxFrameBytes)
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
