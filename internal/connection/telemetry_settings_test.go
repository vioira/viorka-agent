package connection

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vioira/viorka-agent/internal/state"
	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

func TestTelemetrySettingsDurableAndIndependent(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	store, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	id := state.Identity{PanelURL: "https://panel.test", NodeID: "node"}
	settings, err := loadTelemetrySettings(store, id)
	if err != nil || settings.current != nil {
		t.Fatal(settings, err)
	}
	next := v1.DefaultTelemetrySettings()
	next.CollectionSeconds = 60
	next.HttpReportSeconds = 30
	result := settings.apply(next)
	if result.State != "applied" || result.Validate() != nil {
		t.Fatal(result)
	}
	if _, err = os.Stat(filepath.Join(dir, "node-settings.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("legacy settings file changed", err)
	}
	if err := store.Write("node-telemetry-settings.json", struct {
		savedTelemetrySettings
		ICMPProbes        bool `json:"icmp_probes"`
		ExpandedTCPProbes bool `json:"expanded_tcp_probes"`
	}{savedTelemetrySettings{id.PanelURL, id.NodeID, next}, true, true}); err != nil {
		t.Fatal(err)
	}
	restored, err := loadTelemetrySettings(store, id)
	if err != nil || restored.current == nil || *restored.current != next {
		t.Fatal(restored, err)
	}
	configured := 0
	restored.configure = func(v1.TelemetryTrafficSettings) error { configured++; return nil }
	restored.write = func(string, any) error { return errors.New("unexpected rewrite") }
	for range 2 {
		if r := restored.apply(next); r.State != "applied" || configured != 1 {
			t.Fatal("saved settings did not apply once without a write", r, configured)
		}
	}
	next.Revision = 2
	next.CollectionSeconds = 1
	restored.write = func(string, any) error { return errors.New("disk failed") }
	result = restored.apply(next)
	if result.ErrorCode != "persist_failed" || result.AppliedRevision != 1 || restored.current.Revision != 1 {
		t.Fatal("false apply", result)
	}
	restored.write = store.Write
	result = restored.apply(next)
	if result.State != "applied" || result.AppliedRevision != 2 {
		t.Fatal(result)
	}
	conflict := next
	conflict.CollectionSeconds = 2
	if r := restored.apply(conflict); r.ErrorCode != "revision_conflict" {
		t.Fatal(r)
	}
	old := next
	old.Revision = 1
	if r := restored.apply(old); r.ErrorCode != "stale_revision" {
		t.Fatal(r)
	}
	invalid := next
	invalid.CollectionSeconds = 0
	if r := restored.apply(invalid); r.ErrorCode != "invalid_settings" {
		t.Fatal(r)
	}
	if r := restored.apply(next); r.State != "applied" {
		t.Fatal("repeat not idempotent", r)
	}
	if _, err = loadTelemetrySettings(store, state.Identity{PanelURL: id.PanelURL, NodeID: "other"}); err == nil {
		t.Fatal("cross-node settings accepted")
	}
	target := filepath.Join(dir, "node-telemetry-settings.json")
	if err = os.Rename(target, target+".saved"); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(target+".saved", target); err != nil {
		t.Fatal(err)
	}
	if _, err = loadTelemetrySettings(store, id); err == nil {
		t.Fatal("symlink settings accepted")
	}
}
func TestTelemetryCadenceIndependentCollectionAndReporting(t *testing.T) {
	at := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		c, r             uint64
		fast, full, post int
	}{{30, 60, 7, 4, 3}, {2, 60, 91, 4, 3}, {60, 30, 4, 7, 6}} {
		settings := v1.DefaultTelemetrySettings()
		settings.CollectionSeconds = tc.c
		settings.HttpReportSeconds = tc.r
		c, err := newTelemetryCadence(settings, at)
		if err != nil {
			t.Fatal(err)
		}
		var fast, full, post int
		for i := 0; i <= 180; i++ {
			d := c.due(at.Add(time.Duration(i) * time.Second))
			if d.Fast {
				fast++
			}
			if d.Full {
				full++
			}
			if d.Base {
				post++
			}
			if d.Live {
				t.Fatal("ordinary cadence scheduled a realtime report")
			}
		}
		if fast != tc.fast || full != tc.full || post != tc.post {
			t.Fatal(tc, fast, full, post)
		}
	}
}
func TestTelemetryCadenceChangesAndNoCatchup(t *testing.T) {
	at := time.Now()
	settings := v1.DefaultTelemetrySettings()
	c, _ := newTelemetryCadence(settings, at)
	c.due(at)
	next := settings
	next.Revision++
	next.HttpReportSeconds = 30
	if err := c.change(next, at.Add(10*time.Second)); err != nil {
		t.Fatal(err)
	}
	if !c.fast.Equal(at.Add(30*time.Second)) || !c.full.Equal(at.Add(40*time.Second)) || !c.base.Equal(at.Add(40*time.Second)) {
		t.Fatal("R changed fast phase")
	}
	c.realtimeMode(true, at.Add(15*time.Second))
	full := c.full
	d := c.due(at.Add(15 * time.Second))
	if !d.Fast || !d.Live || d.Base {
		t.Fatal(d)
	}
	next.Revision++
	next.CollectionSeconds = 60
	fast := c.fast
	if err := c.change(next, at.Add(16*time.Second)); err != nil {
		t.Fatal(err)
	}
	if !c.fast.Equal(fast) {
		t.Fatal("C changed realtime phase")
	}
	next.Revision++
	next.WssReportSeconds = 5
	if err := c.change(next, at.Add(17*time.Second)); err != nil {
		t.Fatal(err)
	}
	if !c.fast.Equal(at.Add(22*time.Second)) || !c.full.Equal(full) {
		t.Fatal("W changed full phase")
	}
	c.realtimeMode(false, at.Add(20*time.Second))
	if !c.fast.Equal(at.Add(80*time.Second)) || !c.base.Equal(at.Add(50*time.Second)) || !c.full.Equal(full) {
		t.Fatal("mode exit phase")
	}
	d = c.due(at.Add(time.Hour))
	if !d.Fast || !d.Full || !d.Base || d.Live {
		t.Fatal(d)
	}
	if d = c.due(at.Add(time.Hour)); d != (telemetryDue{}) {
		t.Fatal("catch-up burst", d)
	}
}

func TestTelemetryRealtimeCadenceIgnoresCollectionInterval(t *testing.T) {
	at := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	for _, interval := range []uint64{1, 2} {
		settings := v1.DefaultTelemetrySettings()
		settings.CollectionSeconds = 60
		settings.WssReportSeconds = interval
		cadence, err := newTelemetryCadence(settings, at)
		if err != nil {
			t.Fatal(err)
		}
		cadence.realtimeMode(true, at)
		var fast, full, wss int
		for second := 0; second <= 180; second++ {
			due := cadence.due(at.Add(time.Duration(second) * time.Second))
			wantFast := second%int(interval) == 0
			if due.Fast != wantFast || due.Live != wantFast || due.Base || due.Full != (second%60 == 0) {
				t.Fatalf("W=%d second=%d unexpected due=%+v", interval, second, due)
			}
			if due.Fast {
				fast++
			}
			if due.Full {
				full++
			}
			if due.Live {
				wss++
			}
		}
		if fast != 180/int(interval)+1 || wss != fast || full != 4 {
			t.Fatalf("W=%d fast=%d wss=%d full=%d", interval, fast, wss, full)
		}
	}
}

func TestTrafficValidationDoesNotReplaceDurableSettings(t *testing.T) {
	writes := 0
	current := v1.DefaultTelemetrySettings()
	settings := &telemetrySettings{current: &current, write: func(string, any) error { writes++; return nil }, validate: func(v1.TelemetryTrafficSettings) error { return fmt.Errorf("interface missing") }}
	next := current
	next.Revision++
	traffic := v1.DefaultTrafficSettings()
	traffic.Interfaces = "missing"
	next.Traffic = &traffic
	result := settings.apply(next)
	if result.State != "failed" || result.ErrorCode != "invalid_settings" || writes != 0 || settings.current.Revision != current.Revision {
		t.Fatal(result, writes)
	}
}

func TestManagedTCPProbeSettingsApply(t *testing.T) {
	initial := v1.DefaultTelemetrySettings()
	var configured *v1.TelemetryTCPProbeSettings
	s := &telemetrySettings{current: &initial, write: func(string, any) error { return nil }, configureProbe: func(p *v1.TelemetryTCPProbeSettings) { configured = p }}
	next := initial
	next.TcpProbe = &v1.TelemetryTCPProbeSettings{Targets: []string{}, UseGlobal: true}
	if result := s.apply(next); result.ErrorCode != "revision_conflict" || configured != nil {
		t.Fatal("accepted changed settings without a new revision", result)
	}
	cadence, _ := newTelemetryCadence(initial, time.Now())
	if err := cadence.change(next, time.Now()); err == nil {
		t.Fatal("cadence accepted conflicting revision")
	}
	next.Revision++
	next.TcpProbe = &v1.TelemetryTCPProbeSettings{Targets: []string{"example.com:443"}}
	if result := s.apply(next); result.State != "applied" || configured.Targets[0] != "example.com:443" {
		t.Fatal("target not applied", result)
	}
	emptyNames := next
	emptyNames.TcpProbe = &v1.TelemetryTCPProbeSettings{Targets: next.TcpProbe.Targets, Names: []string{}}
	if result := s.apply(emptyNames); result.State != "applied" {
		t.Fatal("optional empty names changed the revision", result)
	}
	bad := next
	bad.Revision++
	bad.TcpProbe = &v1.TelemetryTCPProbeSettings{Targets: []string{"0.0.0.0:80"}}
	if result := s.apply(bad); result.ErrorCode != "invalid_settings" || configured.Targets[0] != "example.com:443" {
		t.Fatal("unsafe target applied", result)
	}
	loopback := next
	loopback.Revision++
	loopback.TcpProbe = &v1.TelemetryTCPProbeSettings{Targets: []string{"127.0.0.1:80"}}
	if result := s.apply(loopback); result.State != "applied" || configured.Targets[0] != "127.0.0.1:80" {
		t.Fatal("loopback target not applied", result)
	}
	next.Revision = loopback.Revision
	s.write = func(string, any) error { return errors.New("disk failed") }
	next.Revision++
	next.TcpProbe = &v1.TelemetryTCPProbeSettings{Targets: []string{}}
	if result := s.apply(next); result.ErrorCode != "persist_failed" || len(configured.Targets) != 1 {
		t.Fatal("failed persistence changed targets", result)
	}
}

func TestExpandedTCPProbeRequiresNewRevision(t *testing.T) {
	old := v1.DefaultTelemetrySettings()
	old.TcpProbe = &v1.TelemetryTCPProbeSettings{Targets: []string{"a.example:80", "b.example:80", "c.example:80"}, Names: []string{"A", "B", "C"}, UseGlobal: true}
	next := old
	next.TcpProbe = &v1.TelemetryTCPProbeSettings{Targets: []string{"a.example:80", "b.example:80", "c.example:80", "d.example:80"}, Names: []string{"A", "B", "C", "D"}, UseGlobal: true}
	s := telemetrySettings{current: &old, write: func(string, any) error { return nil }}
	if result := s.apply(next); result.ErrorCode != "revision_conflict" {
		t.Fatal(result)
	}
	next.Revision++
	if result := s.apply(next); result.State != "applied" {
		t.Fatal(result)
	}
}

func TestTCPProbeConcurrencyRequiresNewRevision(t *testing.T) {
	store, err := state.Open(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	id := state.Identity{PanelURL: "https://panel.test", NodeID: "node"}
	settings, err := loadTelemetrySettings(store, id)
	if err != nil {
		t.Fatal(err)
	}
	changes := 0
	settings.configureProbe = func(*v1.TelemetryTCPProbeSettings) { changes++ }
	current := v1.DefaultTelemetrySettings()
	current.TcpProbe = &v1.TelemetryTCPProbeSettings{Targets: []string{"example.com:443"}}
	if r := settings.apply(current); r.State != "applied" {
		t.Fatal(r)
	}
	cadence, err := newTelemetryCadence(current, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for i, limits := range [][2]uint64{{9, 0}, {9, 7}, {0, 7}, {0, 0}} {
		next := current
		next.TcpProbe = &v1.TelemetryTCPProbeSettings{Targets: current.TcpProbe.Targets, Concurrency: limits[0], LowResourceConcurrency: limits[1]}
		if r := settings.apply(next); r.ErrorCode != "revision_conflict" || changes != i+1 || cadence.change(next, time.Now()) == nil {
			t.Fatal("same revision changed probe concurrency", limits, r, changes)
		}
		next.Revision++
		if r := settings.apply(next); r.State != "applied" || changes != i+2 || cadence.change(next, time.Now()) != nil {
			t.Fatal("new revision did not reconfigure probes", limits, r, changes)
		}
		restored, err := loadTelemetrySettings(store, id)
		if err != nil || restored.current == nil || !sameTelemetrySettings(*restored.current, next) {
			t.Fatal("concurrency was not persisted", limits, err)
		}
		current = next
	}
	for _, limits := range [][2]uint64{{31, 1}, {8, 31}} {
		next := current
		next.Revision++
		next.TcpProbe = &v1.TelemetryTCPProbeSettings{Targets: current.TcpProbe.Targets, Concurrency: limits[0], LowResourceConcurrency: limits[1]}
		if r := settings.apply(next); r.ErrorCode != "invalid_settings" || changes != 5 {
			t.Fatal("invalid concurrency applied", limits, r, changes)
		}
	}
}

func TestICMPSettingsRequireCapabilityAndNewRevision(t *testing.T) {
	next := v1.DefaultTelemetrySettings()
	next.TcpProbe = &v1.TelemetryTCPProbeSettings{Targets: []string{"icmp:example.com", "example.net:443"}, Names: []string{"Echo", "TCP"}, UseGlobal: true}
	previous := next
	projected := next.TcpProbe.TCPOnly()
	previous.TcpProbe = &projected
	s := telemetrySettings{current: &previous, write: func(string, any) error { return nil }}
	if validProbeNegotiation(&next, false) || !validProbeNegotiation(&next, true) {
		t.Fatal("invalid ICMP capability negotiation")
	}
	if r := s.apply(next); r.ErrorCode != "revision_conflict" {
		t.Fatal("accepted conflicting same-revision projection", r)
	}
	next.Revision++
	if r := s.apply(next); r.State != "applied" {
		t.Fatal(r)
	}
}

func TestTelemetrySettingsRollbackSnapshots(t *testing.T) {
	store, err := state.Open(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	id := state.Identity{PanelURL: "https://panel.test", NodeID: "node"}
	load := func() *telemetrySettings {
		t.Helper()
		s, err := loadTelemetrySettings(store, id)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	managed := v1.DefaultTelemetrySettings()
	managed.TcpProbe = &v1.TelemetryTCPProbeSettings{Targets: []string{"example.com:443"}, Concurrency: 8, LowResourceConcurrency: 2}
	if r := load().apply(managed); r.State != "applied" {
		t.Fatal(r)
	}
	var legacy savedTelemetrySettings
	if err := store.ReadTelemetrySettings(&legacy); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("new fields were written into the old Agent's file", err)
	}
	if got := load().current; got == nil || !sameTelemetrySettings(*got, managed) {
		t.Fatal("could not restore a standalone concurrency snapshot", got)
	}

	// A downgraded Agent receives a newer revision projected to the legacy format.
	old := managed
	old.Revision++
	old.TcpProbe = &v1.TelemetryTCPProbeSettings{Targets: managed.TcpProbe.Targets}
	if err := store.Write(state.TelemetrySettingsFile, savedTelemetrySettings{id.PanelURL, id.NodeID, old}); err != nil {
		t.Fatal(err)
	}
	s := load()
	if s.current == nil || !sameTelemetrySettings(*s.current, old) {
		t.Fatal("ignored a newer revision written by an old Agent", s.current)
	}
	managed.Revision = old.Revision + 1
	if r := s.apply(managed); r.State != "applied" {
		t.Fatal(r)
	}
	if err := store.ReadTelemetrySettings(&legacy); err != nil || !sameTelemetrySettings(legacy.Settings, old) {
		t.Fatal("old Agent's snapshot changed during upgrade", err)
	}
	s = load()
	if s.current == nil || !sameTelemetrySettings(*s.current, managed) {
		t.Fatal("upgrade restored stale settings", s.current)
	}
	old.Revision = managed.Revision + 1
	s.write = func(string, any) error { return errors.New("disk full") }
	if r := s.apply(old); r.ErrorCode != "persist_failed" || r.AppliedRevision != managed.Revision {
		t.Fatal("failed write advanced revision", r)
	}
	s = load()
	if s.current == nil || !sameTelemetrySettings(*s.current, managed) {
		t.Fatal("failed write discarded committed revision", s.current)
	}
	if r := s.apply(old); r.State != "applied" {
		t.Fatal(r)
	}
	var preserved savedTelemetrySettings
	if err := store.ReadTelemetryConcurrencySettings(&preserved); err != nil || !sameTelemetrySettings(preserved.Settings, managed) {
		t.Fatal("restoring defaults removed the concurrency snapshot", err)
	}
	if got := load().current; got == nil || !sameTelemetrySettings(*got, old) {
		t.Fatal("default settings were not restored", got)
	}
}

func TestTelemetrySettingsRejectInvalidSnapshotEvenIfOlder(t *testing.T) {
	for _, name := range []string{state.TelemetrySettingsFile, state.TelemetryConcurrencySettingsFile} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "state")
			store, err := state.Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			id := state.Identity{PanelURL: "https://panel.test", NodeID: "node"}
			other := state.TelemetryConcurrencySettingsFile
			if name == other {
				other = state.TelemetrySettingsFile
			}
			valid := savedTelemetrySettings{id.PanelURL, id.NodeID, v1.DefaultTelemetrySettings()}
			valid.Settings.Revision = 2
			valid.Settings.TcpProbe = &v1.TelemetryTCPProbeSettings{Targets: []string{}}
			if err := store.Write(other, valid); err != nil {
				t.Fatal(err)
			}
			reject := func(reason string) {
				t.Helper()
				if _, err := loadTelemetrySettings(store, id); err == nil {
					t.Fatalf("ignored %s in %s", reason, name)
				}
			}
			for _, reason := range []string{"node", "panel", "revision", "concurrency", "conflict"} {
				invalid := valid
				invalid.Settings.Revision = 1
				switch reason {
				case "node":
					invalid.NodeID = "other"
				case "panel":
					invalid.PanelURL = "https://other.test"
				case "revision":
					invalid.Settings.Revision = 0
				case "concurrency":
					invalid.Settings.TcpProbe = &v1.TelemetryTCPProbeSettings{Targets: []string{}, Concurrency: 31}
				case "conflict":
					invalid.Settings.Revision = valid.Settings.Revision
					invalid.Settings.TcpProbe = &v1.TelemetryTCPProbeSettings{Targets: []string{}, LowResourceConcurrency: 4}
				}
				if err := store.Write(name, invalid); err != nil {
					t.Fatal(err)
				}
				reject(reason)
			}
			if err := store.Write(name, valid); err != nil {
				t.Fatal(err)
			}
			if _, err := loadTelemetrySettings(store, id); err != nil {
				t.Fatal("rejected identical revisions", err)
			}
			path := filepath.Join(dir, name)
			// Extra whitespace keeps the JSON valid but exceeds the 64 KiB limit.
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, append(raw, []byte(strings.Repeat(" ", v1.TelemetryMaxFrameBytes))...), 0600); err != nil {
				t.Fatal(err)
			}
			reject("oversized file")
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(dir, other), path); err != nil {
				t.Fatal(err)
			}
			reject("symlink")
		})
	}
}
