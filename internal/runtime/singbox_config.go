package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

// Each service ID is validated by the protocol before becoming a filename.
func renderSingboxFiles(c v1.EngineCommand) (map[string][]byte, error) {
	return renderSingboxFilesWithUsers(c, nil)
}

func renderSingboxFilesWithUsers(c v1.EngineCommand, grants []singboxGrant) (map[string][]byte, error) {
	config, err := renderSingboxNative(c, grants)
	if err != nil {
		return nil, err
	}
	log := map[string]any{"level": "warn", "timestamp": true}
	if c.UsesSharedUsers() {
		log = config["log"].(map[string]any)
	}
	docs := map[string]map[string]any{
		"00-base.json":   {"log": log, "outbounds": []any{map[string]any{"type": "direct", "tag": "direct"}}},
		"00-egress.json": {"outbounds": config["outbounds"], "dns": config["dns"], "route": config["route"]},
	}
	for _, inbound := range config["inbounds"].([]map[string]any) {
		docs["01-"+inbound["tag"].(string)+".json"] = map[string]any{"inbounds": []map[string]any{inbound}}
	}
	files := make(map[string][]byte, len(docs))
	for name, doc := range docs {
		b, err := json.MarshalIndent(doc, "", "  ")
		if err != nil {
			return nil, err
		}
		files[name] = append(b, '\n')
	}
	return files, nil
}

func activeConfig(dir, name string) string {
	if name == "sing-box" {
		if _, err := os.Lstat(filepath.Join(dir, "conf.d")); !os.IsNotExist(err) {
			return filepath.Join(dir, "conf.d")
		}
	}
	return filepath.Join(dir, configName(name))
}

// Only links to our own private, sibling generations are allowed. Never follow
// an arbitrary symlink or overwrite a pre-existing operator-owned directory.
func singboxGeneration(dir string) (string, error) {
	target, err := os.Readlink(filepath.Join(dir, "conf.d"))
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if filepath.Base(target) != target || !strings.HasPrefix(target, ".conf-") {
		return "", errors.New("unsafe configuration link")
	}
	if _, err := os.Lstat(filepath.Join(dir, target)); err != nil {
		return "", err
	}
	if err := privateDirectory(filepath.Join(dir, target)); err != nil {
		return "", err
	}
	return target, nil
}

func syncEngineDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func switchSingbox(dir, generation string) error {
	if generation == "" {
		if err := os.Remove(filepath.Join(dir, "conf.d")); err != nil && !os.IsNotExist(err) {
			return err
		}
		return syncEngineDir(dir)
	}
	// A unique private temporary directory avoids reusing a predictable link path.
	tmp, err := os.MkdirTemp(dir, ".link-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	link := filepath.Join(tmp, "conf.d")
	if err = os.Symlink(generation, link); err != nil {
		return err
	}
	if err = os.Rename(link, filepath.Join(dir, "conf.d")); err != nil {
		return err
	}
	return syncEngineDir(dir)
}

var errSingboxConfigMismatch = errors.New("sing-box configuration differs from applied state")

func inspectSingbox(dir string, c v1.EngineCommand) error {
	return inspectSingboxWithUsers(dir, c, nil)
}

func inspectSingboxWithUsers(dir string, c v1.EngineCommand, grants []singboxGrant) error {
	generation, err := singboxGeneration(dir)
	if err != nil {
		return err
	}
	if generation == "" {
		return os.ErrNotExist
	}
	return inspectSingboxGeneration(dir, generation, c, grants)
}

func inspectSingboxGeneration(dir, generation string, c v1.EngineCommand, grants []singboxGrant) error {
	expected, err := renderSingboxFilesWithUsers(c, grants)
	if err != nil {
		return err
	}
	path := filepath.Join(dir, generation)
	entries, err := os.ReadDir(path)
	if err != nil {
		return err
	}
	if len(entries) != len(expected) {
		return errSingboxConfigMismatch
	}
	for _, entry := range entries {
		want, ok := expected[entry.Name()]
		if !ok {
			return errSingboxConfigMismatch
		}
		p := filepath.Join(path, entry.Name())
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
			return errors.New("unsafe configuration file")
		}
		if info.Size() != int64(len(want)) {
			return errSingboxConfigMismatch
		}
		actual, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if !bytes.Equal(want, actual) {
			return errSingboxConfigMismatch
		}
	}
	return nil
}

var errSingboxInvalidConfig = errors.New("invalid sing-box configuration")

// stageSingboxUsers checks a private candidate without selecting it. The caller
// owns the generation after success and may activate it only after the meter
// and durable withdrawal fence are ready.
func (m *Managed) stageSingboxUsers(ctx context.Context, dir string, c v1.EngineCommand, grants []singboxGrant) (string, error) {
	files, err := renderSingboxFilesWithUsers(c, grants)
	if err != nil {
		return "", fmt.Errorf("%w: %w", errSingboxInvalidConfig, err)
	}
	stage, err := os.MkdirTemp(dir, ".conf-")
	if err != nil {
		return "", err
	}
	if err = m.writeSingboxStage(ctx, dir, stage, c, files); err != nil {
		return "", errors.Join(err, os.RemoveAll(stage))
	}
	return filepath.Base(stage), nil
}

func (m *Managed) writeSingboxStage(ctx context.Context, dir, stage string, c v1.EngineCommand, files map[string][]byte) error {
	for name, data := range files {
		if err := atomicEngineFile(filepath.Join(stage, name), data, 0600); err != nil {
			return err
		}
	}
	if err := syncEngineDir(dir); err != nil {
		return err
	}
	if err := m.validate(ctx, dir, c, stage); err != nil {
		return fmt.Errorf("%w: %w", errSingboxInvalidConfig, err)
	}
	return nil
}

func (m *Managed) prepareConfig(ctx context.Context, dir string, c v1.EngineCommand) (func(context.Context) error, func(), string) {
	if c.Name != "sing-box" {
		return m.prepareSingle(ctx, dir, c)
	}
	files, err := renderSingboxFiles(c)
	if err != nil {
		return nil, nil, "engine_invalid_config"
	}
	previous, err := singboxGeneration(dir)
	if err != nil {
		return nil, nil, "engine_io_failed"
	}
	unitPath := m.unitPath(c.Name)
	oldUnit, err := os.ReadFile(unitPath)
	if err != nil || !m.ownsUnit(oldUnit) {
		return nil, nil, "engine_io_failed"
	}
	stage, err := os.MkdirTemp(dir, ".conf-")
	if err != nil {
		return nil, nil, "engine_io_failed"
	}
	next := filepath.Base(stage)
	// Delete only an inactive generation after success or a completed rollback.
	// A failed rollback retains both generations for investigation/recovery.
	cleanup := func() {
		active, e := singboxGeneration(dir)
		if e != nil {
			return
		}
		if active == next && previous != "" {
			_ = os.RemoveAll(filepath.Join(dir, previous))
		}
		if active == previous {
			_ = os.RemoveAll(stage)
		}
	}
	if err = m.writeSingboxStage(ctx, dir, stage, c, files); err != nil {
		if errors.Is(err, errSingboxInvalidConfig) {
			return nil, cleanup, "engine_invalid_config"
		}
		return nil, cleanup, "engine_io_failed"
	}
	rollback := func(recovery context.Context) error {
		if err := switchSingbox(dir, previous); err != nil {
			return err
		}
		if err := atomicEngineFile(unitPath, oldUnit, m.unitMode()); err != nil {
			return err
		}
		return m.ctl(recovery, c.Name, "daemon-reload")
	}
	if err := checkpoint(ctx, "apply_config"); err != nil {
		return nil, cleanup, "engine_io_failed"
	}
	err = switchSingbox(dir, next)
	if err == nil {
		err = atomicEngineFile(unitPath, m.unit(c.Name, dir), m.unitMode())
	}
	if err == nil {
		err = m.ctl(ctx, c.Name, "daemon-reload")
	}
	if err != nil {
		recovery, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if rollback(recovery) != nil {
			return nil, nil, "engine_rollback_failed"
		}
		return nil, cleanup, "engine_io_failed"
	}
	return rollback, cleanup, ""
}
