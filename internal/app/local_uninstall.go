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

func uninstallLocalEngine(name string, purge bool) error {
	if !managed.Supported() {
		return errors.New("engine uninstall requires root and a supported Linux service manager")
	}
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return errors.New("engine uninstall requires an absolute HOME")
	}
	// Host engines are shared by root installations, including foreground ones.
	homes := []string{"/root"}
	if filepath.Clean(home) != "/root" {
		homes = append(homes, home)
	}
	locked := make(map[string]bool)
	for _, home := range homes {
		dir := filepath.Join(home, ".viorka-agent")
		stateDir := filepath.Join(dir, "state")
		configPath := filepath.Join(dir, "agent.json")
		info, err := os.Lstat(configPath)
		if err == nil {
			stat, ok := info.Sys().(*syscall.Stat_t)
			if !ok || stat.Uid != 0 || !info.Mode().IsRegular() || info.Mode().Perm()&0022 != 0 || info.Size() > 1<<20 {
				return errors.New("unsafe Agent configuration for state lock")
			}
			cfg, err := config.LoadFile(configPath)
			if err != nil {
				return fmt.Errorf("read Agent configuration for state lock: %w", err)
			}
			stateDir = cfg.StateDir
			if !filepath.IsAbs(stateDir) {
				stateDir = filepath.Join(dir, stateDir)
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("inspect Agent configuration for state lock: %w", err)
		}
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
		info, err = os.Lstat(stateDir)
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
