package runtime

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

const singboxBootstrap = "restore-users"

// Availability is advertised without probing every management reconnect. The
// installation and opt-in paths still check the supported nft transaction.
func SupportsSingboxUsers() bool {
	if !Supported() {
		return false
	}
	for _, file := range []string{"/usr/sbin/nft", "/sbin/nft", "/usr/bin/nft", "/bin/nft"} {
		if info, err := os.Stat(file); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0111 != 0 {
			return true
		}
	}
	return false
}

func (m *Managed) singboxUnitOwned(dir string, unit []byte) bool {
	return bytes.Equal(unit, m.managedUnit("sing-box", dir, true))
}

func (m *Managed) optInSingboxUnit(ctx context.Context, dir string, previous []byte) error {
	unit := m.managedUnit("sing-box", dir, true)
	if bytes.Equal(previous, unit) {
		return nil
	}
	path := m.unitPath("sing-box")
	if err := atomicEngineFile(path, unit, m.unitMode()); err != nil {
		return err
	}
	if err := m.ctl(ctx, "sing-box", "daemon-reload"); err != nil {
		// A failed reload must not look installed on retry. Roll back
		// the file and refresh only the supervisor's unit cache.
		restore, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer stop()
		if undo := atomicEngineFile(path, previous, m.unitMode()); undo != nil {
			return errors.Join(err, undo)
		}
		return errors.Join(err, m.ctl(restore, "sing-box", "daemon-reload"))
	}
	return nil
}

// LaunchManagedSingbox runs only from a private copy installed into the known
// service unit. The helper survives an independent Agent stop or uninstall.
func LaunchManagedSingbox(ctx context.Context) error {
	m := NewManaged()
	dir := filepath.Join(m.root, "sing-box")
	if err := privateDirectory(dir); err != nil {
		return err
	}
	unlock, err := lockSingboxStartup(ctx, dir)
	if err != nil {
		return err
	}
	defer unlock()
	binary, generation, err := m.prepareSingboxStartup(ctx, dir)
	if err != nil {
		return err
	}
	return syscall.Exec(binary, []string{binary, "run", "-C", generation}, []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C", "HOME=/"})
}

func (m *Managed) prepareSingboxStartup(ctx context.Context, dir string) (string, string, error) {
	if err := privateDirectory(dir); err != nil {
		return "", "", err
	}
	state, err := m.state("sing-box")
	if err != nil || !state.Installed || state.Command.Name != "sing-box" {
		return "", "", errSingboxUserState
	}
	journal, err := m.installedSingboxJournal(dir, state.EngineID, state.Command)
	if err != nil {
		return "", "", err
	}
	generation := "conf.d"
	if journal == nil {
		if state.Command.SingboxMetering || !singboxQuotaFilesExist(dir) {
			return "", "", errSingboxUserState
		}
		if gen, err := singboxGeneration(dir); err != nil || gen == "" {
			return "", "", errSingboxUserState
		}
	} else {
		selected := journal.selection()
		generation = selected.Generation
		if err := inspectSingboxSelection(dir, selected); err != nil {
			return "", "", err
		}
		if err := ctx.Err(); err != nil {
			return "", "", err
		}
		if marks := selected.marks(); len(marks) > 0 {
			if _, err := ensureSingboxMeter(ctx, marks); err != nil {
				return "", "", err
			}
		}
		if err := selectSingboxLink(dir, selected.Generation); err != nil {
			return "", "", err
		}
	}
	if err := restoreSingboxAdmission(ctx, dir, state.EngineID); err != nil {
		return "", "", err
	}
	binary := filepath.Join(dir, "sing-box")
	info, err := os.Lstat(binary)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0700 || !recoveryOwned(info) {
		return "", "", errSingboxUserState
	}
	return binary, filepath.Join(dir, generation), nil
}

func inspectSingboxSelection(dir string, selected singboxUserConfig) error {
	if selected.Generation == "" || selected.Command.Name != "sing-box" {
		return errSingboxUserState
	}
	path := filepath.Join(dir, selected.Generation)
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 || !recoveryOwned(info) {
		return errSingboxUserState
	}
	return inspectSingboxGeneration(dir, selected.Generation, selected.Command, selected.grants())
}

func selectSingboxLink(dir, generation string) error {
	current, err := singboxGeneration(dir)
	if err != nil {
		return err
	}
	if current == generation {
		return nil
	}
	return switchSingbox(dir, generation)
}

// Opening TCP ports and observing an active unit do not prove which generation
// the process loaded. The launch wrapper passes its immutable -C directory.
func (m *Managed) singboxOwnedProcess(ctx context.Context, dir, generation string) (string, error) {
	binary := filepath.Join(dir, "sing-box")
	info, err := os.Stat(binary)
	if err != nil {
		return "", err
	}
	proc := filepath.Join(m.hostRoot, "proc")
	entries, err := os.ReadDir(proc)
	if err != nil {
		return "", err
	}
	var found string
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if _, err := strconv.Atoi(entry.Name()); err != nil {
			continue
		}
		process := filepath.Join(proc, entry.Name())
		image, err := os.Stat(filepath.Join(process, "exe"))
		var args []byte
		if err == nil && os.SameFile(image, info) {
			args, err = os.ReadFile(filepath.Join(process, "cmdline"))
			if err != nil {
				return "", errSingboxUserState
			}
		} else {
			loader, _ := os.Readlink(filepath.Join(process, "exe"))
			args = gcompatSingboxArgs(process, loader, binary, false)
			if args == nil {
				continue
			}
		}
		if !recoveryOwned(info) || found != "" {
			return "", errSingboxUserState
		}
		if generation != "" && string(args) != strings.Join([]string{binary, "run", "-C", filepath.Join(dir, generation), ""}, "\x00") {
			return "", errSingboxUserState
		}
		// Include the process start ticks to detect a racing restart or PID reuse.
		stat, err := os.ReadFile(filepath.Join(process, "stat"))
		close := bytes.LastIndexByte(stat, ')')
		if err != nil || close < 0 {
			return "", errSingboxUserState
		}
		fields := strings.Fields(string(stat[close+1:]))
		if len(fields) < 20 {
			return "", errSingboxUserState
		}
		found = entry.Name() + ":" + fields[19]
	}
	return found, nil
}

func (m *Managed) verifySingboxSelection(ctx context.Context, dir string, selected singboxUserConfig, running bool) error {
	if err := inspectSingboxSelection(dir, selected); err != nil {
		return err
	}
	current, err := singboxGeneration(dir)
	if err != nil || selected.Generation != current {
		return errSingboxUserState
	}
	status, code := m.recoveryStatus(ctx, "sing-box")
	if code != "" || (status == "running") != running {
		return errSingboxUserState
	}
	if running {
		// Type=simple may report active while the bootstrap helper is still
		// restoring nft state and before a zero-listener generation has exec'd.
		var identity string
		for attempt := 0; attempt < 20; attempt++ {
			identity, err = m.singboxOwnedProcess(ctx, dir, selected.Generation)
			if err != nil {
				return err
			}
			if identity != "" {
				break
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(100 * time.Millisecond):
			}
		}
		if identity == "" {
			return errSingboxUserState
		}
		if err := m.healthy(ctx, effectiveSingboxCommand(selected.Command, selected.grants())); err != nil {
			return err
		}
		if current, err = singboxGeneration(dir); err != nil || current != selected.Generation {
			return errSingboxUserState
		}
		again, err := m.singboxOwnedProcess(ctx, dir, selected.Generation)
		if err != nil || identity != again {
			return errSingboxUserState
		}
	} else if identity, err := m.singboxOwnedProcess(ctx, dir, ""); err != nil || identity != "" {
		return errSingboxUserState
	}
	return nil
}

func baselineSingboxUsers(ctx context.Context, selected *singboxUserConfig) error {
	marks := selected.marks()
	if len(marks) == 0 {
		return nil
	}
	reading, err := ensureSingboxMeter(ctx, marks)
	if err != nil {
		return err
	}
	for id, record := range selected.Users {
		if record.User == nil {
			continue
		}
		count := reading.Counters[record.User.Mark]
		if !count.Active {
			return errSingboxUserState
		}
		if record.Meter == nil || record.Meter.Generation != count.Generation {
			record.Meter = counterForUser(record, count)
		}
		if !v1.ValidSingboxCounter(record.Meter) {
			return errSingboxUserState
		}
		selected.Users[id] = record
	}
	return nil
}

// Read-only proof after a start. A new epoch may be valid after host reboot,
// but the baseline from a previous enrollment is never overwritten by replay.
func verifySingboxUserMarks(ctx context.Context, selected singboxUserConfig) error {
	_, err := readSingboxUserMarks(ctx, selected)
	return err
}

func readSingboxUserMarks(ctx context.Context, selected singboxUserConfig) (singboxMeterReading, error) {
	if len(selected.grants()) == 0 {
		return singboxMeterReading{}, nil
	}
	reading, err := readSingboxMeter(ctx)
	if err != nil {
		return singboxMeterReading{}, err
	}
	for _, record := range selected.Users {
		if record.User == nil {
			continue
		}
		count := reading.Counters[record.User.Mark]
		if !count.Active || !v1.ValidSingboxCounter(counterForUser(record, count)) || record.Meter != nil && record.Meter.Generation == count.Generation && (count.Uplink < record.Meter.Uplink || count.Downlink < record.Meter.Downlink) {
			return singboxMeterReading{}, errSingboxUserState
		}
	}
	return reading, nil
}

func singboxObserveBatch(p *singboxUserSwitch, selected singboxUserConfig, applied bool) *v1.EngineSingboxBatchResult {
	res := &v1.EngineSingboxBatchResult{BatchID: p.BatchID, State: "rolled_back"}
	if applied {
		res.State = "applied"
	}
	for _, change := range p.Changes {
		state, ok := selected.Users[change.GrantID]
		present := state.User != nil
		if !ok || state.Version != change.Version || state.CredentialVersion != change.CredentialVersion || applied && present != (change.Action == "ensure") || !applied && present {
			continue
		}
		res.Grants = append(res.Grants, &v1.EngineSingboxGrantState{ServiceID: change.ServiceID, GrantID: change.GrantID, Version: change.Version, CredentialVersion: change.CredentialVersion, Present: present, Meter: state.Meter})
	}
	return res
}

func cleanupSingboxGenerations(dir, active string, managed ...string) error {
	for _, name := range managed {
		if name == "" || name == active {
			continue
		}
		if filepath.Base(name) != name || !strings.HasPrefix(name, ".conf-") {
			return errSingboxUserState
		}
		if err := os.RemoveAll(filepath.Join(dir, name)); err != nil {
			return err
		}
	}
	return syncEngineDir(dir)
}

func (m *Managed) commitSingboxSwitch(ctx context.Context, dir string, journal *singboxUserJournal, applied bool, running bool) (*v1.EngineSingboxBatchResult, error) {
	p := journal.Pending
	selected := p.Rollback
	if applied {
		selected = p.Candidate
	}
	if err := m.verifySingboxSelection(ctx, dir, selected, running); err != nil {
		return nil, err
	}
	if err := verifySingboxUserMarks(ctx, selected); err != nil {
		return nil, err
	}
	committed := *journal
	committed.Tails = maps.Clone(journal.Tails)
	if err := committed.retire(ctx, selected); err != nil {
		return nil, err
	}
	previous := journal.Current.Generation
	committed.Current, committed.Pending = selected, nil
	var observed *v1.EngineSingboxBatchResult
	if p.BatchID != "" {
		observed = singboxObserveBatch(p, selected, applied)
		if !v1.ValidSingboxBatchResult(observed) || applied && len(observed.Grants) != len(p.Changes) {
			return nil, errSingboxUserState
		}
		committed.Last = &singboxBatchReceipt{Digest: p.Digest, Result: observed}
	} else if err := m.save(ctx, "sing-box", managedState{EngineID: journal.EngineID, Command: selected.Command, Installed: true}); err != nil {
		return nil, err
	}
	if err := committed.save(ctx, dir); err != nil {
		return nil, err
	}
	*journal = committed
	// All previous generation directories belonged to a completed transition.
	// Cleanup may be retried on the next operation if interrupted after commit.
	if err := cleanupSingboxGenerations(dir, selected.Generation, previous, p.Candidate.Generation, p.Rollback.Generation); err != nil {
		m.logger.Warn("Could not clean obsolete sing-box generations", "error", err)
	}
	return observed, nil
}

func (m *Managed) startSingboxCandidate(ctx context.Context, dir string, journal *singboxUserJournal, running bool, restart bool) error {
	p := journal.Pending
	if err := baselineSingboxUsers(ctx, &p.Candidate); err != nil {
		return err
	}
	p.Launching = true
	if err := journal.save(ctx, dir); err != nil {
		return err
	}
	if err := checkpoint(ctx, "apply_config"); err != nil {
		return err
	}
	if err := selectSingboxLink(dir, p.Candidate.Generation); err != nil {
		return err
	}
	if running && restart {
		if err := m.ctl(ctx, "sing-box", "restart"); err != nil {
			return err
		}
	}
	return m.verifySingboxSelection(ctx, dir, p.Candidate, running)
}

func (m *Managed) rollbackSingboxSwitch(ctx context.Context, dir string, journal *singboxUserJournal, running bool) (*v1.EngineSingboxBatchResult, error) {
	p := journal.Pending
	p.Launching = false
	if err := journal.save(ctx, dir); err != nil {
		return nil, err
	}
	if p.Rollback.Generation == "" {
		return nil, errSingboxUserState
	}
	if err := selectSingboxLink(dir, p.Rollback.Generation); err != nil {
		return nil, err
	}
	if running {
		if err := m.verifySingboxSelection(ctx, dir, p.Rollback, true); err != nil {
			if err := m.ctl(ctx, "sing-box", "restart"); err != nil {
				return nil, err
			}
		}
	}
	return m.commitSingboxSwitch(ctx, dir, journal, false, running)
}

// An interrupted task is never blindly replayed. Inspection first proves the
// selected immutable process. Only a proven prior state may start the distinct
// sanitized rollback once. Any unprovable running state is stopped.
func (m *Managed) reconcileSingboxSwitch(ctx context.Context, dir string, journal *singboxUserJournal, running bool) (*v1.EngineSingboxBatchResult, bool, error) {
	p := journal.Pending
	if m.verifySingboxSelection(ctx, dir, journal.selection(), running) == nil {
		observed, err := m.commitSingboxSwitch(ctx, dir, journal, p.Launching, running)
		return observed, running, err
	}
	previous := journal.Current
	fallback, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	oldProcess, err := m.singboxOwnedProcess(fallback, dir, previous.Generation)
	priorProven := err == nil && (oldProcess != "") == running && (!running || previous.Generation != "" && inspectSingboxSelection(dir, previous) == nil)
	if priorProven && !p.RepairAttempted {
		p.RepairAttempted = true
		p.Launching = false
		if err := journal.save(fallback, dir); err != nil {
			return nil, running, err
		}
		if p.Rollback.Generation != "" {
			wantRunning := p.Rollback.Command.RunIntent == "running" && enabled(p.Rollback.Command) > 0
			if running && !wantRunning {
				if err := m.stopUncertainSingbox(fallback); err != nil {
					return nil, false, err
				}
			}
			if observed, err := m.rollbackSingboxSwitch(fallback, dir, journal, wantRunning); err == nil {
				return observed, wantRunning, nil
			}
		} else if p.BatchID == "" && !running {
			// No prior published configuration existed. Return to the stopped
			// installation without activating the abandoned candidate.
			if err := m.stopUncertainSingbox(fallback); err == nil && selectSingboxLink(dir, "") == nil {
				next := *journal
				next.Pending = nil
				if err := next.save(fallback, dir); err == nil {
					*journal = next
					return nil, false, nil
				}
			}
		}
	}
	return nil, false, errors.Join(errSingboxUserState, m.stopUncertainSingbox(fallback))
}

func (m *Managed) stopUncertainSingbox(ctx context.Context) error {
	// Attempt both operations: a failed boot policy update must not suppress
	// stopping a process which could still accept withdrawn credentials.
	err := errors.Join(m.ctl(ctx, "sing-box", "disable"), m.ctl(ctx, "sing-box", "stop"))
	if err != nil {
		m.logger.Error("Could not fully stop an uncertain sing-box generation")
	}
	return err
}

func (m *Managed) executeSingboxBatch(ctx context.Context, dir string, state managedState, c v1.EngineCommand, r v1.EngineResult) v1.EngineResult {
	batch := c.SingboxUsers
	fail := func(code string) v1.EngineResult { r.ErrorCode = code; return r }
	if !state.Installed || state.Command.Revision != c.Revision || state.Command.Version != c.Version || state.Command.RunIntent != c.RunIntent || !state.Command.SingboxMetering {
		return fail("engine_result_unknown")
	}
	unit, err := os.ReadFile(m.unitPath("sing-box"))
	if err != nil || !m.singboxUnitOwned(dir, unit) {
		return fail("engine_external")
	}
	status, code := m.recoveryStatus(ctx, "sing-box")
	if code != "" {
		return fail(code)
	}
	r.Status = status
	running := status == "running"
	if running != (c.RunIntent == "running") && batch.Action == "sync" {
		return fail("engine_result_unknown")
	}
	journal, err := loadSingboxUserJournal(dir, state.EngineID)
	if err != nil {
		return fail("engine_config_unavailable")
	}
	observe := func(name string) v1.EngineResult {
		r.SingboxUsers = &v1.EngineSingboxBatchResult{BatchID: batch.BatchID, State: name}
		return r
	}
	if pending := journal.Pending; pending != nil {
		if batch.Action == "inspect" && pending.BatchID == batch.BatchID {
			res, actual, err := m.reconcileSingboxSwitch(ctx, dir, &journal, running)
			if err == nil {
				r.Status = "stopped"
				if actual {
					r.Status = "running"
				}
				r.SingboxUsers = res
				return r
			}
		}
		return observe("pending")
	}
	if batch.Action == "collect" {
		r = observe("collected")
		r.SingboxUsers.Counters = journal.collect()
		return r
	}
	if batch.Action == "settle" {
		if err := journal.settle(ctx, dir, batch.Settled); err != nil {
			return fail("engine_result_unknown")
		}
		return observe("settled")
	}
	if receipt := journal.Last; receipt != nil && receipt.Result.BatchID == batch.BatchID {
		if batch.Action == "sync" && receipt.Digest != singboxDigest(batch) {
			return fail("engine_invalid_config")
		}
		if m.verifySingboxSelection(ctx, dir, journal.Current, running) != nil || verifySingboxUserMarks(ctx, journal.Current) != nil {
			return observe("pending")
		}
		r.SingboxUsers = receipt.Result
		return r
	}
	if batch.Action == "inspect" {
		return observe("absent")
	}
	p, err := journal.plan(state.Command, batch)
	if err != nil {
		return fail("engine_invalid_config")
	}
	if m.verifySingboxSelection(ctx, dir, journal.Current, running) != nil {
		return fail("engine_result_unknown")
	}
	if sameSingboxGrants(journal.Current, p.Candidate) {
		// Version-only observations keep the same process and counters.
		if baselineSingboxUsers(ctx, &p.Candidate) != nil || verifySingboxUserMarks(ctx, p.Candidate) != nil {
			return fail("engine_result_unknown")
		}
		res := singboxObserveBatch(p, p.Candidate, true)
		journal.Current = p.Candidate
		journal.Last = &singboxBatchReceipt{Digest: p.Digest, Result: res}
		if err := journal.save(ctx, dir); err != nil {
			return fail("engine_io_failed")
		}
		r.SingboxUsers = res
		return r
	}

	var rollbackStageError error
	if !sameSingboxGrants(journal.Current, p.Rollback) {
		p.Rollback.Generation, rollbackStageError = m.stageSingboxUsers(ctx, dir, p.Rollback.Command, p.Rollback.grants())
		if rollbackStageError != nil {
			p.Rollback = singboxUserConfig{}
		}
	}
	grants := p.Candidate.grants()
	if m.engineProfile != "" && len(grants) >= len(journal.Current.grants()) && !singboxProfileFits(p.Candidate.Command, grants) {
		err = errEngineProfileBudget
		reportFailure(ctx, err)
	} else {
		p.Candidate.Generation, err = m.stageSingboxUsers(ctx, dir, p.Candidate.Command, grants)
	}
	if err != nil {
		p.Candidate = singboxUserConfig{}
	}
	journal.Pending = p
	// Even a failed candidate or a task timeout cannot restore the old
	// withdrawal set after this fence reaches disk.
	if err := journal.save(ctx, dir); err != nil {
		return fail("engine_io_failed")
	}
	if err == nil && rollbackStageError == nil {
		err = m.startSingboxCandidate(ctx, dir, &journal, running, true)
		if err == nil {
			res, err := m.commitSingboxSwitch(ctx, dir, &journal, true, running)
			if err != nil {
				return fail("engine_result_unknown")
			}
			r.SingboxUsers = res
			return r
		}
	}
	// Finish revocation under a fresh bounded context even if dispatch expired.
	fallback, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	// A supervisor error can arrive after the candidate has already started.
	// Prove that generation before changing the boot selection again.
	if p.Launching && m.verifySingboxSelection(fallback, dir, p.Candidate, running) == nil {
		res, err := m.commitSingboxSwitch(fallback, dir, &journal, true, running)
		if err != nil {
			return fail("engine_result_unknown")
		}
		r.SingboxUsers = res
		return r
	}
	res, err := m.rollbackSingboxSwitch(fallback, dir, &journal, running)
	if err == nil {
		r.SingboxUsers = res
		return r
	}
	if stopErr := m.stopUncertainSingbox(fallback); stopErr != nil {
		reportFailure(fallback, stopErr)
	}
	r.Status = "degraded"
	return fail("engine_rollback_failed")
}

func (m *Managed) applySingboxSharedBase(ctx context.Context, dir string, state managedState, c v1.EngineCommand, r v1.EngineResult) (result v1.EngineResult) {
	fail := func(code string) v1.EngineResult { r.ErrorCode = code; return r }
	if c.SingboxMetering && probeSingboxMeter(ctx) != nil {
		return fail("engine_dependency_missing")
	}
	wasRunning := r.Status == "running"
	journal, err := loadSingboxUserJournal(dir, state.EngineID)
	if errors.Is(err, os.ErrNotExist) {
		journal = singboxUserJournal{EngineID: state.EngineID, Tails: make(map[uint32]*v1.EngineSingboxCounter)}
	} else if err != nil || journal.Pending != nil {
		return fail("engine_result_unknown")
	}
	previous := journal.Current
	if journal.Current.Generation == "" {
		// A plain reinstall may have published a new base since the last
		// uninstall. Retain that generation for rollback when opting back in.
		current, err := singboxGeneration(dir)
		if err != nil || current == "" && (wasRunning || requiresConfig(state.Command)) {
			return fail("engine_config_unavailable")
		}
		if current != "" {
			journal.Current.Generation, journal.Current.Command = current, state.Command
		}
	}
	if !c.SingboxMetering && (len(journal.Current.grants()) != 0 || len(journal.Tails) != 0) {
		return fail("engine_invalid_config")
	}
	grants := journal.Current.grants()
	if m.engineProfile != "" && !singboxProfileFits(c, grants) {
		reportFailure(ctx, errEngineProfileBudget)
		return fail("engine_invalid_config")
	}
	if _, err := singboxGrantsByService(c, grants); err != nil {
		return fail("engine_invalid_config")
	}
	if err := preflight(ctx, effectiveSingboxCommand(c, grants), effectiveSingboxCommand(state.Command, grants), wasRunning); err != nil {
		return fail(err.Error())
	}
	undoHop, err := m.stageHopping(ctx, dir, state.EngineID, c, state.Command)
	defer func() {
		if result.ErrorCode != "" && !rollbackHopping(ctx, undoHop) {
			result.ErrorCode = "engine_rollback_failed"
			result.Status = "degraded"
		}
	}()
	if err != nil {
		return fail(hoppingFailure(ctx, err))
	}
	unit, err := readManagedUnit(m.unitPath("sing-box"))
	if err != nil || !m.singboxUnitOwned(dir, unit) && (len(journal.Current.grants()) != 0 || !bytes.Equal(unit, m.unit("sing-box", dir))) {
		return fail("engine_external")
	}
	// An empty local ledger does not rule out counters left after a reinstall.
	// Confirm cleanup before publishing the disabled setting or changing revision.
	if !c.SingboxMetering {
		if err := checkpoint(ctx, "apply_config"); err != nil {
			return fail("engine_io_failed")
		}
		if err := m.dropUserMeter(ctx); err != nil {
			if errors.Is(err, errSingboxMeterCounters) {
				return fail("engine_meter_counters_remaining")
			}
			reportFailure(ctx, err)
			return fail("engine_io_failed")
		}
	}
	if err := m.installSingboxBootstrap(ctx, dir); err != nil {
		return fail("engine_io_failed")
	}
	generation, err := m.stageSingboxUsers(ctx, dir, c, grants)
	if err != nil {
		return fail("engine_invalid_config")
	}
	candidate := journal.Current
	candidate.Generation, candidate.Command = generation, c
	candidate.Users = maps.Clone(journal.Current.Users)
	rollback := journal.Current
	if rollback.Generation != "" {
		// The selected generation survives upgrades and lifecycle operations.
		// Preserve their installed version, revision and run intent on rollback.
		rollback.Command = state.Command
	}
	p := &singboxUserSwitch{Candidate: candidate, Rollback: rollback}
	journal.Pending = p
	if err := journal.save(ctx, dir); err != nil {
		return fail("engine_io_failed")
	}
	if err := m.optInSingboxUnit(ctx, dir, unit); err != nil {
		fallback, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if atomicEngineFile(m.unitPath("sing-box"), unit, m.unitMode()) != nil {
			return fail("engine_rollback_failed")
		}
		journal.Current, journal.Pending = previous, nil
		if journal.save(fallback, dir) != nil {
			return fail("engine_result_unknown")
		}
		if err := m.ctl(fallback, "sing-box", "daemon-reload"); err != nil {
			reportFailure(fallback, err)
			return fail("engine_result_unknown")
		}
		if err := cleanupSingboxGenerations(dir, journal.Current.Generation, generation); err != nil {
			m.logger.Warn("Could not clean rejected sing-box generation", "error", err)
		}
		return fail("engine_io_failed")
	}
	wantRunning := c.RunIntent == "running" && enabled(c) > 0
	if wantRunning {
		err = m.ctl(ctx, "sing-box", "enable")
	} else if err = m.ctl(ctx, "sing-box", "disable"); err == nil {
		err = m.ctl(ctx, "sing-box", "stop")
	}
	if err == nil {
		err = m.startSingboxCandidate(ctx, dir, &journal, wantRunning, true)
	}
	if err == nil {
		if _, err = m.commitSingboxSwitch(ctx, dir, &journal, true, wantRunning); err != nil {
			return fail("engine_result_unknown")
		}
		r.Status = "stopped"
		if wantRunning {
			r.Status = "running"
		}
		return r
	}
	reportUnrecordedFailure(ctx, err)
	fallback, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if p.Rollback.Generation == "" && !wasRunning {
		p.Launching = false
		if saveErr := journal.save(fallback, dir); saveErr == nil && m.ctl(fallback, "sing-box", "disable") == nil && m.ctl(fallback, "sing-box", "stop") == nil && selectSingboxLink(dir, "") == nil {
			journal.Pending = nil
			if journal.save(fallback, dir) == nil {
				return fail("engine_start_failed")
			}
		}
	} else if _, err := m.rollbackSingboxSwitch(fallback, dir, &journal, wasRunning); err == nil {
		operation := "disable"
		if wasRunning {
			operation = "enable"
		}
		if m.ctl(fallback, "sing-box", operation) == nil {
			return fail("engine_start_failed")
		}
	}
	if stopErr := m.ctl(fallback, "sing-box", "stop"); stopErr != nil {
		m.logger.Error("Could not stop sing-box after base rollback failed")
	}
	r.Status = "degraded"
	return fail("engine_rollback_failed")
}

func (m *Managed) singboxUserTraffic(ctx context.Context) []*v1.EngineUserTraffic {
	unlock, err := lockSingboxLifecycle(ctx)
	if err != nil {
		return nil
	}
	defer unlock()
	state, err := m.state("sing-box")
	if err != nil || !state.Installed || !state.Command.SingboxMetering || state.Command.RunIntent != "running" {
		return nil
	}
	dir := filepath.Join(m.root, "sing-box")
	journal, err := loadSingboxUserJournal(dir, state.EngineID)
	if err != nil || journal.Pending != nil {
		return nil
	}
	var marks []uint32
	for _, record := range journal.Current.Users {
		if record.User != nil {
			marks = append(marks, record.User.Mark)
		}
	}
	if len(marks) == 0 {
		return nil
	}
	before, err := singboxGeneration(dir)
	if err != nil || before != journal.Current.Generation {
		return nil
	}
	process, err := m.singboxOwnedProcess(ctx, dir, before)
	if err != nil || process == "" {
		return nil
	}
	reading, err := readSingboxMeter(ctx)
	if err != nil && !errors.Is(err, errSingboxMeterMissing) {
		return nil
	}
	if err != nil || slices.ContainsFunc(marks, func(mark uint32) bool { return !reading.Counters[mark].Active }) {
		if err := inspectSingboxSelection(dir, journal.Current); err != nil {
			return nil
		}
		reading, err = ensureSingboxMeter(ctx, marks)
		if err != nil {
			return nil
		}
	}
	again, err := m.singboxOwnedProcess(ctx, dir, before)
	if err != nil || again != process {
		return nil
	}
	out := make([]*v1.EngineUserTraffic, 0, len(marks))
	epochChanged := false
	for id, record := range journal.Current.Users {
		if record.User == nil {
			continue
		}
		count := reading.Counters[record.User.Mark]
		if !count.Active || !v1.ValidSingboxCounter(counterForUser(record, count)) || count.Generation == record.Meter.Generation && (count.Uplink < record.Meter.Uplink || count.Downlink < record.Meter.Downlink) {
			continue
		}
		if record.Meter.Generation != count.Generation {
			// Preserve the newest observed epoch before it can reach Panel. A
			// subsequent wipe must report a gap for this epoch, not an older one.
			record.Meter = counterForUser(record, count)
			journal.Current.Users[id] = record
			epochChanged = true
		}
		credentialVersion := record.CredentialVersion
		out = append(out, &v1.EngineUserTraffic{EngineID: state.EngineID, ServiceID: record.ServiceID, GrantID: id, Version: record.Version, CredentialVersion: &credentialVersion, EngineRevision: &state.Command.Revision, Generation: count.Generation, Uplink: count.Uplink, Downlink: count.Downlink})
	}
	if epochChanged && journal.save(ctx, dir) != nil {
		return nil
	}
	slices.SortFunc(out, func(a, b *v1.EngineUserTraffic) int { return strings.Compare(a.GrantID, b.GrantID) })
	return out
}

// Certificate tasks already own the coordinated restart and rollback across
// engines. Their alternative generations carry the exact same personal grants.
func (m *Managed) stageSingboxCertificate(ctx context.Context, dir, id string, next v1.EngineCommand) (func(context.Context) error, func(), string) {
	journal, err := m.installedSingboxJournal(dir, id, next)
	if err != nil {
		return nil, nil, "engine_config_unavailable"
	}
	if journal == nil {
		return m.prepareConfig(ctx, dir, next)
	}
	if journal.Pending != nil {
		return nil, nil, "engine_config_unavailable"
	}
	old := journal.Current
	gen, err := m.stageSingboxUsers(ctx, dir, next, old.grants())
	if err != nil {
		return nil, nil, "engine_invalid_config"
	}
	fresh := *journal
	fresh.Current.Generation, fresh.Current.Command = gen, next
	restore := func(ctx context.Context) error {
		if err := journal.save(ctx, dir); err != nil {
			return err
		}
		return selectSingboxLink(dir, old.Generation)
	}
	clean := func() {
		selected, err := singboxGeneration(dir)
		if err == nil && (selected == old.Generation || selected == gen) {
			if err := cleanupSingboxGenerations(dir, selected, old.Generation, gen); err != nil {
				m.logger.Warn("Could not clean obsolete sing-box certificate generation", "error", err)
			}
		}
	}
	if err := fresh.save(ctx, dir); err != nil {
		return nil, clean, "engine_io_failed"
	}
	if err := selectSingboxLink(dir, gen); err != nil {
		fallback, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if restore(fallback) != nil {
			return nil, nil, "engine_rollback_failed"
		}
		return nil, clean, "engine_io_failed"
	}
	return restore, clean, ""
}

func (m *Managed) healthyCertificateRuntime(ctx context.Context, id string, c v1.EngineCommand) error {
	dir := filepath.Join(m.root, c.Name)
	journal, err := m.installedSingboxJournal(dir, id, c)
	if err != nil || journal != nil && journal.Pending != nil {
		return errSingboxUserState
	}
	if journal == nil {
		return m.healthy(ctx, c)
	}
	return m.verifySingboxSelection(ctx, dir, journal.Current, true)
}
