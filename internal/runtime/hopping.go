package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"time"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

const hoppingHelper = "restore-hopping"
const hoppingFile = "hopping.json"

var errHoppingOccupied = errors.New("Hysteria2 UDP range is already in use")

type hopListener struct {
	Target netip.AddrPort
	Ports  v1.PortRange
}

func (l hopListener) valid() bool {
	a := l.Target.Addr()
	return a.IsValid() && a.Zone() == "" && !a.Is4In6() && !a.IsMulticast() && !a.IsLoopback() && l.Target.Port() != 0 && l.Ports.Start > 0 && l.Ports.Start <= l.Ports.End && l.Ports.End <= 65535
}

type hoppingPolicy struct {
	EngineID  string
	Name      string
	Listeners []hopListener
}

func hoppingListeners(c v1.EngineCommand) ([]hopListener, error) {
	var out []hopListener
	for _, s := range c.Services {
		if s == nil {
			return nil, os.ErrInvalid
		}
		if s.HoppingPorts == "" || !s.Enabled || c.RunIntent != "running" {
			continue
		}
		ranges, ok := v1.ParseHoppingPorts(s.HoppingPorts)
		a, err := netip.ParseAddr(s.ListenHost)
		if !ok || s.Protocol != "hysteria2" || err != nil || s.ListenPort > 65535 {
			return nil, os.ErrInvalid
		}
		for _, span := range ranges {
			l := hopListener{Target: netip.AddrPortFrom(a, uint16(s.ListenPort)), Ports: span}
			if !l.valid() {
				return nil, os.ErrInvalid
			}
			if span.Start == span.End && span.Start == int(s.ListenPort) {
				continue
			}
			out = append(out, l)
		}
	}
	return out, nil
}

func validHoppingHook(dir string) bool {
	info, err := os.Lstat(filepath.Join(dir, hoppingHelper))
	return err == nil && info.Mode().IsRegular() && recoveryOwned(info) && info.Mode().Perm() == 0700
}

func hasHoppingHook(dir string) bool {
	_, err := os.Lstat(filepath.Join(dir, hoppingHelper))
	return !errors.Is(err, os.ErrNotExist)
}

// A private, typed pre-start hook survives an Agent outage or removal. Never
// replace a customized service template or run a command supplied by Panel.
func (m *Managed) ensureHoppingHook(ctx context.Context, dir, name string) error {
	if m.container {
		return nil
	}
	path := m.unitPath(name)
	before, err := readManagedUnit(path)
	if err != nil || !m.localUninstallUnitMatches(name, dir, before) {
		return os.ErrPermission
	}
	wrapped := name == "sing-box" && m.singboxUnitOwned(dir, before)
	helper := filepath.Join(dir, hoppingHelper)
	if hasHoppingHook(dir) {
		if !validHoppingHook(dir) {
			return os.ErrPermission
		}
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if err = copyEngineBinary(ctx, helper, exe); err != nil {
		return err
	}
	if err = atomicEngineFile(path, m.managedUnit(name, dir, wrapped), m.unitMode()); err == nil {
		err = m.ctl(ctx, name, "daemon-reload")
	}
	if err != nil {
		undo, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if restore := atomicEngineFile(path, before, m.unitMode()); restore != nil {
			return errors.Join(err, restore)
		}
		return errors.Join(err, os.Remove(helper), m.ctl(undo, name, "daemon-reload"))
	}
	return nil
}

func (m *Managed) saveHopping(ctx context.Context, dir, id, name string, listeners []hopListener) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	data, err := json.Marshal(hoppingPolicy{id, name, listeners})
	if err != nil {
		return err
	}
	if err = atomicEngineFile(filepath.Join(dir, hoppingFile), data, 0600); err != nil {
		return err
	}
	return syncHopping(ctx, name, listeners, false)
}

func (m *Managed) stageHopping(ctx context.Context, dir, id string, next, old v1.EngineCommand) (func(context.Context) error, error) {
	if !next.UsesHopping() && !old.UsesHopping() {
		return nil, nil
	}
	before, err := hoppingListeners(old)
	if err != nil {
		return nil, err
	}
	listeners, err := hoppingListeners(next)
	if err != nil {
		return nil, err
	}
	if err = checkHoppingSockets(ctx, m.hostRoot, listeners); err != nil {
		return nil, err
	}
	if err = m.ensureHoppingHook(ctx, dir, next.Name); err != nil {
		return nil, err
	}
	restore := func(ctx context.Context) error { return m.saveHopping(ctx, dir, id, next.Name, before) }
	return restore, m.saveHopping(ctx, dir, id, next.Name, listeners)
}

func (m *Managed) readHopping(dir, id, name string) ([]hopListener, error) {
	path := filepath.Join(dir, hoppingFile)
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !recoveryOwned(info) {
		return nil, os.ErrPermission
	}
	var p hoppingPolicy
	if err := readPrivate(path, &p); err != nil {
		return nil, err
	}
	if id == "" || p.EngineID != id || p.Name != name || len(p.Listeners) > 32*16 {
		return nil, os.ErrInvalid
	}
	for _, l := range p.Listeners {
		if !l.valid() {
			return nil, os.ErrInvalid
		}
	}
	return p.Listeners, nil
}

func (m *Managed) verifyHopping(ctx context.Context, dir string, state managedState) error {
	name := state.Command.Name
	if name == "realm" {
		return nil
	}
	if !state.Command.UsesHopping() {
		if _, err := os.Lstat(filepath.Join(dir, hoppingFile)); os.IsNotExist(err) {
			return nil
		}
	}
	if !m.container {
		unit, err := readManagedUnit(m.unitPath(name))
		if err != nil || !validHoppingHook(dir) || !m.localUninstallUnitMatches(name, dir, unit) {
			return os.ErrPermission
		}
	}
	actual, err := m.readHopping(dir, state.EngineID, name)
	if err != nil {
		return err
	}
	expected, err := hoppingListeners(state.Command)
	if err != nil || !slices.Equal(actual, expected) {
		return os.ErrInvalid
	}
	if !state.Command.UsesHopping() && !SupportsHopping() {
		// A removed range must not make a later single-port deployment
		// depend on elevated kernel capabilities.
		return nil
	}
	return syncHopping(ctx, name, expected, true)
}

func RestoreHopping(ctx context.Context, name string) error {
	return NewManaged().restoreHopping(ctx, name)
}

func (m *Managed) restoreHopping(ctx context.Context, name string) error {
	if name != "sing-box" && name != "xray" {
		return os.ErrInvalid
	}
	dir := filepath.Join(m.root, name)
	if err := checkPrivateDirectory(dir); err != nil {
		return err
	}
	state, err := m.state(name)
	if err != nil || !state.Installed || state.Command.Name != name {
		return os.ErrInvalid
	}
	listeners, err := m.readHopping(dir, state.EngineID, name)
	if os.IsNotExist(err) && !state.Command.UsesHopping() {
		return nil
	}
	if err != nil {
		return err
	}
	if len(listeners) == 0 && !SupportsHopping() {
		return nil
	}
	if err = checkHoppingSockets(ctx, m.hostRoot, listeners); err != nil {
		return err
	}
	return syncHopping(ctx, name, listeners, false)
}

func (m *Managed) clearHopping(ctx context.Context, dir string, state managedState) error {
	if state.Command.Name != "sing-box" && state.Command.Name != "xray" {
		return nil
	}
	if !state.Command.UsesHopping() {
		if _, err := os.Lstat(filepath.Join(dir, hoppingFile)); os.IsNotExist(err) {
			return nil
		}
		if !SupportsHopping() {
			listeners, err := m.readHopping(dir, state.EngineID, state.Command.Name)
			if err == nil && len(listeners) == 0 {
				return nil
			}
		}
	}
	if err := m.saveHopping(ctx, dir, state.EngineID, state.Command.Name, nil); err != nil {
		return fmt.Errorf("clear port hopping: %w", err)
	}
	return nil
}

func hoppingFailure(ctx context.Context, err error) string {
	if errors.Is(err, errHoppingOccupied) {
		reportReason(ctx, "跳跃范围与节点已有 UDP 监听冲突，请更换端口范围", nil)
		return "engine_port_conflict"
	}
	reportReason(ctx, "无法核验 Hysteria2 端口转发，请检查 nftables、网络管理权限和服务配置", nil)
	return "engine_dependency_missing"
}

func rollbackHopping(ctx context.Context, undo func(context.Context) error) bool {
	if undo == nil {
		return true
	}
	fallback, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return undo(fallback) == nil
}
