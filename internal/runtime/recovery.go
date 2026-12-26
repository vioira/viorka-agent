package runtime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

// RecoverySnapshots uses the same read-only observation as online recovery.
func (m *Managed) RecoverySnapshots(ctx context.Context) ([]*v1.EngineRecovery, error) {
	items := []*v1.EngineRecovery{}
	for _, name := range []string{"sing-box", "xray", "realm"} {
		snapshot, code := m.recoverySnapshot(ctx, name)
		if code != "" {
			return nil, fmt.Errorf("cannot recover %s: %s", name, code)
		}
		if snapshot != nil {
			items = append(items, snapshot)
		}
	}
	return items, nil
}

func (m *Managed) recoverySnapshot(ctx context.Context, name string) (*v1.EngineRecovery, string) {
	return m.observeManaged(ctx, name, true)
}

// Rotation verifies ownership and the published files even when the previous certificate has expired.
func (m *Managed) observeManaged(ctx context.Context, name string, checkHealth bool) (*v1.EngineRecovery, string) {
	if ctx.Err() != nil {
		return nil, "deadline_exceeded"
	}
	dir := filepath.Join(m.root, name)
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		return nil, ""
	} else if err != nil {
		return nil, "engine_io_failed"
	}
	for _, path := range []string{m.root, dir} {
		info, err := os.Lstat(path)
		if err != nil || !info.IsDir() || !recoveryOwned(info) || info.Mode().Perm()&0077 != 0 {
			return nil, "engine_io_failed"
		}
	}
	stateFile, err := os.Lstat(filepath.Join(dir, "state.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, ""
	}
	if err != nil || !recoveryOwned(stateFile) {
		return nil, "engine_io_failed"
	}
	state, err := m.state(name)
	if err == nil && !state.Installed {
		return nil, ""
	}
	if err != nil || state.Command.Name != name {
		return nil, "engine_io_failed"
	}
	if !m.supported() {
		return nil, "engine_unsupported"
	}
	command := state.Command
	if !v1.EngineVersionSupported(name, command.Version) {
		return nil, "engine_unsupported"
	}
	snapshot := &v1.EngineRecovery{EngineID: state.EngineID, Command: &command, Status: "stopped"}
	if v1.ValidateEngineRecovery([]*v1.EngineRecovery{snapshot}) != nil {
		return nil, "engine_config_unavailable"
	}
	unitPath := m.unitPath(name)
	info, err := os.Lstat(unitPath)
	if err != nil || !info.Mode().IsRegular() || !recoveryOwned(info) || info.Mode().Perm()&0022 != 0 || info.Size() > 8192 {
		return nil, "engine_external"
	}
	unit, err := os.ReadFile(unitPath)
	if err != nil {
		return nil, "engine_io_failed"
	}
	expected := m.unit(name, dir)
	singbox, err := m.installedSingboxJournal(dir, state.EngineID, command)
	if err != nil || singbox != nil && singbox.Pending != nil {
		return nil, "engine_result_unknown"
	}
	wrapped := name == "sing-box" && (state.Command.SingboxMetering || singbox != nil || singboxQuotaFilesExist(dir)) && m.singboxUnitOwned(dir, unit)
	if !wrapped && !bytes.Equal(unit, expected) {
		return nil, "engine_external"
	}

	binary := filepath.Join(dir, name)
	info, err = os.Lstat(binary)
	if err != nil || !info.Mode().IsRegular() || !recoveryOwned(info) || info.Mode().Perm() != 0700 {
		return nil, "engine_binary_unusable"
	}
	if code := m.verifyBinary(ctx, binary, command); code != "" {
		return nil, code
	}
	status, code := m.recoveryStatus(ctx, name)
	if code != "" {
		return nil, code
	}
	snapshot.Status = status
	if m.verifyHopping(ctx, dir, state) != nil {
		return nil, "engine_result_unknown"
	}
	if name == "realm" && (admissionPolicyExists(dir) || relayBlocked(command) || hasRelayFlowLimits(state.SessionLimits)) && setRelayAdmission(ctx, command, true, state.SessionLimits) != nil {
		return nil, "engine_result_unknown"
	}

	snapshot.Unconfigured = !requiresConfig(command) && snapshot.Status == "stopped"
	for _, path := range []string{filepath.Join(dir, configName(name)), filepath.Join(dir, "conf.d")} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			snapshot.Unconfigured = false
		}
	}
	if !snapshot.Unconfigured {
		if singbox != nil {
			if !wrapped || inspectSingboxWithUsers(dir, command, singbox.Current.grants()) != nil || checkHealth && m.verifySingboxSelection(ctx, dir, singbox.Current, snapshot.Status == "running") != nil {
				return nil, "engine_config_unavailable"
			}
		} else if err := m.verifyBaseConfig(dir, state); err != nil {
			return nil, "engine_config_unavailable"
		}
		if checkHealth && singbox == nil && snapshot.Status == "running" && m.healthyWithSessionLimits(ctx, command, state.SessionLimits) != nil {
			return nil, "engine_result_unknown"
		}
		if err := m.loadEndpointBackup(snapshot); err != nil {
			return nil, "engine_io_failed"
		}
	}
	return snapshot, ""
}

func (m *Managed) verifyBaseConfig(dir string, state managedState) error {
	c := state.Command
	if c.Name == "sing-box" {
		return inspectSingbox(dir, c)
	}
	expected, err := m.renderManaged(dir, c, state.SessionLimits)
	if err != nil {
		return err
	}
	path := activeConfig(dir, c.Name)
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || !recoveryOwned(info) || info.Mode().Perm() != 0600 || info.Size() != int64(len(expected)) {
		return errors.New("unsafe or mismatched engine configuration")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if !bytes.Equal(expected, data) {
		return errors.New("engine configuration differs from applied state")
	}
	return nil
}

func (m *Managed) recoveryStatus(ctx context.Context, name string) (string, string) {
	if m.openrc || m.container {
		err := m.ctl(ctx, name, "is-active")
		if ctx.Err() != nil {
			return "", "engine_result_unknown"
		}
		if err == nil {
			return "running", ""
		}
		var exit interface{ ExitCode() int }
		if m.container && errors.Is(err, ErrContainerStopped) || m.openrc && errors.As(err, &exit) && exit.ExitCode() == 3 {
			return "stopped", ""
		}
		reportFailure(ctx, err)
		return "", "engine_result_unknown"
	}
	props, err := m.systemdEngineProperties(ctx, name)
	if err != nil || ctx.Err() != nil {
		reportFailure(ctx, err)
		return "", "engine_result_unknown"
	}
	if drops, ok := props["DropInPaths"]; !ok || drops != "" || props["FragmentPath"] != m.unitPath(name) {
		return "", "engine_external"
	}
	if props["NeedDaemonReload"] != "no" {
		return "", "engine_result_unknown"
	}
	switch props["ActiveState"] {
	case "active":
		return "running", ""
	case "inactive":
		return "stopped", ""
	default:
		return "", "engine_result_unknown"
	}
}

func (m *Managed) systemdEngineProperties(ctx context.Context, name string, extra ...string) (map[string]string, error) {
	args := []string{"show", "--all", "viorka-engine-" + name + ".service", "-p", "ActiveState", "-p", "FragmentPath", "-p", "DropInPaths", "-p", "NeedDaemonReload"}
	var output commandOutput
	if err := m.readSupervisor(ctx, &output, systemctl(), append(args, extra...)...); err != nil {
		return nil, err
	}
	if output.truncated {
		return nil, errors.New("systemd response too large")
	}
	props := map[string]string{}
	for _, line := range strings.Split(string(output.data), "\n") {
		if key, value, ok := strings.Cut(line, "="); ok {
			props[key] = value
		}
	}
	return props, nil
}
