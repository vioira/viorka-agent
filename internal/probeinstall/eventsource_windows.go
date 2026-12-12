package probeinstall

import (
	"errors"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"golang.org/x/sys/windows/svc/eventlog"
)

const (
	applicationLog   = `SYSTEM\CurrentControlSet\Services\EventLog\Application`
	eventMessageFile = `%SystemRoot%\System32\EventCreate.exe`
	eventTypes       = eventlog.Info | eventlog.Warning | eventlog.Error
	sourceOwner      = "ViorkaInstallation"
)

var renameKey = windows.NewLazySystemDLL("advapi32.dll").NewProc("RegRenameKey")
var errForeignSource = errors.New("foreign or modified Windows event source")

func (s *windowsService) bindEventSource(id string) { s.sourceID = id }

func (s windowsService) removeOrphanSource() error { return s.removeSource(false) }

func (s windowsService) removeSource(hadService bool) error {
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, applicationLog, registry.READ|registry.WRITE)
	if err != nil {
		return err
	}
	defer key.Close()
	return cleanupSource(key, s.sourceID, hadService)
}

// Build the complete key under a unique journaled name. RegRenameKey
// publishes it without overwriting an existing source. Even a crash before
// writing the ownership marker cannot strand a key at the fixed service name.
func createSource(parent registry.Key, id string) error {
	if !validSource.MatchString(id) {
		return errors.New("missing event source ownership")
	}
	if err := renameKey.Find(); err != nil {
		return err
	}
	key, exists, err := registry.CreateKey(parent, serviceName+"-"+id, registry.WRITE|windows.DELETE)
	if err != nil {
		return err
	}
	defer key.Close()
	if exists {
		return errForeignSource
	}
	if err = key.SetStringValue(sourceOwner, id); err != nil {
		return err
	}
	if err = key.SetDWordValue("CustomSource", 1); err != nil {
		return err
	}
	if err = key.SetExpandStringValue("EventMessageFile", eventMessageFile); err != nil {
		return err
	}
	if err = key.SetDWordValue("TypesSupported", eventTypes); err != nil {
		return err
	}
	name, err := windows.UTF16PtrFromString(serviceName)
	if err != nil {
		return err
	}
	if code, _, _ := renameKey.Call(uintptr(key), 0, uintptr(unsafe.Pointer(name))); code != 0 {
		return windows.Errno(code)
	}
	return nil
}

func verifySource(key registry.Key, id string) error {
	info, err := key.Stat()
	if err != nil {
		return err
	}
	want := uint32(3)
	if id != "" {
		want++
		if got, kind, err := key.GetStringValue(sourceOwner); err != nil || kind != registry.SZ || got != id {
			return errForeignSource
		}
	}
	if info.SubKeyCount != 0 || info.ValueCount != want {
		return errForeignSource
	}
	if file, kind, err := key.GetStringValue("EventMessageFile"); err != nil || kind != registry.EXPAND_SZ || file != eventMessageFile {
		return errForeignSource
	}
	for name, want := range map[string]uint64{"CustomSource": 1, "TypesSupported": eventTypes} {
		if value, kind, err := key.GetIntegerValue(name); err != nil || kind != registry.DWORD || value != want {
			return errForeignSource
		}
	}
	return nil
}

func cleanupStagedSource(parent registry.Key, id string) error {
	name := serviceName + "-" + id
	key, err := registry.OpenKey(parent, name, registry.READ)
	if errors.Is(err, registry.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer key.Close()
	info, err := key.Stat()
	if err != nil {
		return err
	}
	// A crash immediately after CreateKey can leave an empty staged key.
	// The ownership marker must be the first value written.
	if info.ValueCount != 0 {
		if got, kind, err := key.GetStringValue(sourceOwner); err != nil || kind != registry.SZ || got != id {
			return errForeignSource
		}
	}
	return registry.DeleteKey(parent, name)
}

func cleanupSource(parent registry.Key, id string, hadService bool) error {
	if id != "" {
		if !validSource.MatchString(id) {
			return errForeignSource
		}
		// The random suffix is recorded before creating this transient key.
		if err := cleanupStagedSource(parent, id); err != nil {
			return err
		}
	}
	key, err := registry.OpenKey(parent, serviceName, registry.READ)
	if errors.Is(err, registry.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer key.Close()
	// Legacy installations have no marker. They require a verified SCM
	// service and the full original eventlog.InstallAsEventCreate template.
	if id == "" && !hadService {
		return errForeignSource
	}
	if err := verifySource(key, id); err != nil {
		return err
	}
	return registry.DeleteKey(parent, serviceName)
}
