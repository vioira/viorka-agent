package runtime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

// UninstallLocal is called by the installer after the node agent has stopped.
// The private state and the complete init template must independently agree.
func (m *Managed) UninstallLocal(ctx context.Context, name string, purge bool) error {
	if (name != "sing-box" && name != "realm" && name != "xray") || !m.supported() {
		return errors.New("unsupported engine or service manager")
	}
	dir := filepath.Join(m.root, name)
	unit := m.unitPath(name)
	for _, path := range []string{m.root, dir, m.units} {
		mode := os.FileMode(0077)
		if path == m.units && !m.container {
			mode = 0022
		}
		info, err := os.Lstat(path)
		if err != nil || !info.IsDir() || !recoveryOwned(info) || info.Mode().Perm()&mode != 0 {
			return fmt.Errorf("unsafe directory %s", path)
		}
	}
	for _, path := range []string{filepath.Dir(m.root), filepath.Dir(m.units)} {
		for ; path != m.hostRoot && path != "/"; path = filepath.Dir(path) {
			info, err := os.Lstat(path)
			if err != nil || !info.IsDir() || !recoveryOwned(info) || info.Mode().Perm()&0022 != 0 {
				return fmt.Errorf("unsafe parent directory %s", path)
			}
		}
	}
	if err := m.checkOtherService(name); err != nil {
		return err
	}
	info, err := os.Lstat(filepath.Join(dir, "state.json"))
	if err != nil || !recoveryOwned(info) {
		return errors.New("missing or unsafe engine state")
	}
	s, err := m.state(name)
	if err != nil || s.EngineID == "" || s.Command.Name != name {
		return errors.New("invalid engine ownership record")
	}
	info, err = os.Lstat(unit)
	hasUnit := err == nil
	if hasUnit {
		if err := m.checkLocalUninstallUnit(ctx, name, dir, info); err != nil {
			return err
		}
		if err := m.ctl(ctx, name, "stop"); err != nil {
			return fmt.Errorf("stop engine service: %w", err)
		}
		if m.openrc || m.container {
			if status, code := m.recoveryStatus(ctx, name); code != "" || status != "stopped" {
				return errors.New("engine stop not confirmed")
			}
		} else if err := m.checkLocalSystemdUnit(ctx, name, true); err != nil {
			return err
		}
		if err := m.ctl(ctx, name, "disable"); err != nil {
			return fmt.Errorf("disable engine service: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) || s.Installed {
		return errors.New("missing or unreadable managed service")
	}
	if m.openrc {
		if err := m.checkLocalOpenRCMembership(name); err != nil {
			return err
		}
	} else if !m.container && !hasUnit {
		// A previous attempt may have removed the file before reloading systemd.
		if err := m.reloadLocalSystemd(ctx, name); err != nil {
			return err
		}
	}
	if hasUnit && name == "realm" && (admissionPolicyExists(dir) || hasRelayFlowLimits(s.SessionLimits)) {
		if err := setRelayAdmission(ctx, v1.EngineCommand{}, false, nil); err != nil {
			return fmt.Errorf("clear Realm admission rules: %w", err)
		}
	}
	if err := m.clearHopping(ctx, dir, s); err != nil {
		return err
	}
	binaries := []string{name, "previous-binary"}
	if name != "realm" {
		binaries = append(binaries, hoppingHelper, hoppingFile)
	}
	switch name {
	case "realm":
		binaries = append(binaries, "restore-admission")
	case "sing-box":
		binaries = append(binaries, singboxBootstrap)
	}
	for _, binary := range binaries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := os.Remove(filepath.Join(dir, binary)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if hasUnit {
		// Keep the verified unit available until the state records the stop.
		s.Installed = false
		if err := m.save(ctx, name, s); err != nil {
			return err
		}
		if err := os.Remove(unit); err != nil {
			return err
		}
		if !m.openrc && !m.container {
			if err := m.reloadLocalSystemd(ctx, name); err != nil {
				return err
			}
		}
	}
	if purge {
		if err := ctx.Err(); err != nil {
			return err
		}
		if name == "sing-box" && (singboxUserJournalExists(dir) || s.Command.SingboxMetering) {
			if err := removeSingboxMeter(ctx, true); err != nil {
				return fmt.Errorf("sing-box metering: %w", err)
			}
		}
		return purgeLocalEngine(ctx, dir)
	}
	return nil
}

func (m *Managed) checkLocalUninstallUnit(ctx context.Context, name, dir string, info os.FileInfo) error {
	if !info.Mode().IsRegular() || !recoveryOwned(info) || info.Mode().Perm() != m.unitMode() || info.Size() > 8192 {
		return errors.New("unsafe engine service")
	}
	data, err := os.ReadFile(m.unitPath(name))
	if err != nil || !m.localUninstallUnitMatches(name, dir, data) {
		return errors.New("engine service template mismatch")
	}
	return m.checkLocalServiceOverrides(ctx, name)
}

func (m *Managed) checkLocalServiceOverrides(ctx context.Context, name string) error {
	if m.container {
		return nil
	}
	if m.openrc {
		entries, err := os.ReadDir(filepath.Join(m.hostRoot, "etc/conf.d"))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("inspect OpenRC configuration: %w", err)
		}
		service := "viorka-engine-" + name
		for _, entry := range entries {
			if entry.Name() == service || strings.HasPrefix(entry.Name(), service+".") {
				return errors.New("external OpenRC configuration")
			}
		}
		return nil
	}
	return m.checkLocalSystemdUnit(ctx, name, false)
}

func (m *Managed) checkLocalOpenRCMembership(name string) error {
	levels, err := os.ReadDir(m.runlevels)
	if err != nil {
		return fmt.Errorf("inspect OpenRC runlevels: %w", err)
	}
	for _, level := range levels {
		// OpenRC also accepts symlinks to runlevel directories.
		_, err := os.Lstat(filepath.Join(m.runlevels, level.Name(), "viorka-engine-"+name))
		if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
			return errors.New("unable to confirm OpenRC runlevel membership was removed")
		}
	}
	return nil
}

func (m *Managed) localUninstallUnitMatches(name, dir string, data []byte) bool {
	expected := m.unit(name, dir)
	if bytes.Equal(data, expected) || name == "sing-box" && m.singboxUnitOwned(dir, data) {
		return true
	}
	if name == "realm" {
		// Published Realm services predating the admission helper have no hook.
		helper := filepath.Join(dir, "restore-admission") + " realm-admission"
		hook := "ExecStartPre=" + helper + "\n"
		if m.openrc {
			hook = "start_pre() { " + helper + "; }\n"
		}
		return string(data) == strings.Replace(string(expected), hook, "", 1)
	}
	return false
}

func (m *Managed) checkLocalSystemdUnit(ctx context.Context, name string, stopped bool) error {
	props, err := m.systemdEngineProperties(ctx, name)
	if err != nil {
		return fmt.Errorf("inspect systemd engine service: %w", err)
	}
	if drops, ok := props["DropInPaths"]; !ok || drops != "" || props["FragmentPath"] != m.unitPath(name) || props["NeedDaemonReload"] != "no" {
		return errors.New("unexpected loaded systemd engine service")
	}
	if active := props["ActiveState"]; stopped && active != "inactive" && active != "failed" {
		return errors.New("engine stop not confirmed")
	}
	return nil
}

func (m *Managed) reloadLocalSystemd(ctx context.Context, name string) error {
	if err := m.ctl(ctx, name, "daemon-reload"); err != nil {
		return fmt.Errorf("reload engine service manager: %w", err)
	}
	props, err := m.systemdEngineProperties(ctx, name, "-p", "LoadState")
	if err != nil {
		return fmt.Errorf("confirm engine service removal: %w", err)
	}
	active := props["ActiveState"]
	if props["LoadState"] != "not-found" || (active != "inactive" && active != "failed") {
		return errors.New("systemd engine service still loaded or running")
	}
	return nil
}

func purgeLocalEngine(ctx context.Context, dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.Name() != "state.json" {
			if err := os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
				return err
			}
		}
	}
	// Retain the ownership record until the other files have been removed.
	if err := os.Remove(filepath.Join(dir, "state.json")); err != nil {
		return err
	}
	return os.Remove(dir)
}
