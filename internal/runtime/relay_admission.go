package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"

	"github.com/vioira/viorka-agent/internal/config"
	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

// A quota operation may change only admission flags and the command revision.
// Compare against the Agent's applied state, never a draft from the Panel.
func sameRelayBase(current, next v1.EngineCommand) bool {
	normalize := func(c v1.EngineCommand) v1.EngineCommand {
		c.Revision = 0
		c.RelayAdmissionOnly = false
		c.Services = append([]*v1.EngineService(nil), c.Services...)
		for i, s := range c.Services {
			if s == nil {
				continue
			}
			copy := *s
			copy.AdmissionBlocked = false
			c.Services[i] = &copy
		}
		return c
	}
	return current.Name == "realm" && reflect.DeepEqual(normalize(current), normalize(next))
}

func relayBlocked(c v1.EngineCommand) bool {
	for _, s := range c.Services {
		if s != nil && s.AdmissionBlocked {
			return true
		}
	}
	return false
}

type admissionPolicy struct {
	EngineID      string                      `json:"engine_id"`
	Command       v1.EngineCommand            `json:"command"`
	SessionLimits *config.EngineSessionLimits `json:"session_limits,omitempty"`
}

var errRelayFlowLimitsUnavailable = errors.New("Realm flow ceilings require kernel connection limiting")

func hasRelayFlowLimits(limits *config.EngineSessionLimits) bool {
	return limits != nil && (limits.TCPFlowsPerListener != 0 || limits.UDPFlowsPerListener != 0)
}

// Older Realm releases copied an admission-only helper. Before arming a
// limiter, refresh that exact service's private helper so a reboot or
// supervisor restart also restores the applied flow limits.
func (m *Managed) refreshRealmAdmissionHelper(ctx context.Context, dir string) error {
	unitPath := m.unitPath("realm")
	info, err := os.Lstat(unitPath)
	if err != nil || !info.Mode().IsRegular() || !recoveryOwned(info) || info.Mode().Perm()&0022 != 0 || info.Size() > 8192 {
		return os.ErrPermission
	}
	unit, err := os.ReadFile(unitPath)
	if err != nil {
		return err
	}
	if !bytes.Equal(unit, m.unit("realm", dir)) {
		return os.ErrPermission
	}
	helper := filepath.Join(dir, "restore-admission")
	info, err = os.Lstat(helper)
	if err != nil || !info.Mode().IsRegular() || !recoveryOwned(info) || info.Mode().Perm() != 0700 {
		return os.ErrPermission
	}
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	return copyEngineBinary(ctx, helper, executable)
}

func storeAdmission(ctx context.Context, dir, id string, c v1.EngineCommand, limits *config.EngineSessionLimits) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.RelayAdmissionOnly = false
	data, err := json.Marshal(admissionPolicy{EngineID: id, Command: c, SessionLimits: limits})
	if err != nil {
		return err
	}
	return atomicEngineFile(filepath.Join(dir, "admission.json"), data, 0600)
}

// The private copy of the Agent executable serves only this typed pre-start
// hook; supervisor restarts and machine reboots reinstall kernel state even
// when the management connection and main Agent are stopped or uninstalled.
func RestoreRealmAdmission(ctx context.Context) error {
	return NewManaged().restoreRealmAdmission(ctx)
}
func (m *Managed) restoreRealmAdmission(ctx context.Context) error {
	dir := filepath.Join(m.root, "realm")
	if err := privateDirectory(dir); err != nil {
		return err
	}
	var p admissionPolicy
	err := readPrivate(filepath.Join(dir, "admission.json"), &p)
	if os.IsNotExist(err) {
		st, e := m.state("realm")
		if os.IsNotExist(e) || e == nil && !relayBlocked(st.Command) && !hasRelayFlowLimits(st.SessionLimits) {
			return nil
		}
		return os.ErrInvalid
	}
	if err != nil || p.EngineID == "" || p.Command.Name != "realm" || p.Command.Validate("engine.apply") != nil ||
		validateSessionLimits(p.Command, p.SessionLimits) != nil {
		return os.ErrInvalid
	}
	st, err := m.state("realm")
	if err != nil || st.EngineID != p.EngineID {
		return os.ErrInvalid
	}
	return setRelayAdmission(ctx, p.Command, false, p.SessionLimits)
}

func (m *Managed) saveAdmission(ctx context.Context, dir, id string, c v1.EngineCommand, limits *config.EngineSessionLimits) error {
	if err := storeAdmission(ctx, dir, id, c, limits); err != nil {
		return err
	}
	return setRelayAdmission(ctx, c, false, limits)
}
func (m *Managed) admissionOnly(ctx context.Context, dir, id string, c v1.EngineCommand, old managedState, result v1.EngineResult) v1.EngineResult {
	result.ErrorCode = "engine_result_unknown"
	if !old.Installed || !sameRelayBase(old.Command, c) {
		return result
	}
	unit, err := os.ReadFile(m.unitPath("realm"))
	if err != nil || !bytes.Equal(unit, m.unit("realm", dir)) {
		result.ErrorCode = "engine_external"
		return result
	}
	expected, err := m.renderManaged(dir, old.Command, old.SessionLimits)
	if err != nil {
		return result
	}
	current, err := os.ReadFile(filepath.Join(dir, "config.toml"))
	if err != nil || !bytes.Equal(expected, current) {
		return result
	}
	status, code := m.recoveryStatus(ctx, "realm")
	if code != "" {
		result.ErrorCode = code
		return result
	}
	c.RelayAdmissionOnly = false
	if err = m.saveAdmission(ctx, dir, id, c, old.SessionLimits); err != nil {
		return result
	}
	if err = m.save(ctx, "realm", managedState{EngineID: id, Command: c, Installed: true, SessionLimits: old.SessionLimits}); err != nil {
		return result
	}
	result.Status = status
	result.ErrorCode = ""
	return result
}

// When a start/publish fails, restore the previous gate before restoring its
// listeners. The new configuration is never started with the old quota policy.
func (m *Managed) stageBaseAdmission(ctx context.Context, dir, id string, c v1.EngineCommand, previous managedState) (func(context.Context) error, error) {
	if c.Name != "realm" {
		return nil, nil
	}
	old := previous.Command
	_, err := os.Lstat(filepath.Join(dir, "admission.json"))
	if errors.Is(err, os.ErrNotExist) && !relayBlocked(c) && !relayBlocked(old) {
		// Opt in only on a kernel with the actual netlink capability.
		if !SupportsRelayAdmission() {
			if hasRelayFlowLimits(m.sessionLimits) || hasRelayFlowLimits(previous.SessionLimits) {
				return nil, errRelayFlowLimitsUnavailable
			}
			return nil, nil
		}
	} else if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	if err = storeAdmission(ctx, dir, id, c, m.sessionLimits); err != nil {
		return nil, err
	}
	transitional := c
	if c.RunIntent == "running" && old.RunIntent == "running" {
		transitional.Services = append([]*v1.EngineService{}, c.Services...)
		for _, svc := range old.Services {
			if svc.Enabled && svc.AdmissionBlocked {
				transitional.Services = append(transitional.Services, svc)
			}
		}
	}
	restore := func(recovery context.Context) error {
		if old.Name == "" || old.Revision == 0 || old.Validate("engine.apply") != nil {
			// The previous state had no serving configuration.
			old = v1.EngineCommand{Name: "realm", Version: v1.EngineVersion("realm"), Revision: 1, RunIntent: "stopped", Services: []*v1.EngineService{}}
		}
		return m.saveAdmission(recovery, dir, id, old, previous.SessionLimits)
	}
	if err = setRelayAdmission(ctx, transitional, false, m.sessionLimits); err != nil {
		return restore, err
	}
	return restore, nil
}

func admissionPolicyExists(dir string) bool {
	_, err := os.Lstat(filepath.Join(dir, "admission.json"))
	return !errors.Is(err, os.ErrNotExist)
}
