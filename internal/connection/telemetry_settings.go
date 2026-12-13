package connection

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"reflect"
	"slices"
	"time"

	"github.com/vioira/viorka-agent/internal/state"
	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

type savedTelemetrySettings struct {
	PanelURL string               `json:"panel_url"`
	NodeID   string               `json:"node_id"`
	Settings v1.TelemetrySettings `json:"settings"`
}

// telemetrySettings is owned by the scheduler. Persistence is independent of
// legacy settings and live lease state; a restart never restores a live lease.
type telemetrySettings struct {
	configured     bool
	configureProbe func(*v1.TelemetryTCPProbeSettings)
	validate       func(v1.TelemetryTrafficSettings) error
	configure      func(v1.TelemetryTrafficSettings) error
	logger         *slog.Logger
	setLogLevel    func(string)
	panel, node    string
	current        *v1.TelemetrySettings
	write          func(string, any) error
}

func loadTelemetrySettings(store *state.Store, id state.Identity) (*telemetrySettings, error) {
	settings := &telemetrySettings{panel: id.PanelURL, node: id.NodeID, write: store.Write}
	// A rollback can advance the old snapshot. Validate both before picking
	// the newest revision, even if one is stale.
	for _, read := range []func(any) error{store.ReadTelemetrySettings, store.ReadTelemetryConcurrencySettings} {
		var saved struct {
			savedTelemetrySettings
			// Earlier versions persisted these capability flags.
			ICMPProbes        bool `json:"icmp_probes"`
			ExpandedTCPProbes bool `json:"expanded_tcp_probes"`
		}
		if err := read(&saved); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return nil, fmt.Errorf("load telemetry settings: %w", err)
		}
		if saved.PanelURL != id.PanelURL || saved.NodeID != id.NodeID || saved.Settings.Validate() != nil {
			return nil, fmt.Errorf("telemetry settings identity or values invalid")
		}
		current := settings.current
		if current == nil || saved.Settings.Revision > current.Revision {
			settings.current = &saved.Settings
		} else if saved.Settings.Revision == current.Revision && !sameTelemetrySettings(saved.Settings, *current) {
			return nil, fmt.Errorf("conflicting saved telemetry settings revision %d", current.Revision)
		}
	}
	return settings, nil
}
func (s *telemetrySettings) apply(next v1.TelemetrySettings) v1.TelemetrySettingsResult {
	result := v1.TelemetrySettingsResult{Revision: next.Revision, State: "failed"}
	if s.current != nil {
		result.AppliedRevision = s.current.Revision
	}
	switch {
	case next.Validate() != nil:
		result.ErrorCode = "invalid_settings"
	case s.current != nil && next.Revision < s.current.Revision:
		result.ErrorCode = "stale_revision"
	case s.current != nil && next.Revision == s.current.Revision && !sameTelemetrySettings(next, *s.current):
		result.ErrorCode = "revision_conflict"
	default:
		identical := s.current != nil && next.Revision == s.current.Revision
		if identical && s.configured {
			result.State = "applied"
			return result
		}
		if s.validate != nil {
			if err := s.validate(next.TrafficSettings()); err != nil {
				result.ErrorCode = "invalid_settings"
				return result
			}
		}
		if !identical {
			// Old Agents strictly decode the original file before connecting.
			// Publish a single complete revision, never a pair of partial writes.
			name := state.TelemetrySettingsFile
			if probe := next.TcpProbe; probe != nil && (probe.Concurrency != 0 || probe.LowResourceConcurrency != 0) {
				name = state.TelemetryConcurrencySettingsFile
			}
			if err := s.write(name, savedTelemetrySettings{PanelURL: s.panel, NodeID: s.node, Settings: next}); err != nil {
				result.ErrorCode = "persist_failed"
				return result
			}
		}
		if s.configure != nil {
			if err := s.configure(next.TrafficSettings()); err != nil {
				result.ErrorCode = "invalid_settings"
				return result
			}
		}
		if s.configureProbe != nil {
			s.configureProbe(next.TcpProbe)
		}
		s.current = &next
		s.configured = true
		if s.setLogLevel != nil {
			s.setLogLevel(next.LogLevel)
		}
		if s.logger != nil {
			s.logger.Debug("Node settings applied", "revision", next.Revision, "log_level", next.LogLevel)
		}
		result.State = "applied"
		result.AppliedRevision = next.Revision
	}
	return result
}

func sameTelemetrySettings(a, b v1.TelemetrySettings) bool {
	left, right := a.TcpProbe, b.TcpProbe
	a.TcpProbe, b.TcpProbe = nil, nil
	if !reflect.DeepEqual(a, b) {
		return false
	}
	if left == nil || right == nil {
		return left == right
	}
	// An empty optional names array is omitted by the durable JSON encoder.
	return left.UseGlobal == right.UseGlobal &&
		left.Concurrency == right.Concurrency && left.LowResourceConcurrency == right.LowResourceConcurrency &&
		slices.Equal(left.Targets, right.Targets) && slices.Equal(left.Names, right.Names)
}

// telemetryCadence contains deadlines only, never data baselines. Its owner
// samples/sends once when due and advances from now, without catch-up bursts.
type telemetryCadence struct {
	settings               v1.TelemetrySettings
	realtime               bool
	fast, full, base, live time.Time
}

func newTelemetryCadence(settings v1.TelemetrySettings, now time.Time) (*telemetryCadence, error) {
	if err := settings.Validate(); err != nil {
		return nil, err
	}
	return &telemetryCadence{settings: settings, fast: now, full: now, base: now.Add(time.Duration(settings.HttpReportSeconds) * time.Second)}, nil
}
func (c *telemetryCadence) change(next v1.TelemetrySettings, now time.Time) error {
	if err := next.Validate(); err != nil {
		return err
	}
	old := c.settings
	if next.Revision < old.Revision || (next.Revision == old.Revision && !sameTelemetrySettings(next, old)) {
		return fmt.Errorf("stale or conflicting cadence revision")
	}
	if next.HttpReportSeconds != old.HttpReportSeconds {
		c.full = now.Add(time.Duration(next.HttpReportSeconds) * time.Second)
		if !c.realtime {
			c.base = c.full
		}
	}
	if !c.realtime && next.CollectionSeconds != old.CollectionSeconds {
		c.fast = now.Add(time.Duration(next.CollectionSeconds) * time.Second)
	}
	if c.realtime && next.WssReportSeconds != old.WssReportSeconds {
		c.fast = now.Add(time.Duration(next.WssReportSeconds) * time.Second)
		c.live = c.fast
	}
	c.settings = next
	return nil
}

// realtimeMode is called only after the active telemetry send
// finishes. Full's independent R deadline is preserved across mode changes.
func (c *telemetryCadence) realtimeMode(enabled bool, now time.Time) {
	if c.realtime == enabled {
		return
	}
	c.realtime = enabled
	if enabled {
		c.fast = now
		c.live = now
		c.base = time.Time{}
	} else {
		c.live = time.Time{}
		c.fast = now.Add(time.Duration(c.settings.CollectionSeconds) * time.Second)
		c.base = now.Add(time.Duration(c.settings.HttpReportSeconds) * time.Second)
	}
}

type telemetryDue struct{ Fast, Full, Base, Live bool }

func (c *telemetryCadence) due(now time.Time) telemetryDue {
	result := telemetryDue{}
	take := func(deadline *time.Time, seconds uint64) bool {
		if deadline.IsZero() || now.Before(*deadline) {
			return false
		}
		*deadline = now.Add(time.Duration(seconds) * time.Second)
		return true
	}
	seconds := c.settings.CollectionSeconds
	if c.realtime {
		seconds = c.settings.WssReportSeconds
	}
	result.Fast = take(&c.fast, seconds)
	result.Full = take(&c.full, c.settings.HttpReportSeconds)
	if c.realtime {
		result.Live = take(&c.live, c.settings.WssReportSeconds)
	} else {
		result.Base = take(&c.base, c.settings.HttpReportSeconds)
	}
	return result
}
