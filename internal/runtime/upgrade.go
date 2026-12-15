package runtime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

func (m *Managed) upgrade(ctx context.Context, dir string, old managedState, c v1.EngineCommand, r v1.EngineResult, journal *singboxUserJournal) v1.EngineResult {
	fail := func(code string) v1.EngineResult { r.ErrorCode = code; return r }
	if v1.CompareEngineVersions(c.Version, old.Command.Version) <= 0 {
		return fail("engine_unsupported")
	}
	var selected *singboxUserConfig
	if old.Command.SingboxMetering || journal != nil {
		unit, err := readManagedUnit(m.unitPath("sing-box"))
		if err != nil || !m.singboxUnitOwned(dir, unit) {
			return fail("engine_external")
		}
		if journal != nil && journal.Current.Generation != "" {
			current := journal.Current
			current.Command = old.Command
			if err := m.verifySingboxSelection(ctx, dir, current, r.Status == "running"); err != nil {
				reportUnrecordedFailure(ctx, err)
				return fail("engine_config_unavailable")
			}
			selected = &current
		} else {
			// A newly installed sing-box can have a bootstrap unit and no configuration yet.
			_, err := os.Lstat(activeConfig(dir, "sing-box"))
			if r.Status != "stopped" || requiresConfig(old.Command) || !errors.Is(err, os.ErrNotExist) {
				return fail("engine_config_unavailable")
			}
		}
	}

	binary, err := m.downloadRelease(ctx, c, dir)
	if err != nil {
		return fail(err.Error())
	}
	defer os.Remove(binary)
	if code := m.verifyBinary(ctx, binary, c); code != "" {
		return fail(code)
	}

	running := r.Status == "running"
	var before singboxMeterReading
	if selected != nil {
		if err := checkpoint(ctx, "validate"); err != nil {
			return fail("engine_io_failed")
		}
		if err := m.run(ctx, binary, "check", "-C", filepath.Join(dir, selected.Generation)); err != nil {
			reportFailure(ctx, err)
			return fail("engine_invalid_config")
		}
		if running {
			before, err = readSingboxUserMarks(ctx, *selected)
			if err != nil {
				reportReason(ctx, "无法核对当前 sing-box 用户计量，升级在切换二进制前终止", nil)
				return fail("engine_config_unavailable")
			}
		}
	}
	verify := func(ctx context.Context) error {
		if selected != nil {
			if err := m.verifySingboxSelection(ctx, dir, *selected, running); err != nil {
				return err
			}
			if len(before.Counters) != 0 {
				after, err := readSingboxUserMarks(ctx, *selected)
				if err != nil {
					return err
				}
				if before.Generation != after.Generation {
					return errSingboxMeterInconsistent
				}
				for mark, prior := range before.Counters {
					current := after.Counters[mark]
					if current.Generation != prior.Generation || current.Active != prior.Active || current.Uplink < prior.Uplink || current.Downlink < prior.Downlink {
						return errSingboxMeterInconsistent
					}
				}
			}
			return nil
		}
		if running {
			return m.healthyWithSessionLimits(ctx, old.Command, old.SessionLimits)
		}
		if status, code := m.recoveryStatus(ctx, c.Name); code != "" || status != "stopped" {
			return errors.New("cannot confirm stopped engine after binary replacement")
		}
		return nil
	}

	path := filepath.Join(dir, c.Name)
	previous := filepath.Join(dir, "previous-binary")
	if old.Command.SingboxMetering || journal != nil {
		if err := m.installSingboxBootstrap(ctx, dir); err != nil {
			return fail("engine_io_failed")
		}
	}
	if err := checkpoint(ctx, "backup"); err != nil {
		return fail("engine_io_failed")
	}
	if err := copyEngineBinary(ctx, previous, path); err != nil {
		reportFailure(ctx, err)
		return fail("engine_io_failed")
	}
	if err := checkpoint(ctx, "install_binary"); err != nil {
		return fail("engine_io_failed")
	}
	// Downloads can take minutes. Do not replace a binary based on an
	// observation that no longer holds or cannot be confirmed.
	if status, code := m.recoveryStatus(ctx, c.Name); code != "" || status != r.Status {
		r.Status = "unknown"
		if code != "" {
			return fail(code)
		}
		return fail("engine_result_unknown")
	}

	next := old
	next.Command.Version, next.Command.Revision = c.Version, c.Revision
	failureCode := "engine_io_failed"
	if err = publishEngineBinary(path, binary); err != nil {
		if _, stagedErr := os.Lstat(binary); stagedErr == nil {
			reportFailure(ctx, err)
			return fail(failureCode)
		}
	} else {
		failureCode = "engine_start_failed"
		if selected == nil && (enabled(next.Command) > 0 || next.Command.OutboundIpMode != "") {
			err = m.validate(ctx, dir, next.Command, activeConfig(dir, c.Name), old.SessionLimits)
		}
		if err == nil && running {
			err = m.ctl(ctx, c.Name, "restart")
		}
		if err == nil {
			err = verify(ctx)
		}
		if err == nil {
			// The generation, user journal and its pending tails stay in place. Only the
			// installed binary version and revision advance once the restart is proven.
			if err = m.save(ctx, c.Name, next); err == nil {
				return r
			}
			failureCode = "engine_io_failed"
		}
	}
	reportUnrecordedFailure(ctx, err)

	recovery, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	rollback := checkpoint(recovery, "rollback")
	if rollback == nil {
		rollback = copyEngineBinary(recovery, path, previous)
	}
	if rollback == nil && running {
		rollback = m.ctl(recovery, c.Name, "restart")
	}
	if rollback == nil {
		rollback = verify(recovery)
	}
	if rollback == nil {
		// A directory fsync can fail after state.json has been renamed.
		var saved managedState
		saved, rollback = m.state(c.Name)
		if rollback == nil && saved.Command.Revision == next.Command.Revision {
			rollback = m.save(recovery, c.Name, old)
		}
	}
	if rollback != nil {
		reportFailure(recovery, rollback)
		r.Status = "degraded"
		return fail("engine_rollback_failed")
	}
	return fail(failureCode)
}
