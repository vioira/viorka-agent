package probeinstall

import (
	"context"
	"errors"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/eventlog"
	"golang.org/x/sys/windows/svc/mgr"
)

type windowsService struct{ binary, config string }

func nativeInstallation() (installation, error) {
	if !windows.GetCurrentProcessToken().IsElevated() {
		return installation{}, errors.New("administrator privileges required")
	}
	programs, err := windows.KnownFolderPath(windows.FOLDERID_ProgramFiles, 0)
	if err != nil {
		return installation{}, err
	}
	dir := filepath.Join(programs, serviceName)
	const exe = "viorka-agent.exe"
	return installation{dir, exe, windowsService{filepath.Join(dir, exe), filepath.Join(dir, configName)}}, nil
}

func (s windowsService) open() (*mgr.Service, error) {
	m, err := mgr.Connect()
	if err != nil {
		return nil, err
	}
	defer m.Disconnect()
	service, err := m.OpenService(serviceName)
	if err != nil {
		return nil, err
	}
	cfg, err := service.Config()
	expected := syscall.EscapeArg(s.binary) + " windows-service --config " + syscall.EscapeArg(s.config)
	if err == nil && (cfg.BinaryPathName != expected || cfg.ServiceType != windows.SERVICE_WIN32_OWN_PROCESS || cfg.ServiceStartName != "LocalSystem" || cfg.StartType != mgr.StartAutomatic) {
		err = errors.New("foreign or modified Windows service")
	}
	if err == nil {
		key, e := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Services\EventLog\Application\`+serviceName, registry.QUERY_VALUE)
		if e == nil {
			defer key.Close()
			var file string
			file, _, e = key.GetStringValue("EventMessageFile")
			if e == nil && file != `%SystemRoot%\System32\EventCreate.exe` {
				e = errors.New("foreign event source")
			}
		}
		err = e
	}
	if err != nil {
		service.Close()
		return nil, err
	}
	return service, nil
}

func (s windowsService) inspect(ctx context.Context) (bool, bool, error) {
	service, err := s.open()
	if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	defer service.Close()
	status, err := service.Query()
	if err == nil && status.State != svc.Stopped && status.State != svc.Running {
		return false, false, errors.New("service is transitioning, retry later")
	}
	return true, status.State == svc.Running, err
}

func (s windowsService) create(ctx context.Context) error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	if err = eventlog.InstallAsEventCreate(serviceName, eventlog.Info|eventlog.Warning|eventlog.Error); err != nil {
		return err
	}
	service, err := m.CreateService(serviceName, s.binary, mgr.Config{StartType: mgr.StartAutomatic, DisplayName: "Viorka Agent", ErrorControl: mgr.ErrorNormal}, "windows-service", "--config", s.config)
	if err != nil {
		return errors.Join(err, eventlog.Remove(serviceName))
	}
	return service.Close()
}

func (s windowsService) start(ctx context.Context) error {
	service, err := s.open()
	if err != nil {
		return err
	}
	defer service.Close()
	if err = service.Start(); err != nil {
		return err
	}
	return waitFor(ctx, func() (bool, error) {
		status, err := service.Query()
		if err != nil {
			return false, err
		}
		if status.State == svc.Stopped {
			return false, errors.New("probe exited, check Application event log")
		}
		if status.State != svc.Running {
			return false, nil
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(2 * time.Second):
		}
		status, err = service.Query()
		return status.State == svc.Running, err
	})
}

func (s windowsService) stop(ctx context.Context) error {
	service, err := s.open()
	if err != nil {
		return err
	}
	defer service.Close()
	// SCM may publish Stopped immediately before the process actually exits.
	// Wait for its image mapping to close before attempting replacement.
	status, err := service.Query()
	if err != nil || status.State == svc.Stopped {
		return err
	}
	process, err := windows.OpenProcess(windows.SYNCHRONIZE, false, status.ProcessId)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(process)
	if _, err = service.Control(svc.Stop); err != nil && !errors.Is(err, windows.ERROR_SERVICE_NOT_ACTIVE) {
		return err
	}
	return waitFor(ctx, func() (bool, error) {
		status, err := service.Query()
		if err != nil || status.State != svc.Stopped {
			return false, err
		}
		wait, err := windows.WaitForSingleObject(process, 0)
		return wait == windows.WAIT_OBJECT_0, err
	})
}

func (s windowsService) remove(ctx context.Context) error {
	service, err := s.open()
	if err != nil {
		return err
	}
	defer service.Close()
	status, err := service.Query()
	if err != nil {
		return err
	}
	if status.State != svc.Stopped {
		return errors.New("probe still running")
	}
	if err = service.Delete(); err != nil {
		return err
	}
	return eventlog.Remove(serviceName)
}
