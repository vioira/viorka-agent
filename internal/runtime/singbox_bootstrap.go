package runtime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
)

// SyncSingboxBootstrap runs once at Agent startup, before accepting tasks.
// Only an installed, wrapped service can own this private Agent copy.
func (m *Managed) SyncSingboxBootstrap(ctx context.Context) error {
	if !m.supported() || m.engineProfile != "" && m.engineProfile != "sing-box" {
		return nil
	}
	unlock, err := lockSingboxLifecycle(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	dir := filepath.Join(m.root, "sing-box")
	for _, path := range []string{m.root, dir} {
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !info.IsDir() || !recoveryOwned(info) || info.Mode().Perm()&0077 != 0 {
			return os.ErrPermission
		}
	}
	info, err := os.Lstat(filepath.Join(dir, "state.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !recoveryOwned(info) {
		return os.ErrPermission
	}
	state, err := m.state("sing-box")
	if err != nil || !state.Installed {
		return err
	}
	if state.EngineID == "" || state.Command.Name != "sing-box" {
		return errSingboxUserState
	}
	journal, err := m.installedSingboxJournal(dir, state.EngineID, state.Command)
	if err != nil {
		return err
	}
	if journal == nil && !state.Command.SingboxMetering && !singboxQuotaFilesExist(dir) {
		return nil
	}
	if err := m.checkOtherService("sing-box"); err != nil {
		return err
	}
	unit, err := readManagedUnit(m.unitPath("sing-box"))
	if err != nil {
		return err
	}
	if !m.singboxUnitOwned(dir, unit) && (journal != nil || state.Command.SingboxMetering || !bytes.Equal(unit, m.unit("sing-box", dir))) {
		return os.ErrPermission
	}
	if err := m.checkLocalServiceOverrides(ctx, "sing-box"); err != nil {
		return err
	}
	if err := m.installSingboxBootstrap(ctx, dir); err != nil {
		return err
	}
	if !singboxQuotaFilesExist(dir) {
		return nil
	}
	if err := m.optInSingboxUnit(ctx, dir, unit); err != nil {
		return err
	}
	unlockStartup, err := lockSingboxStartup(ctx, dir)
	if err != nil {
		return err
	}
	defer unlockStartup()
	return restoreSingboxAdmission(ctx, dir, state.EngineID)
}

func (m *Managed) installSingboxBootstrap(ctx context.Context, dir string) error {
	if err := checkpoint(ctx, "install_service"); err != nil {
		return err
	}
	if err := syncSingboxBootstrap(ctx, dir); err != nil {
		reportReason(ctx, "无法同步 sing-box 启动程序 restore-users，请检查文件归属、权限和磁盘空间", nil)
		return err
	}
	return nil
}

func syncSingboxBootstrap(ctx context.Context, dir string) error {
	path := filepath.Join(dir, singboxBootstrap)
	old, err := os.Lstat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if old != nil && (!old.Mode().IsRegular() || old.Mode().Perm() != 0700 || !recoveryOwned(old)) {
		return os.ErrPermission
	}

	// Pin the running image even if an installer replaces its pathname.
	executable := "/proc/self/exe"
	if runtime.GOOS != "linux" {
		executable, err = os.Executable()
		if err != nil {
			return err
		}
	}
	source, err := os.Open(executable)
	if err != nil {
		return err
	}
	defer source.Close()
	info, err := source.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() < 4 || info.Size() > maxBinary {
		return errors.New("unsafe Agent executable")
	}
	if old != nil && old.Size() == info.Size() {
		current, err := os.Open(path)
		if err != nil {
			return err
		}
		defer current.Close()
		hash := sha256.New()
		if _, err := copyEngineStream(ctx, hash, io.NewSectionReader(source, 0, info.Size())); err != nil {
			return err
		}
		want := hash.Sum(nil)
		hash.Reset()
		if _, err := copyEngineStream(ctx, hash, io.LimitReader(current, info.Size()+1)); err != nil {
			return err
		}
		if bytes.Equal(want, hash.Sum(nil)) {
			return nil
		}
	}
	return copyOpenEngineBinary(ctx, path, source, info.Size())
}
