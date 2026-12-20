package runtime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

const containerAgentDir = "/root/.viorka-agent"
const containerAgentUnit = unitMarker + "container agent\n"
const containerMarker = ".container-service"

var ErrContainerStopped = errors.New("container service stopped")
var ErrContainerAgentStart = errors.New("container Agent start failed")

// ContainerAgentService is a local installer/operator entry point. Engine control
// goes through Managed.Execute and its ownership, revision and health checks.
func ContainerAgentService(ctx context.Context, op string) error {
	switch op {
	case "start", "restart", "stop", "status":
	default:
		return errors.New("unsupported container service operation")
	}
	if !ContainerSupported() {
		return errors.New("container process control is unavailable")
	}
	if err := checkContainerDirectory(containerAgentDir); err != nil {
		return err
	}
	if err := checkContainerAgentUnit(); err != nil {
		return err
	}
	return containerControl(ctx, containerAgentDir, "agent", op)
}

func checkContainerAgentUnit() error {
	data, err := readManagedUnit(filepath.Join(containerAgentDir, containerMarker))
	if err != nil || string(data) != containerAgentUnit {
		return errors.New("container Agent service template mismatch")
	}
	return nil
}

func ContainerSupported() bool {
	return Supported() && serviceManager("/") == "container"
}

func checkContainerDirectory(dir string) error {
	for path := dir; path != "/"; path = filepath.Dir(path) {
		info, err := os.Lstat(path)
		if err != nil || !info.IsDir() || !recoveryOwned(info) || info.Mode().Perm()&0022 != 0 {
			return fmt.Errorf("unsafe container service directory %s", path)
		}
	}
	return nil
}

func readManagedUnit(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || !recoveryOwned(info) || info.Mode().Perm()&0022 != 0 || info.Size() > 8192 {
		return nil, errors.New("unsafe managed service template")
	}
	return os.ReadFile(path)
}

func (m *Managed) containerCtl(ctx context.Context, name, op string) error {
	dir := filepath.Join(m.root, name)
	if err := checkContainerDirectory(dir); err != nil {
		return err
	}
	if op == "daemon-reload" {
		// No init daemon caches these manifests.
		return nil
	}
	unit, err := readManagedUnit(m.unitPath(name))
	if err != nil || !bytes.Equal(unit, m.unit(name, dir)) && !(name == "sing-box" && m.singboxUnitOwned(dir, unit)) {
		return errors.New("container engine service template mismatch")
	}
	switch op {
	case "enable", "disable":
		// There is no boot runlevel in this backend. The engine's desired
		// state is persisted by the caller after the live operation succeeds.
		return nil
	case "is-active":
		op = "status"
	}
	return containerControl(ctx, dir, name, op)
}

// Resolve only installer-owned entry points. Never execute a command from the
// manifest. The same launch arguments generate the native init templates.
func containerCommand(ctx context.Context, name string) (string, []string, error) {
	if name == "agent" {
		if err := checkContainerAgentUnit(); err != nil {
			return "", nil, err
		}
		return filepath.Join(containerAgentDir, "viorka-agent"), []string{"run", "--config", filepath.Join(containerAgentDir, "agent.json")}, nil
	}
	m := NewManaged()
	dir := filepath.Join(m.root, name)
	unit, err := readManagedUnit(m.unitPath(name))
	if err != nil {
		return "", nil, err
	}
	wrapped := name == "sing-box" && m.singboxUnitOwned(dir, unit)
	if !wrapped && !bytes.Equal(unit, m.unit(name, dir)) {
		return "", nil, errors.New("container engine service template mismatch")
	}
	if name == "realm" {
		if err := m.restoreRealmAdmission(ctx); err != nil {
			return "", nil, err
		}
	}
	path, args := engineCommand(name, dir, wrapped)
	return path, args, nil
}
