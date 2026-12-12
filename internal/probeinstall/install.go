// Package probeinstall manages only the fixed local probe service. Its command
// is never exposed to the WSS task dispatcher.
package probeinstall

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/vioira/viorka-agent/internal/config"
	"github.com/vioira/viorka-agent/internal/connection"
	"github.com/vioira/viorka-agent/internal/state"
)

const (
	configName  = "agent.json"
	ownership   = "probe-install.json"
	serviceName = "ViorkaAgent"
)

type service interface {
	inspect(ctx context.Context) (installed, running bool, err error)
	create(context.Context) error
	start(context.Context) error
	stop(context.Context) error
	remove(context.Context) error
}

// Windows creates an Application event source separately from the SCM
// service. The private journal owns it even between the two system calls.
type eventService interface {
	bindEventSource(string)
	removeOrphanSource() error
}

type installation struct {
	dir, exe string
	manager  service
}
type options struct {
	origin, ca, node, token  string
	batch, uninstall, status bool
}
type record struct {
	Digest      string `json:"sha256"`
	Trial       *trial `json:"trial,omitempty"`
	EventSource string `json:"event_source,omitempty"`
}

// Digest remains the last committed version until the new service has
// started. The private record is synced before stopping the old service.
type trial struct {
	Candidate string `json:"candidate"`
	Backup    string `json:"backup,omitempty"`
	Installed bool   `json:"installed"`
	Running   bool   `json:"running"`
}

func parse(args []string, in io.Reader) (options, error) {
	if len(args) == 1 && args[0] == "--registration-status" {
		return options{status: true}, nil
	}
	var opt options
	flags := flag.NewFlagSet("probe-install", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.StringVar(&opt.origin, "url", "", "HTTPS Panel origin")
	flags.StringVar(&opt.ca, "ca-file", "", "local CA file")
	flags.StringVar(&opt.node, "reenroll-node", "", "replace this identity only")
	flags.BoolVar(&opt.batch, "registration", false, "batch token")
	flags.BoolVar(&opt.uninstall, "uninstall", false, "remove service and binary")
	stdin := flags.Bool("token-stdin", false, "read token from stdin")
	if flags.Parse(args) != nil || flags.NArg() != 0 || opt.uninstall && len(args) != 1 {
		return opt, errors.New("invalid probe-install arguments")
	}
	if *stdin {
		raw, err := io.ReadAll(io.LimitReader(in, 130))
		if err != nil {
			return opt, err
		}
		opt.token = strings.TrimSpace(string(raw))
		if len(raw) >= 130 || !regexp.MustCompile("^[0-9a-f]{64}$").MatchString(opt.token) {
			return opt, errors.New("invalid registration token")
		}
	}
	if opt.ca != "" && !filepath.IsAbs(opt.ca) {
		return opt, errors.New("CA file must be an absolute path")
	}
	if opt.node != "" && (opt.batch || !regexp.MustCompile("^[a-zA-Z0-9_-]{1,128}$").MatchString(opt.node)) {
		return opt, errors.New("invalid re-enrollment target")
	}
	if (opt.node != "" || opt.batch || *stdin) && (!*stdin || opt.origin == "") {
		return opt, errors.New("invalid registration parameters")
	}
	return opt, nil
}

func digestFile(path string, w io.Writer) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > 128<<20 {
		return "", errors.New("unsafe probe executable")
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(w, hash), io.LimitReader(f, info.Size()+1))
	if err != nil {
		return "", err
	}
	if n != info.Size() {
		return "", errors.New("probe executable changed")
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func (i installation) stage(source string) (string, string, error) {
	f, err := os.CreateTemp(i.dir, ".agent-*")
	if err != nil {
		return "", "", err
	}
	path := f.Name()
	digest, err := digestFile(source, f)
	if err == nil {
		err = f.Chmod(0700)
	}
	if err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return "", "", errors.Join(err, os.Remove(path))
	}
	return path, digest, nil
}

func (i installation) configuration(store *state.Store, opt options) (config.Local, error) {
	path := filepath.Join(i.dir, "state")
	cfg := config.Local{TelemetryV3: true, LogLevel: "warn"}
	err := store.Read(configName, &cfg)
	if errors.Is(err, os.ErrNotExist) {
		if opt.origin == "" || opt.token == "" {
			return cfg, errors.New("first installation requires --url and --token-stdin")
		}
		if _, e := os.Lstat(path); !errors.Is(e, os.ErrNotExist) {
			return cfg, errors.New("state exists without configuration, restore agent.json first")
		}
		cfg.PanelURL, cfg.StateDir, cfg.ProbeOnly, cfg.CAFile = opt.origin, path, true, opt.ca
		cfg.NodeName, err = os.Hostname()
		if err == nil {
			err = cfg.Validate()
		}
		if err == nil {
			err = store.Write(configName, cfg)
		}
	} else if err == nil {
		if !cfg.ProbeOnly || cfg.StateDir != path || opt.ca != "" && opt.ca != cfg.CAFile || opt.origin != "" && opt.node == "" && cfg.PanelURL != opt.origin {
			return cfg, errors.New("existing configuration differs, preserved")
		}
		err = cfg.Validate()
	}
	return cfg, err
}

// Only used to decide whether the installer should prompt for a token.
// State can change while the service is running, so registration rechecks it.
func (i installation) registrationStatus() (string, error) {
	cfg := config.Local{TelemetryV3: true, LogLevel: "warn"}
	err := state.ReadServiceConfig(filepath.Join(i.dir, configName), &cfg)
	if errors.Is(err, os.ErrNotExist) {
		if _, e := os.Lstat(filepath.Join(i.dir, "state")); !errors.Is(e, os.ErrNotExist) {
			return "", errors.New("state exists without configuration, restore agent.json first")
		}
		return "needs-registration", nil
	}
	if err != nil {
		return "", err
	}
	if !cfg.ProbeOnly || cfg.StateDir != filepath.Join(i.dir, "state") {
		return "", errors.New("expected private probe service configuration")
	}
	if err := cfg.Validate(); err != nil {
		return "", err
	}
	id, err := state.ServiceNodeID(cfg.StateDir, cfg.PanelURL)
	if err != nil {
		return "", err
	}
	if id == "" {
		return "needs-registration", nil
	}
	return "registered", nil
}

var errAlreadyRegistered = errors.New("already registered, omit token when upgrading")

func register(ctx context.Context, cfg config.Local, opt options) error {
	store, err := state.Open(cfg.StateDir)
	if err != nil {
		return err
	}
	defer store.Close()
	// Explicit reenrollment checks any pending exchange under the same lock.
	// Ordinary registration must continue to reject an orphaned state file.
	if opt.node == "" {
		registered, err := store.Registered(cfg.PanelURL)
		if err != nil {
			return err
		}
		if registered {
			if opt.token != "" {
				return errAlreadyRegistered
			}
			return nil
		}
	}
	if opt.token == "" {
		return errors.New("registration requires --token-stdin")
	}
	client, err := connection.New(cfg, store)
	if err != nil {
		return err
	}
	defer client.Close()
	if opt.node != "" {
		return client.Reenroll(ctx, opt.token, opt.node, opt.origin)
	}
	return client.Register(ctx, opt.token, "")
}

// Validate ownership, stage and sync the candidate before stopping the service.
// The installation lock covers rollback as well. Identity is never rolled back:
// registration may already have committed at the Panel.
func (i installation) apply(ctx context.Context, source string, opt options) (result error) {
	if opt.uninstall {
		if _, err := os.Lstat(i.dir); errors.Is(err, os.ErrNotExist) {
			return errors.New("no probe installation")
		}
	}
	store, err := state.Open(i.dir)
	if err != nil {
		return err
	}
	defer store.Close()
	var old record
	err = store.Read(ownership, &old)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	events, _ := i.manager.(eventService)
	if old.EventSource != "" && (events == nil || !validSource.MatchString(old.EventSource) || old.Trial == nil && !validDigest.MatchString(old.Digest)) {
		return errors.New("invalid event source ownership record")
	}
	if events != nil {
		events.bindEventSource(old.EventSource)
	}
	if old.Trial != nil {
		if err := i.rollback(ctx, store, old); err != nil {
			return fmt.Errorf("recover interrupted installation: %w", err)
		}
		old.Trial = nil
	}
	installed, running, err := i.manager.inspect(ctx)
	if err != nil {
		return err
	}
	if installed && old.Digest == "" {
		return errors.New("unowned service, refusing changes")
	}
	target := filepath.Join(i.dir, i.exe)
	_, err = os.Lstat(target)
	exists := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if exists {
		digest, err := digestFile(target, io.Discard)
		if err != nil {
			return err
		}
		if digest != old.Digest {
			return errors.New("unrecognized probe binary, refusing changes")
		}
	} else if installed {
		return errors.New("managed service is missing its binary")
	}
	if opt.uninstall && !exists {
		return errors.New("no managed probe executable")
	}
	if events != nil && !installed {
		// An uninstall may have been interrupted just after SCM deletion.
		if err := events.removeOrphanSource(); err != nil {
			return err
		}
		if !opt.uninstall {
			var id [16]byte
			rand.Read(id[:])
			old.EventSource = hex.EncodeToString(id[:])
			events.bindEventSource(old.EventSource)
		}
	}
	var cfg config.Local
	var staged, digest string
	if !opt.uninstall {
		staged, digest, err = i.stage(source)
		if err != nil {
			return err
		}
		defer os.Remove(staged)
		cfg, err = i.configuration(store, opt)
		if err != nil {
			return err
		}
		if installed {
			id, err := state.ServiceNodeID(cfg.StateDir, cfg.PanelURL)
			if err != nil {
				return err
			}
			if id != "" && opt.node == "" && opt.token != "" {
				return errAlreadyRegistered
			}
			if id != "" && opt.node != "" && id != opt.node {
				return errors.New("existing identity belongs to another node; preserved")
			}
			if id == "" && opt.token == "" {
				return errors.New("registration requires --token-stdin")
			}
		}
	}
	if opt.uninstall {
		if installed {
			if err := i.manager.stop(ctx); err != nil {
				return fmt.Errorf("stop probe: %w", err)
			}
		}
		// Exclude a foreground owner as well as the native service.
		lock, err := state.Open(filepath.Join(i.dir, "state"))
		if err == nil {
			if installed {
				err = i.manager.remove(ctx)
			}
		}
		if err != nil {
			if lock != nil {
				err = errors.Join(err, lock.Close())
			}
			if running {
				restore, cancel := context.WithTimeout(context.Background(), 45*time.Second)
				defer cancel()
				err = errors.Join(err, i.manager.start(restore))
			}
			return err
		}
		if err = os.Remove(target); err == nil {
			err = os.Remove(filepath.Join(i.dir, ownership))
		}
		return errors.Join(err, lock.Close())
	}

	pending := &trial{Candidate: digest, Installed: installed, Running: running}
	if exists {
		backup, hash, err := i.stage(target)
		if err != nil {
			return err
		}
		if hash != old.Digest {
			return errors.Join(errors.New("probe changed during staging"), os.Remove(backup))
		}
		pending.Backup = filepath.Base(backup)
	} else {
		old.Digest = ""
	}
	old.Trial = pending
	if err := store.Write(ownership, old); err != nil {
		return err
	}
	defer func() {
		if result != nil && old.Trial != nil {
			recoverCtx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
			defer cancel()
			if err := i.rollback(recoverCtx, store, old); err != nil {
				result = errors.Join(result, fmt.Errorf("restore previous probe: %w", err))
			}
		}
	}()
	if installed {
		if err = i.manager.stop(ctx); err != nil {
			return fmt.Errorf("stop probe: %w", err)
		}
	}
	if err = register(ctx, cfg, opt); err != nil {
		return err
	}
	// Both files are in the private installation directory. Never move the old
	// image out of the boot path before its replacement is ready.
	if err = os.Rename(staged, target); err != nil {
		return err
	}
	if !installed {
		if err = i.manager.create(ctx); err != nil {
			return err
		}
	}
	if err = i.manager.start(ctx); err != nil {
		return fmt.Errorf("start probe: %w", err)
	}
	if err := store.Write(ownership, record{Digest: digest, EventSource: old.EventSource}); err != nil {
		return err
	}
	// The successful activation has committed. Do not roll it back if
	// removing the old image now fails.
	old.Trial = nil
	if pending.Backup != "" {
		if err := os.Remove(filepath.Join(i.dir, pending.Backup)); err != nil {
			return fmt.Errorf("probe started, backup cleanup: %w", err)
		}
	}
	return nil
}

var validDigest = regexp.MustCompile("^[0-9a-f]{64}$")
var validSource = regexp.MustCompile("^[0-9a-f]{32}$")
var validBackup = regexp.MustCompile(`^\.agent-[0-9]+$`)

// Restore only a known trial or committed image. Never roll back identity,
// telemetry or settings, even if registration succeeded just before a crash.
func (i installation) rollback(ctx context.Context, store *state.Store, old record) error {
	tr := old.Trial
	if !validDigest.MatchString(tr.Candidate) || tr.Running && !tr.Installed ||
		old.Digest == "" && (tr.Installed || tr.Backup != "") ||
		old.Digest != "" && (!validDigest.MatchString(old.Digest) || !validBackup.MatchString(tr.Backup)) {
		return errors.New("invalid activation record")
	}
	target := filepath.Join(i.dir, i.exe)
	current, err := digestFile(target, io.Discard)
	if err != nil && (!errors.Is(err, os.ErrNotExist) || old.Digest != "") {
		return err
	}
	if current != tr.Candidate && current != old.Digest {
		return errors.New("unexpected binary during recovery")
	}
	backup := filepath.Join(i.dir, tr.Backup)
	hasBackup := false
	if old.Digest != "" {
		hash, err := digestFile(backup, io.Discard)
		if err == nil && hash == old.Digest {
			hasBackup = true
		} else if !errors.Is(err, os.ErrNotExist) || current != old.Digest {
			return errors.New("missing or changed rollback image")
		}
	}
	installed, running, err := i.manager.inspect(ctx)
	if err != nil {
		return err
	}
	if tr.Installed && !installed {
		return errors.New("previous service missing")
	}
	if events, ok := i.manager.(eventService); ok && !installed && old.EventSource != "" {
		if err := events.removeOrphanSource(); err != nil {
			return err
		}
	}
	if installed && (!tr.Installed || current != old.Digest || !tr.Running) {
		if err := i.manager.stop(ctx); err != nil {
			return err
		}
		running = false
		if !tr.Installed {
			if err := i.manager.remove(ctx); err != nil {
				return err
			}
		}
	}
	if current != old.Digest {
		if old.Digest == "" {
			err = os.Remove(target)
		} else {
			err = os.Rename(backup, target)
			hasBackup = false
		}
		if err != nil {
			return err
		}
	}
	if tr.Running && !running {
		if err := i.manager.start(ctx); err != nil {
			return err
		}
	}
	if hasBackup {
		if err := os.Remove(backup); err != nil {
			return err
		}
	}
	if old.Digest == "" {
		return os.Remove(filepath.Join(i.dir, ownership))
	}
	old.Trial = nil
	return store.Write(ownership, old)
}
