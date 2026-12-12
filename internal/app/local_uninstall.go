//go:build !windows

package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/vioira/viorka-agent/internal/config"
	managed "github.com/vioira/viorka-agent/internal/runtime"
	"github.com/vioira/viorka-agent/internal/state"
)

// An earlier --full may already have removed the probe configuration.
// Engine state on its own must not turn a repeated uninstall into a purge.
func engineUninstallDirs(home, rootHome string) ([]string, error) {
	if !filepath.IsAbs(home) {
		return nil, errors.New("engine uninstall requires an absolute HOME")
	}
	homes := []string{filepath.Clean(home)}
	if homes[0] != rootHome {
		homes = append(homes, rootHome)
	}
	var dirs []string
	for i, base := range homes {
		dir := filepath.Join(base, ".viorka-agent")
		configPath := filepath.Join(dir, "agent.json")
		info, err := os.Lstat(configPath)
		if errors.Is(err, os.ErrNotExist) {
			if i == 0 {
				return nil, nil
			}
			dirs = append(dirs, filepath.Join(dir, "state"))
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("inspect Agent configuration for state lock: %w", err)
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || int(stat.Uid) != os.Geteuid() || !info.Mode().IsRegular() || info.Mode().Perm()&0022 != 0 || info.Size() > 1<<20 {
			return nil, errors.New("unsafe Agent configuration for state lock")
		}
		cfg, err := config.LoadFile(configPath)
		if err != nil {
			return nil, fmt.Errorf("read Agent configuration for state lock: %w", err)
		}
		if cfg.ProbeOnly {
			return nil, nil
		}
		stateDir := cfg.StateDir
		if !filepath.IsAbs(stateDir) {
			stateDir = filepath.Join(dir, stateDir)
		}
		dirs = append(dirs, stateDir)
	}
	return dirs, nil
}

func localEngineDirs() ([]string, error) {
	if !managed.Supported() {
		return nil, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	return engineUninstallDirs(home, "/root")
}

func uninstallLocalEngine(name string, purge bool) error {
	dirs, err := localEngineDirs()
	if err != nil {
		return err
	}
	if len(dirs) == 0 {
		return errors.New("engine uninstall requires a non-probe Agent configuration, root and a supported Linux service manager")
	}
	locked := make(map[string]bool)
	for _, stateDir := range dirs {
		resolved, err := filepath.EvalSymlinks(stateDir)
		if errors.Is(err, os.ErrNotExist) {
			if _, err := os.Lstat(stateDir); errors.Is(err, os.ErrNotExist) {
				continue
			}
		}
		if err != nil {
			return fmt.Errorf("resolve Agent state directory: %w", err)
		}
		if locked[resolved] {
			continue
		}
		info, err := os.Lstat(stateDir)
		if err != nil {
			return err
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || stat.Uid != 0 || !info.IsDir() {
			return errors.New("unsafe Agent state directory for engine uninstall")
		}
		store, err := state.Open(stateDir)
		if err != nil {
			return fmt.Errorf("lock Agent state before engine uninstall: %w", err)
		}
		defer store.Close()
		locked[resolved] = true
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	return managed.NewManaged().UninstallLocal(ctx, name, purge)
}
