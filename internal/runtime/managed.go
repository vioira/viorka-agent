package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	goruntime "runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/vioira/viorka-agent/internal/config"
	"github.com/vioira/viorka-agent/internal/platform"
	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

const managedRoot = "/var/lib/viorka-engines"
const unitRoot = "/etc/systemd/system"
const unitMarker = "# Managed exclusively by Viorka Agent\n"

type managedState struct {
	EngineID      string                      `json:"engine_id"`
	Command       v1.EngineCommand            `json:"command"`
	Installed     bool                        `json:"installed"`
	SessionLimits *config.EngineSessionLimits `json:"session_limits,omitempty"`
}
type Managed struct {
	counterBoot    sync.Once
	meterStatus    atomic.Pointer[string]
	listenerCache  serviceListenerCache
	engineProfile  string
	sessionLimits  *config.EngineSessionLimits
	logger         *slog.Logger
	supported      func() bool
	detectExternal func(string) bool
	root, units    string
	hostRoot       string
	openrc         bool
	container      bool
	runlevels      string
	run            func(context.Context, string, ...string) error
	checkVersion   func(context.Context, string, v1.EngineCommand) error
	readSupervisor func(context.Context, io.Writer, string, ...string) error
	download       func(context.Context, v1.EngineRelease, string, string) (string, error)
	dropUserMeter  func(context.Context) error
}

func NewManaged(loggers ...*slog.Logger) *Managed {
	m := &Managed{checkVersion: checkBinaryVersion, hostRoot: "/", root: managedRoot, units: unitRoot, run: runControlled, readSupervisor: runControlledOutput, supported: Supported, dropUserMeter: dropSingboxMeter}
	manager := serviceManager("/")
	m.openrc = manager == "openrc"
	m.container = manager == "container"
	if m.container {
		m.units = m.root
	}
	if m.openrc {
		m.units = "/etc/init.d"
		m.runlevels = "/etc/runlevels"
	}
	m.logger = slog.New(slog.DiscardHandler)
	if len(loggers) > 0 && loggers[0] != nil {
		m.logger = loggers[0]
	}
	m.run = m.runLogged
	m.download = func(ctx context.Context, release v1.EngineRelease, dir string, proxy string) (string, error) {
		return downloadLogged(ctx, release, dir, proxy, m.logger)
	}
	m.detectExternal = m.external
	return m
}

func (m *Managed) WithEngineProfile(name string) *Managed {
	m.engineProfile = name
	return m
}

func (m *Managed) WithSessionLimits(limits *config.EngineSessionLimits) *Managed {
	m.sessionLimits = limits
	return m
}
func Supported() bool {
	if goruntime.GOOS != "linux" || os.Geteuid() != 0 || platform.ProbeOnly() {
		return false
	}
	return serviceManager("/") != ""
}
func runControlled(ctx context.Context, path string, args ...string) error {
	return runControlledOutput(ctx, io.Discard, path, args...)
}

func runControlledOutput(ctx context.Context, output io.Writer, path string, args ...string) error {
	timeout, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	c := exec.CommandContext(timeout, path, args...)
	c.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C", "HOME=/"}
	c.Stdout = output
	c.Stderr = output
	return c.Run()
}
func systemctl() string {
	if _, err := os.Stat("/usr/bin/systemctl"); err == nil {
		return "/usr/bin/systemctl"
	}
	return "/bin/systemctl"
}
func (m *Managed) ctl(ctx context.Context, name, operation string) error {
	stage := operation
	if operation == "restart" {
		stage = "start"
	}
	if operation == "daemon-reload" {
		stage = "install_service"
	}
	if operation != "is-active" {
		if err := checkpoint(ctx, stage); err != nil {
			return err
		}
	}
	if m.container {
		return m.containerCtl(ctx, name, operation)
	}
	if m.openrc {
		return m.openrcCtl(ctx, name, operation)
	}
	if operation == "daemon-reload" {
		return m.run(ctx, systemctl(), operation)
	}
	return m.run(ctx, systemctl(), operation, "viorka-engine-"+name+".service")
}
func privateDirectory(path string) error {
	if err := os.MkdirAll(path, 0700); err != nil {
		return err
	}
	return checkPrivateDirectory(path)
}

func checkPrivateDirectory(path string) error {
	i, err := os.Lstat(path)
	if err != nil {
		return err
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || resolved != path {
		return errors.New("unsafe engine directory")
	}
	if !i.IsDir() || i.Mode().Perm()&0077 != 0 {
		return errors.New("engine directory must be private")
	}
	return nil
}
func atomicEngineFile(path string, data []byte, mode os.FileMode) error {
	return atomicEngineWrite(path, mode, func(f *os.File) error { _, err := f.Write(data); return err })
}
func atomicEngineWrite(path string, mode os.FileMode, write func(*os.File) error) error {
	if i, err := os.Lstat(path); err == nil && !i.Mode().IsRegular() {
		return errors.New("unsafe managed file")
	} else if err != nil && !os.IsNotExist(err) {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".pending-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if err = f.Chmod(mode); err != nil {
		return err
	}
	if err = write(f); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	d, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
func readPrivate(path string, v any) error {
	i, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !i.Mode().IsRegular() || i.Mode().Perm()&0077 != 0 || i.Size() > 1<<20 {
		return errors.New("unsafe state")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}
func (m *Managed) state(name string) (managedState, error) {
	var s managedState
	err := readPrivate(filepath.Join(m.root, name, "state.json"), &s)
	if err == nil {
		err = validateSessionLimits(s.Command, s.SessionLimits)
	}
	return s, err
}
func (m *Managed) save(ctx context.Context, name string, s managedState) error {
	if err := checkpoint(ctx, "persist_state"); err != nil {
		return err
	}
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	m.logger.Debug("Engine state persist", "installed", s.Installed, "observed_revision", s.Command.Revision)
	err = atomicEngineFile(filepath.Join(m.root, name, "state.json"), b, 0600)
	if err != nil {
		m.logger.Error("Engine state persist failed", "error", err)
		return err
	}
	if m.root == managedRoot {
		if err := m.reconcileServiceCounters(ctx); err != nil {
			m.logger.Debug("Service byte counter reconciliation unavailable", "error", err)
		}
	}
	return nil
}
func (m *Managed) external(name string) bool {
	for _, dir := range []string{"/usr/bin", "/usr/local/bin", "/bin", "/opt"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			return true
		}
	}
	if _, err := os.Lstat(filepath.Join("/etc/init.d", name)); err == nil {
		return true
	}
	for _, unit := range []string{name + ".service", name + "@.service"} {
		for _, dir := range []string{"/etc/systemd/system", "/usr/lib/systemd/system", "/lib/systemd/system"} {
			if _, err := os.Lstat(filepath.Join(dir, unit)); err == nil {
				return true
			}
		}
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return true
	}
	for _, entry := range entries {
		if _, err := strconv.Atoi(entry.Name()); err != nil {
			continue
		}
		b, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "comm"))
		if err == nil && strings.TrimSpace(string(b)) == name {
			return true
		}
	}
	return false
}
func (m *Managed) unit(name, dir string) []byte {
	return m.managedUnit(name, dir, false)
}
func engineCommand(name, dir string, wrapped bool) (string, []string) {
	binary := filepath.Join(dir, name)
	switch name {
	case "sing-box":
		if wrapped {
			return filepath.Join(dir, singboxBootstrap), []string{"singbox-start"}
		}
		return binary, []string{"run", "-C", filepath.Join(dir, "conf.d")}
	case "realm":
		return binary, []string{"-c", filepath.Join(dir, "config.toml")}
	default:
		return binary, []string{"run", "-c", filepath.Join(dir, "config.json")}
	}
}
func (m *Managed) managedUnit(name, dir string, singboxBootstrapEnabled bool) []byte {
	binary, argv := engineCommand(name, dir, singboxBootstrapEnabled)
	args := strings.Join(argv, " ")
	if m.container {
		return []byte(unitMarker + "container " + binary + " " + args + "\n")
	}
	var preStart string
	if (name == "sing-box" || name == "xray") && hasHoppingHook(dir) {
		hook := filepath.Join(dir, hoppingHelper) + " hy2-hopping " + name
		if m.openrc {
			preStart = "start_pre() { " + hook + "; }\n"
		} else {
			preStart = "ExecStartPre=" + hook + "\n"
		}
	}
	if name == "realm" {
		helper := filepath.Join(dir, "restore-admission")
		if m.openrc {
			preStart = "start_pre() { " + helper + " realm-admission; }\n"
		} else {
			preStart = "ExecStartPre=" + helper + " realm-admission\n"
		}
	}
	if m.openrc {
		return []byte(openrcHeader + preStart + "description=\"Viorka managed " + name + "\"\nsupervisor=supervise-daemon\ncommand=" + binary + "\ncommand_args=\"" + args + "\"\npidfile=/run/viorka-engine-" + name + ".pid\numask=0077\nrespawn_delay=10\nrespawn_max=3\nrespawn_period=120\nretry=\"TERM/10/KILL/5\"\noutput_log=/dev/null\nerror_log=/dev/null\ndepend() {\n    use net\n}\n")
	}
	return []byte(unitMarker + "[Unit]\nDescription=Viorka managed " + name + "\nAfter=network-online.target\nWants=network-online.target\nStartLimitIntervalSec=120\nStartLimitBurst=3\n[Service]\nType=simple\n" + preStart + "ExecStart=" + binary + " " + args + "\nRestart=on-failure\nRestartSec=10\nTimeoutStopSec=15\nUMask=0077\nNoNewPrivileges=true\nLimitNOFILE=65536\nStandardOutput=null\nStandardError=null\n[Install]\nWantedBy=multi-user.target\n")
}
func (m *Managed) Execute(ctx context.Context, id, operation string, c v1.EngineCommand) (v1.EngineResult, error) {
	r := v1.EngineResult{Name: c.Name, Version: c.Version, Revision: c.Revision, Status: "unknown"}
	fail := func(code string) (v1.EngineResult, error) {
		m.logger.Error("Engine operation failed", "error_code", code, "status", r.Status)
		r.ErrorCode = code
		return r, nil
	}
	if c.Validate(operation) != nil || !m.supported() {
		return fail("engine_unsupported")
	}
	if operation == "engine.apply" && !c.RelayAdmissionOnly {
		if err := validateSessionLimits(c, m.sessionLimits); err != nil {
			reportFailure(ctx, err)
			return fail("engine_unsupported")
		}
	}
	if m.engineProfile != "" {
		if c.Name != m.engineProfile && operation != v1.EngineRecoverOperation && operation != "engine.stop" && operation != "engine.uninstall" {
			return fail("engine_unsupported")
		}
		if operation == "engine.apply" && !engineProfileFits(c) {
			reportFailure(ctx, errEngineProfileBudget)
			return fail("engine_invalid_config")
		}
		if operation == "engine.start" || operation == "engine.apply" && c.RunIntent == "running" && !c.RelayAdmissionOnly {
			if code, err := m.checkSingleRunningEngine(ctx, c.Name); err != nil {
				reportFailure(ctx, err)
				return fail(code)
			}
		}
	}
	if c.Name == "sing-box" {
		unlock, err := lockSingboxLifecycle(ctx)
		if err != nil {
			return fail("deadline_exceeded")
		}
		defer unlock()
	}
	if operation == v1.EngineRecoverOperation {
		if err := checkpoint(ctx, "inspect"); err != nil {
			return fail("engine_io_failed")
		}
		snapshot, code := m.recoverySnapshot(ctx, c.Name)
		if code != "" {
			return fail(code)
		}
		if snapshot == nil {
			return fail("engine_config_unavailable")
		}
		r.Status, r.Version, r.Recovery = snapshot.Status, snapshot.Command.Version, snapshot
		return r, nil
	}
	if operation == "engine.inspect" {
		if err := checkpoint(ctx, "inspect"); err != nil {
			return fail("engine_io_failed")
		}
	}
	dir := filepath.Join(m.root, c.Name)
	prepareDir := privateDirectory
	if operation == "engine.inspect" {
		prepareDir = checkPrivateDirectory
	}
	missing := false
	for _, path := range []string{m.root, dir} {
		if err := prepareDir(path); err != nil {
			if operation == "engine.inspect" && os.IsNotExist(err) {
				missing = true
				break
			}
			reportFailure(ctx, err)
			return fail("engine_io_failed")
		}
	}
	if m.container && !missing {
		if err := checkContainerDirectory(dir); err != nil {
			reportFailure(ctx, err)
			return fail("engine_external")
		}
	}
	if err := m.checkOtherService(c.Name); err != nil {
		return fail("engine_external")
	}
	old, err := m.state(c.Name)
	if err != nil && !os.IsNotExist(err) {
		reportFailure(ctx, err)
		return fail("engine_io_failed")
	}
	if old.EngineID != "" && old.EngineID != id {
		return fail("engine_external")
	}
	if old.Installed {
		if old.Command.Name != c.Name {
			return fail("engine_config_unavailable")
		}
		if !v1.EngineVersionSupported(c.Name, old.Command.Version) {
			return fail("engine_unsupported")
		}
		if operation == "engine.start" || operation == "engine.upgrade" {
			if err := checkMasqueradeOrigins(ctx, old.Command); err != nil {
				return fail(err.Error())
			}
		}
		if operation == "engine.inspect" {
			c.Version, r.Version = old.Command.Version, old.Command.Version
		} else if operation != "engine.upgrade" && operation != "engine.install" && c.Version != old.Command.Version {
			return fail("engine_result_unknown")
		}
		if operation == "engine.stop" {
			// A failed or transitioning service can still require an explicit
			// stop. Check ownership first and confirm inactivity afterwards.
			if !m.openrc && !m.container {
				if err := m.checkLocalSystemdUnit(ctx, c.Name, false); err != nil {
					reportFailure(ctx, err)
					return fail("engine_result_unknown")
				}
			}
		} else {
			status, code := m.recoveryStatus(ctx, c.Name)
			if code != "" {
				return fail(code)
			}
			r.Status = status
		}
	} else {
		r.Status = "not_installed"
	}
	if c.Name == "sing-box" && operation == "engine.apply" && old.Installed {
		if err := guardSingboxAdmission(dir, old.Command, c); err != nil {
			return fail("engine_admission_mismatch")
		}
	}
	// Resolving a pending base switch can change the selected generation and
	// restart or stop the service. Only an apply may perform this repair.
	if c.Name == "sing-box" && old.Installed && operation == "engine.apply" && singboxUserJournalExists(dir) {
		journal, err := loadSingboxUserJournal(dir, id)
		if err != nil {
			return fail("engine_config_unavailable")
		}
		if journal.Pending != nil && journal.Pending.BatchID == "" {
			unit, err := os.ReadFile(m.unitPath("sing-box"))
			if err != nil || !m.singboxUnitOwned(dir, unit) {
				return fail("engine_external")
			}
			pending := journal.Pending
			_, running, err := m.reconcileSingboxSwitch(ctx, dir, &journal, r.Status == "running")
			if err != nil {
				return fail("engine_result_unknown")
			}
			old, err = m.state(c.Name)
			if err != nil {
				return fail("engine_io_failed")
			}
			r.Status = "stopped"
			if running {
				r.Status = "running"
			}
			// An interrupted switch can leave the other generation's port
			// policy on disk. Restore the proven selection before acknowledging it.
			if pending.Candidate.Command.UsesHopping() || pending.Rollback.Command.UsesHopping() {
				listeners, err := hoppingListeners(old.Command)
				if err != nil || checkHoppingSockets(ctx, m.hostRoot, listeners) != nil ||
					m.saveHopping(ctx, dir, id, c.Name, listeners) != nil || m.verifyHopping(ctx, dir, old) != nil {
					return fail("engine_result_unknown")
				}
			}
			if old.Command.Revision == c.Revision && singboxDigest(old.Command) == singboxDigest(c) {
				return r, nil
			}
		}
	}
	if operation != v1.EngineUserOperation && operation != v1.EngineUserListOperation && operation != v1.EngineSingboxUserOperation && operation != v1.EngineSingboxAdmissionOperation && old.Command.Revision >= c.Revision && !c.RecoveryCheck {
		return fail("engine_result_unknown")
	}
	unitPath := m.unitPath(c.Name)
	if unit, err := os.ReadFile(unitPath); c.Name == "sing-box" && old.Installed {
		if err != nil || !bytes.Equal(unit, m.unit(c.Name, dir)) && !m.singboxUnitOwned(dir, unit) {
			return fail("engine_external")
		}
	} else if err == nil && !m.ownsUnit(unit) {
		return fail("engine_external")
	}
	if operation == v1.EngineSingboxAdmissionOperation {
		if !old.Installed || old.EngineID != id || old.Command.Revision != c.Revision || old.Command.Version != c.Version || old.Command.RunIntent != c.RunIntent {
			return fail("engine_admission_mismatch")
		}
		if err := m.executeSingboxAdmission(ctx, dir, old, c.SingboxAdmission, &r); err != nil {
			if errors.Is(err, errAdmissionDrift) {
				return fail("engine_admission_mismatch")
			}
			m.logger.Warn("Failed to verify sing-box quota protection", "error", err)
			return fail("engine_admission_unavailable")
		}
		return r, nil
	}
	if operation == v1.EngineSingboxUserOperation {
		return m.executeSingboxBatch(ctx, dir, old, c, r), nil
	}
	if operation == v1.EngineUserOperation || operation == v1.EngineUserListOperation {
		if !old.Installed || old.Command.Revision != c.Revision || old.Command.Version != c.Version || old.EngineID != id {
			return fail("engine_result_unknown")
		}
		unit, err := os.ReadFile(unitPath)
		if err != nil || !bytes.Equal(unit, m.unit(c.Name, dir)) {
			return fail("engine_external")
		}
		status, code := m.recoveryStatus(ctx, c.Name)
		if code != "" {
			return fail(code)
		}
		r.Status = status
		if operation == v1.EngineUserListOperation {
			page, code := m.listUsers(ctx, dir, old, *c.UserList, status == "running")
			if code != "" {
				return fail(code)
			}
			r.UserPage = page
			return r, nil
		}
		state, code := m.changeUser(ctx, dir, old, c.UserChange, status == "running")
		if code != "" {
			return fail(code)
		}
		r.UserState = state
		return r, nil
	}
	if c.RelayAdmissionOnly {
		return m.admissionOnly(ctx, dir, id, c, old, r), nil
	}
	if operation == "engine.install" {
		if old.Installed || m.detectExternal(c.Name) {
			return fail("engine_external")
		}
		if c.SingboxMetering && probeSingboxMeter(ctx) != nil {
			return fail("engine_dependency_missing")
		}
		binary, err := m.downloadRelease(ctx, c, dir)
		if err != nil {
			return fail(err.Error())
		}
		defer os.Remove(binary)
		if code := m.verifyBinary(ctx, binary, c); code != "" {
			return fail(code)
		}
		if err := checkpoint(ctx, "install_binary"); err != nil {
			return fail("engine_io_failed")
		}
		m.logger.Debug("Engine binary install", "storage", "disk")
		if err = publishEngineBinary(filepath.Join(dir, c.Name), binary); err != nil {
			m.logger.Error("Engine binary install failed", "error", err)
			reportFailure(ctx, err)
			return fail("engine_io_failed")
		}
		if err := checkpoint(ctx, "install_service"); err != nil {
			return fail("engine_io_failed")
		}
		if c.Name == "realm" {
			path, e := os.Executable()
			if e != nil || copyEngineBinary(ctx, filepath.Join(dir, "restore-admission"), path) != nil {
				return fail("engine_io_failed")
			}
		}
		if c.SingboxMetering && m.installSingboxBootstrap(ctx, dir) != nil {
			return fail("engine_io_failed")
		}
		m.logger.Debug("Engine service install", "openrc", m.openrc)
		if err = atomicEngineFile(unitPath, m.managedUnit(c.Name, dir, c.SingboxMetering), m.unitMode()); err != nil {
			m.logger.Error("Engine service install failed", "error", err)
			reportFailure(ctx, err)
			return fail("engine_io_failed")
		}
		if err = m.ctl(ctx, c.Name, "daemon-reload"); err != nil {
			reportFailure(ctx, err)
			return fail("engine_io_failed")
		}
		c.ReleaseSHA256 = ""
		c.ReleaseProxy = ""
		if err = m.save(ctx, c.Name, managedState{EngineID: id, Command: c, Installed: true}); err != nil {
			reportFailure(ctx, err)
			return fail("engine_io_failed")
		}
		r.Status = "installed"
		return r, nil
	}
	if !old.Installed {
		if operation == "engine.inspect" {
			if c.RecoveryCheck {
				if m.detectExternal(c.Name) {
					return fail("engine_external")
				}
				r.RecoveryRevision = &old.Command.Revision
				return r, nil
			}
			if c.IncludeConfig || c.RelayProbe != nil {
				return fail("engine_config_unavailable")
			}
			return r, nil
		}
		return fail("engine_unsupported")
	}
	managedSingbox, err := m.installedSingboxJournal(dir, id, old.Command)
	if err != nil {
		return fail("engine_config_unavailable")
	}
	if managedSingbox != nil {
		if managedSingbox.Pending != nil {
			// Stopping is safe when a transition has no verifiable outcome.
			// Preserve the original revision fence for batch reconciliation.
			if operation == "engine.stop" {
				if code := m.stopAndConfirm(ctx, c.Name); code != "" {
					return fail(code)
				}
				r.Status = "stopped"
			}
			return fail("engine_result_unknown")
		}
		if operation == "engine.uninstall" && (len(managedSingbox.Current.grants()) != 0 || len(managedSingbox.Tails) != 0) {
			return fail("engine_invalid_config")
		}
	}
	if c.IncludeConfig && old.Command.UsesSharedUsers() {
		reportReason(ctx, "运行配置包含个人凭据，无法导出。可核对引擎状态。", nil)
		return fail("engine_config_unavailable")
	}
	if operation == "engine.upgrade" {
		r = m.upgrade(ctx, dir, old, c, r, managedSingbox)
		if r.ErrorCode != "" {
			return fail(r.ErrorCode)
		}
		return r, nil
	}
	if operation == "engine.uninstall" {
		if m.ctl(ctx, c.Name, "stop") != nil || m.ctl(ctx, c.Name, "disable") != nil {
			reportFailure(ctx, err)
			return fail("engine_io_failed")
		}
		if err := m.clearHopping(ctx, dir, old); err != nil {
			return fail("engine_result_unknown")
		}
		if managedSingbox != nil {
			if m.dropUserMeter(ctx) != nil {
				return fail("engine_result_unknown")
			}
			previous := managedSingbox.Current.Generation
			managedSingbox.Current, managedSingbox.Last = singboxUserConfig{Users: managedSingbox.Current.Users}, nil
			if managedSingbox.save(ctx, dir) != nil || selectSingboxLink(dir, "") != nil {
				return fail("engine_io_failed")
			}
			if previous != "" && os.RemoveAll(filepath.Join(dir, previous)) != nil {
				return fail("engine_io_failed")
			}
		}
		if c.Name == "sing-box" {
			if err := removeSingboxAdmission(ctx, dir, id); err != nil {
				return fail("engine_result_unknown")
			}
		}
		if c.Name == "realm" && (admissionPolicyExists(dir) || hasRelayFlowLimits(old.SessionLimits)) {
			if err := setRelayAdmission(ctx, v1.EngineCommand{}, false, nil); err != nil {
				return fail("engine_result_unknown")
			}
			if err := os.Remove(filepath.Join(dir, "admission.json")); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fail("engine_io_failed")
			}
		}
		if err = os.Remove(unitPath); err != nil {
			reportFailure(ctx, err)
			return fail("engine_io_failed")
		}
		if m.ctl(ctx, c.Name, "daemon-reload") != nil {
			reportFailure(ctx, err)
			return fail("engine_io_failed")
		}
		if c.Name != "realm" {
			for _, file := range []string{hoppingFile, hoppingHelper} {
				if err = os.Remove(filepath.Join(dir, file)); err != nil && !os.IsNotExist(err) {
					return fail("engine_io_failed")
				}
			}
		}
		if err = os.Remove(filepath.Join(dir, c.Name)); err != nil {
			reportFailure(ctx, err)
			return fail("engine_io_failed")
		}
		if err = m.save(ctx, c.Name, managedState{EngineID: id, Command: c, Installed: false}); err != nil {
			reportFailure(ctx, err)
			return fail("engine_io_failed")
		}
		r.Status = "not_installed"
		return r, nil
	}
	if operation == "engine.apply" || operation == "engine.start" || operation == "engine.inspect" {
		if code := m.verifyBinary(ctx, filepath.Join(dir, c.Name), c); code != "" {
			return fail(code)
		}
	}
	if operation == "engine.inspect" {
		if err := checkpoint(ctx, "inspect"); err != nil {
			return fail("engine_io_failed")
		}
		if c.Name == "realm" && (admissionPolicyExists(dir) || relayBlocked(old.Command) || hasRelayFlowLimits(old.SessionLimits)) && setRelayAdmission(ctx, old.Command, true, old.SessionLimits) != nil {
			return fail("engine_result_unknown")
		}
		if err := m.verifyHopping(ctx, dir, old); err != nil {
			return fail("engine_result_unknown")
		}
		_, configErr := os.Lstat(activeConfig(dir, c.Name))
		if requiresConfig(old.Command) || c.Name == "sing-box" && !os.IsNotExist(configErr) {
			if c.Name == "sing-box" {
				var err error
				if managedSingbox != nil {
					err = m.verifySingboxSelection(ctx, dir, managedSingbox.Current, r.Status == "running")
				} else {
					err = inspectSingbox(dir, old.Command)
				}
				if err != nil {
					switch {
					case errors.Is(err, errSingboxConfigMismatch):
						reportReason(ctx, "sing-box 配置文件与最后应用的配置不一致", nil)
					case errors.Is(err, os.ErrNotExist):
						reportReason(ctx, "sing-box 配置文件或链接目标缺失", nil)
					default:
						reportReason(ctx, "无法核对 sing-box 配置，请检查配置链接和文件权限", nil)
					}
					return fail("engine_config_unavailable")
				}
			} else {
				expected, err := m.renderManaged(dir, old.Command, old.SessionLimits)
				if err != nil {
					reportReason(ctx, "无法根据节点保存的状态重建已应用配置", nil)
					return fail("engine_config_unavailable")
				}
				actual, err := os.ReadFile(filepath.Join(dir, configName(c.Name)))
				if err != nil {
					reportFailure(ctx, err)
					return fail("engine_config_unavailable")
				}
				if !bytes.Equal(expected, actual) {
					reportReason(ctx, "节点配置文件与最后应用的配置不一致", nil)
					return fail("engine_config_unavailable")
				}
			}
			if c.RelayProbe == nil && managedSingbox == nil && r.Status == "running" && m.healthyWithSessionLimits(ctx, old.Command, old.SessionLimits) != nil {
				r.Status = "degraded"
				return fail("engine_result_unknown")
			}
		}
		if p := c.RelayProbe; p != nil {
			if r.Status != "running" || old.Command.Revision != p.AppliedRevision {
				return fail("engine_result_unknown")
			}
			for _, service := range old.Command.Services {
				if service.ID == p.RuleID && service.Enabled && service.Protocol != "udp" {
					r.RelayProbe = probeManagedRelay(ctx, p, service)
					return r, nil
				}
			}
			return fail("engine_result_unknown")
		}
		if c.RecoveryCheck {
			// Recovery is a read-only observation. The request revision belongs to
			// the restored Panel and may legitimately be behind the local state.
			// Verify the active managed files before returning the current command.
			unit, err := os.ReadFile(unitPath)
			if err != nil || !m.ownsUnit(unit) {
				return fail("engine_config_unavailable")
			}
			// A newly installed, stopped engine has no active configuration yet.
			// Only report that empty state if neither supported configuration path
			// exists; an unexpected file is never silently treated as empty.
			empty := !requiresConfig(old.Command) && r.Status == "stopped"
			if empty {
				for _, path := range []string{filepath.Join(dir, configName(c.Name)), filepath.Join(dir, "conf.d")} {
					if _, err = os.Lstat(path); !os.IsNotExist(err) {
						empty = false
						break
					}
				}
			}
			if !empty && !old.Command.UsesSharedUsers() {
				if _, err = m.readEngineConfiguration(dir, old.Command, old.SessionLimits); err != nil {
					return fail("engine_config_unavailable")
				}
			}
			current := old.Command
			r.Recovery = &v1.EngineRecovery{EngineID: id, Command: &current, Status: r.Status}
			if v1.ValidateRecoveryObservation(id, r.Recovery) != nil {
				r.Recovery = nil
				return fail("engine_config_unavailable")
			}
			r.RecoveryRevision = &old.Command.Revision
		}
		if c.IncludeConfig {
			config, err := m.readEngineConfiguration(dir, old.Command, old.SessionLimits)
			if err != nil {
				return fail("engine_config_unavailable")
			}
			r.Configuration = config
		}
		if c.InspectInstalledRevision(operation) {
			r.InstalledRevision = &old.Command.Revision
		}
		return r, nil
	}
	if operation == "engine.apply" {
		if c.Name == "sing-box" && (c.SingboxMetering || old.Command.SingboxMetering || managedSingbox != nil) {
			return m.applySingboxSharedBase(ctx, dir, old, c, r), nil
		}
		return m.apply(ctx, id, c, old, r)
	}
	current := old.Command
	current.Revision = c.Revision
	current.RunIntent = c.RunIntent
	if operation == "engine.stop" {
		if code := m.stopAndConfirm(ctx, c.Name); code != "" {
			return fail(code)
		}
		r.Status = "stopped"
		if err := m.clearHopping(ctx, dir, old); err != nil {
			return fail("engine_result_unknown")
		}
		if c.Name == "realm" && (admissionPolicyExists(dir) || hasRelayFlowLimits(old.SessionLimits)) && m.saveAdmission(ctx, dir, id, current, old.SessionLimits) != nil {
			return fail("engine_result_unknown")
		}
	} else if operation == "engine.start" {
		if m.engineProfile != "" && !engineProfileFits(current) {
			reportFailure(ctx, errEngineProfileBudget)
			return fail("engine_invalid_config")
		}
		if enabled(current) == 0 {
			reportReason(ctx, "没有可启动的入口，请检查服务开关、流量限额和计量健康", nil)
			return fail("engine_invalid_config")
		}
		if current.SingboxMetering && managedSingbox == nil {
			return fail("engine_config_unavailable")
		}
		if m.engineProfile != "" {
			if c.Name != "sing-box" {
				unit, err := readManagedUnit(unitPath)
				if err != nil || !m.localUninstallUnitMatches(c.Name, dir, unit) {
					return fail("engine_external")
				}
			}
			if err := m.checkStartProfile(dir, old, managedSingbox); err != nil {
				reportFailure(ctx, err)
				if errors.Is(err, errEngineProfileBudget) {
					return fail("engine_invalid_config")
				}
				return fail("engine_config_unavailable")
			}
		}
		if c.Name == "realm" && (admissionPolicyExists(dir) || hasRelayFlowLimits(old.SessionLimits)) && m.saveAdmission(ctx, dir, id, current, old.SessionLimits) != nil {
			return fail("engine_result_unknown")
		}
		health := func() error { return m.healthyWithSessionLimits(ctx, current, old.SessionLimits) }
		if managedSingbox != nil {
			unit, err := readManagedUnit(m.unitPath("sing-box"))
			if err != nil || !m.singboxUnitOwned(dir, unit) {
				return fail("engine_external")
			}
			if err := m.installSingboxBootstrap(ctx, dir); err != nil {
				return fail("engine_io_failed")
			}
			health = func() error {
				if err := checkpoint(ctx, "health"); err != nil {
					return err
				}
				return m.verifySingboxSelection(ctx, dir, managedSingbox.Current, true)
			}
		}
		undoHop, err := m.stageHopping(ctx, dir, id, current, old.Command)
		if err != nil {
			if !rollbackHopping(ctx, undoHop) {
				return fail("engine_rollback_failed")
			}
			return fail(hoppingFailure(ctx, err))
		}
		err = m.ctl(ctx, c.Name, "enable")
		if err == nil {
			err = m.ctl(ctx, c.Name, "start")
		}
		if err == nil {
			err = health()
		}
		if err != nil {
			reportUnrecordedFailure(ctx, err)
			recovery, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			restored := rollbackHopping(recovery, undoHop)
			stopErr := errors.Join(m.ctl(recovery, c.Name, "disable"), m.ctl(recovery, c.Name, "stop"))
			if !restored || stopErr != nil {
				r.Status = "degraded"
				return fail("engine_rollback_failed")
			}
			r.Status = "stopped"
			return fail("engine_start_failed")
		}
		r.Status = "running"
	}
	if err = m.save(ctx, c.Name, managedState{EngineID: id, Command: current, Installed: true, SessionLimits: old.SessionLimits}); err != nil {
		reportFailure(ctx, err)
		return fail("engine_io_failed")
	}
	return r, nil
}

func (m *Managed) stopAndConfirm(ctx context.Context, name string) string {
	if err := errors.Join(m.ctl(ctx, name, "disable"), m.ctl(ctx, name, "stop")); err != nil {
		reportFailure(ctx, err)
		return "engine_io_failed"
	}
	if status, code := m.recoveryStatus(ctx, name); code != "" || status != "stopped" {
		return "engine_result_unknown"
	}
	return ""
}

// An engine can be configured before its first service is added.
func requiresConfig(c v1.EngineCommand) bool {
	return len(c.Services) != 0 || c.Routing != nil || c.OutboundIpMode != ""
}

func enabled(c v1.EngineCommand) int {
	n := 0
	for _, s := range c.Services {
		if s.Enabled {
			n++
		}
	}
	return n
}
func configName(name string) string {
	if name == "realm" {
		return "config.toml"
	}
	return "config.json"
}
func (m *Managed) validate(ctx context.Context, dir string, c v1.EngineCommand, path string, limits *config.EngineSessionLimits) error {
	if err := checkpoint(ctx, "validate"); err != nil {
		return err
	}
	binary := filepath.Join(dir, c.Name)
	switch c.Name {
	case "sing-box":
		if filepath.Base(path) == "conf.d" {
			if _, err := singboxGeneration(dir); err != nil {
				return err
			}
		}
		return m.run(ctx, binary, "check", "-C", path)
	case "xray":
		return m.run(ctx, binary, "run", "-test", "-c", path)
	case "realm":
		// Realm 2.9.6 has no check/test command. Accept only the exact
		// deterministic config rendered from the validated structured command.
		expected, err := m.renderManaged(dir, c, limits)
		if err != nil {
			return err
		}
		actual, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if !bytes.Equal(expected, actual) {
			return errors.New("configuration changed")
		}
		return nil
	}
	return errors.New("unsupported engine")
}
func (m *Managed) healthy(ctx context.Context, c v1.EngineCommand) error {
	return m.healthyWithSessionLimits(ctx, c, nil)
}
func (m *Managed) healthyWithSessionLimits(ctx context.Context, c v1.EngineCommand, limits *config.EngineSessionLimits) error {
	if err := checkpoint(ctx, "health"); err != nil {
		return err
	}
	if c.Name == "sing-box" {
		var err error
		c, err = singboxHealthCommand(filepath.Join(m.root, c.Name), c)
		if err != nil {
			return err
		}
	}
	all := make([]*v1.EngineService, 0, len(c.Services))
	for _, service := range c.Services {
		if service.Enabled {
			all = append(all, service)
		}
	}
	pending := all
	limitedTCP := c.Name == "realm" && limits != nil && limits.TCPFlowsPerListener != 0
	for attempt := 0; attempt < 10; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if m.ctl(ctx, c.Name, "is-active") == nil {
			failed := m.failedEngineListeners(ctx, c.Name, pending, nil, limitedTCP)
			if len(failed) == 0 && len(pending) < len(all) {
				// A listener that passed an earlier round may have gone down.
				failed = m.failedEngineListeners(ctx, c.Name, all, pending, limitedTCP)
			}
			if len(failed) == 0 {
				return ctx.Err()
			}
			pending = failed
		} else {
			// A restarted process invalidates every previously healthy port.
			pending = all
		}
		timer := time.NewTimer(300 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	reportReason(ctx, "引擎进程或监听端口未通过健康检查", nil)
	return errors.New("health failed")
}
func (m *Managed) failedListeners(ctx context.Context, services, checked []*v1.EngineService, limitedTCP bool) []*v1.EngineService {
	return m.failedEngineListeners(ctx, "realm", services, checked, limitedTCP)
}
func (m *Managed) failedEngineListeners(ctx context.Context, name string, services, checked []*v1.EngineService, limitedTCP bool) []*v1.EngineService {
	var failed []*v1.EngineService
	var udpSockets map[netip.AddrPort]bool
	checkedUDP := false
	var blockedTCP map[netip.AddrPort]bool
	checkedTCP := false
	for _, service := range services {
		if slices.Contains(checked, service) {
			continue
		}
		if ctx.Err() != nil {
			return services
		}
		host := localProbeHost(service.ListenHost)
		var err error
		if (service.AdmissionBlocked || limitedTCP) && v1.InboundNetwork(service.Protocol) != "udp" {
			if !checkedTCP {
				blockedTCP, err = managedListenerSockets(ctx, filepath.Join(m.hostRoot, "proc"), m.root, name, "tcp", "0A")
				checkedTCP = true
			}
			ip, _ := netip.ParseAddr(service.ListenHost)
			if err != nil || !blockedTCP[netip.AddrPortFrom(ip, uint16(service.ListenPort))] {
				failed = append(failed, service)
			}
			continue
		}
		if service.Protocol == "udp" || service.AdmissionBlocked && v1.IsQUICInbound(service.Protocol) {
			if !checkedUDP {
				udpSockets, err = managedListenerSockets(ctx, filepath.Join(m.hostRoot, "proc"), m.root, name, "udp", "07")
				checkedUDP = true
				if err != nil {
					m.logger.Debug("Managed UDP listeners unavailable", "error", err)
				}
			}
			ip, err := netip.ParseAddr(service.ListenHost)
			if err != nil || !udpSockets[netip.AddrPortFrom(ip, uint16(service.ListenPort))] {
				failed = append(failed, service)
			}
			continue
		}
		if v1.IsQUICInbound(service.Protocol) {
			err = checkQUIC(ctx, host, service)
		} else {
			dialer := net.Dialer{Timeout: 300 * time.Millisecond}
			var conn net.Conn
			conn, err = dialer.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.FormatUint(service.ListenPort, 10)))
			if err == nil {
				conn.Close()
			}
		}
		if err != nil {
			failed = append(failed, service)
		}
	}
	return failed
}

func (m *Managed) apply(ctx context.Context, id string, c v1.EngineCommand, old managedState, r v1.EngineResult) (v1.EngineResult, error) {
	fail := func(code string) (v1.EngineResult, error) {
		m.logger.Error("Engine operation failed", "error_code", code, "status", r.Status)
		r.ErrorCode = code
		return r, nil
	}
	dir := filepath.Join(m.root, c.Name)
	if err := checkpoint(ctx, "preflight"); err != nil {
		return fail("engine_io_failed")
	}
	if c.SingboxMetering && probeSingboxMeter(ctx) != nil {
		return fail("engine_dependency_missing")
	}
	if err := preflight(ctx, c, old.Command, r.Status == "running"); err != nil {
		return fail(err.Error())
	}
	if c.Name == "realm" && hasRelayFlowLimits(m.sessionLimits) {
		if err := m.refreshRealmAdmissionHelper(ctx, dir); err != nil {
			reportFailure(ctx, err)
			if errors.Is(err, os.ErrPermission) {
				return fail("engine_external")
			}
			return fail("engine_io_failed")
		}
	}
	if err := checkpoint(ctx, "apply_config"); err != nil {
		return fail("engine_io_failed")
	}
	m.logger.Debug("Engine configuration prepare")
	if c.UsesSharedUsers() {
		ledger, err := loadGrants(dir)
		if errors.Is(err, os.ErrNotExist) && !old.Command.UsesSharedUsers() {
			ledger = grantLedger{EngineID: id, Grants: map[string]v1.EngineUserChange{}}
			err = ledger.save(dir)
		}
		if err != nil || ledger.EngineID != id {
			return fail("engine_io_failed")
		}
		if m.engineProfile != "" && ledger.activeCount() > lowResourceSharedUsers {
			reportFailure(ctx, errEngineProfileBudget)
			return fail("engine_invalid_config")
		}
	}
	rollbackConfig, cleanup, code := m.prepareConfig(ctx, dir, c)
	if cleanup != nil {
		defer func() {
			if r.ErrorCode != "engine_rollback_failed" {
				cleanup()
			}
		}()
	}
	if code != "" {
		if code == "engine_rollback_failed" {
			r.Status = "degraded"
		}
		return fail(code)
	}
	var rollbackNetwork func(context.Context) error
	var err error
	if c.Name == "realm" {
		rollbackNetwork, err = m.stageBaseAdmission(ctx, dir, id, c, old)
	} else {
		rollbackNetwork, err = m.stageHopping(ctx, dir, id, c, old.Command)
	}
	if err != nil {
		recoverCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		var gateErr error
		if rollbackNetwork != nil {
			gateErr = rollbackNetwork(recoverCtx)
		}
		if rollbackConfig(recoverCtx) != nil || gateErr != nil {
			return fail("engine_rollback_failed")
		}
		if c.Name != "realm" {
			return fail(hoppingFailure(ctx, err))
		}
		if errors.Is(err, errRelayFlowLimitsUnavailable) {
			reportFailure(ctx, err)
			return fail("engine_dependency_missing")
		}
		return fail("engine_result_unknown")
	}
	running := c.RunIntent == "running" && enabled(c) > 0
	if running {
		err = m.ctl(ctx, c.Name, "enable")
		if err == nil {
			err = m.ctl(ctx, c.Name, "restart")
		}
		if err == nil {
			err = m.healthyWithSessionLimits(ctx, c, m.sessionLimits)
		}
	} else {
		err = m.ctl(ctx, c.Name, "disable")
		if err == nil {
			err = m.ctl(ctx, c.Name, "stop")
		}
	}
	if err == nil && c.Name == "realm" && rollbackNetwork != nil {
		err = setRelayAdmission(ctx, c, false, m.sessionLimits)
	}
	next := managedState{EngineID: id, Command: c, Installed: true, SessionLimits: m.sessionLimits}
	failureCode := "engine_start_failed"
	if err == nil {
		failureCode = "engine_io_failed"
		err = m.save(ctx, c.Name, next)
	}
	if err != nil {
		reportUnrecordedFailure(ctx, err)
		recovery, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		m.logger.Warn("Engine configuration rollback started")
		rollback := checkpoint(recovery, "rollback")
		// A healthy candidate may already be serving traffic when persistence
		// fails. Do not expose its listeners under the previous admission rules.
		stopCandidate := running && failureCode == "engine_io_failed"
		if rollback == nil && stopCandidate {
			if code := m.stopAndConfirm(recovery, c.Name); code != "" {
				rollback = errors.New(code)
			}
		}
		if rollback == nil && rollbackNetwork != nil {
			rollback = rollbackNetwork(recovery)
		}
		if rollback == nil {
			rollback = rollbackConfig(recovery)
		}
		if rollback == nil && failureCode == "engine_io_failed" {
			rollback = m.restoreApplyState(recovery, old, next)
		}
		if rollback == nil {
			_, statErr := os.Lstat(activeConfig(dir, c.Name))
			if r.Status == "running" || requiresConfig(old.Command) || !os.IsNotExist(statErr) {
				rollback = m.verifyBaseConfig(dir, old)
			}
		}
		if rollback == nil && r.Status == "running" {
			rollback = m.ctl(recovery, c.Name, "restart")
			if rollback == nil {
				rollback = m.healthyWithSessionLimits(recovery, old.Command, old.SessionLimits)
			}
		} else if rollback == nil && !stopCandidate {
			rollback = m.ctl(recovery, c.Name, "stop")
		}
		if rollback == nil {
			if old.Command.RunIntent == "running" && enabled(old.Command) > 0 {
				rollback = m.ctl(recovery, c.Name, "enable")
			} else {
				rollback = m.ctl(recovery, c.Name, "disable")
			}
		}
		if rollback == nil {
			if status, code := m.recoveryStatus(recovery, c.Name); code != "" || status != r.Status {
				rollback = errors.New("cannot confirm restored engine service state")
			}
		}
		if rollback != nil {
			reportFailure(recovery, rollback)
			r.Status = "degraded"
			return fail("engine_rollback_failed")
		}
		return fail(failureCode)
	}
	r.Status = "stopped"
	if running {
		r.Status = "running"
	}
	return r, nil
}

// A failed save can leave the prior state intact or publish the candidate
// before the directory sync fails. Never overwrite an unrelated revision.
func (m *Managed) restoreApplyState(ctx context.Context, old, next managedState) error {
	name := next.Command.Name
	saved, err := m.state(name)
	if err != nil || reflect.DeepEqual(saved, old) {
		return err
	}
	// Compare the persisted form so omitted empty slices match after decoding.
	expected, err := json.Marshal(next)
	if err != nil {
		return err
	}
	actual, err := json.Marshal(saved)
	if err != nil || !bytes.Equal(actual, expected) {
		return errors.New("unexpected engine state after failed save")
	}
	if err := m.save(ctx, name, old); err != nil {
		return err
	}
	saved, err = m.state(name)
	if err != nil || !reflect.DeepEqual(saved, old) {
		return errors.New("cannot confirm restored engine revision")
	}
	return nil
}

func (m *Managed) prepareSingle(ctx context.Context, dir string, c v1.EngineCommand) (func(context.Context) error, func(), string) {
	target := filepath.Join(dir, configName(c.Name))
	staging := filepath.Join(dir, "pending-"+configName(c.Name))
	data, err := m.renderManaged(dir, c, m.sessionLimits)
	if err != nil {
		return nil, nil, "engine_invalid_config"
	}
	if err = atomicEngineFile(staging, data, 0600); err != nil {
		return nil, nil, "engine_io_failed"
	}
	// Retain the candidate alongside the previous file if rollback fails.
	cleanup := func() {
		if err := os.Remove(staging); err != nil && !os.IsNotExist(err) {
			m.logger.Warn("Could not clean staged engine configuration", "error", err)
		}
	}
	if (enabled(c) > 0 || c.OutboundIpMode != "") && m.validate(ctx, dir, c, staging, m.sessionLimits) != nil {
		return nil, cleanup, "engine_invalid_config"
	}
	if err := checkpoint(ctx, "apply_config"); err != nil {
		return nil, cleanup, "engine_io_failed"
	}
	previous, readErr := os.ReadFile(target)
	if readErr != nil && !os.IsNotExist(readErr) {
		return nil, cleanup, "engine_io_failed"
	}
	if readErr == nil {
		if err = atomicEngineFile(filepath.Join(dir, "previous-"+configName(c.Name)), previous, 0600); err != nil {
			return nil, cleanup, "engine_io_failed"
		}
	}
	if err = atomicEngineFile(target, data, 0600); err != nil {
		return nil, cleanup, "engine_io_failed"
	}

	return func(context.Context) error {
		if readErr == nil {
			return atomicEngineFile(target, previous, 0600)
		}
		if err := os.Remove(target); err != nil {
			return err
		}
		return syncEngineDir(dir)
	}, cleanup, ""
}
