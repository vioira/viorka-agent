package runtime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

const openrcHeader = "#!/sbin/openrc-run\n" + unitMarker

// Match install.sh even when the container runtime omits its marker files.
// Linux reserves PID_NS_INIT_INO (0xeffffffc) for the initial PID namespace.
func privatePIDNamespace(root string) bool {
	ns, err := os.Readlink(filepath.Join(root, "proc/1/ns/pid"))
	if err != nil || ns == "pid:[4026531836]" {
		return false
	}
	number, prefix := strings.CutPrefix(ns, "pid:[")
	number, suffix := strings.CutSuffix(number, "]")
	if !prefix || !suffix || number == "" || number[0] == '0' || strings.Trim(number, "0123456789") != "" {
		return false
	}
	self, err := os.Readlink(filepath.Join(root, "proc/self/ns/pid"))
	return err == nil && self == ns
}

// Probe only fixed system paths; do not resolve privileged tools through PATH.
func serviceManager(root string) string {
	directory := func(path string) bool {
		i, err := os.Stat(filepath.Join(root, path))
		return err == nil && i.IsDir()
	}
	executable := func(path string) bool {
		i, err := os.Stat(filepath.Join(root, path))
		return err == nil && i.Mode().IsRegular() && i.Mode().Perm()&0111 != 0
	}
	regular := func(path string) bool {
		info, err := os.Lstat(filepath.Join(root, path))
		return err == nil && info.Mode().IsRegular()
	}
	inContainer := regular("/.dockerenv") || regular("/run/.containerenv") || privatePIDNamespace(root)
	systemdSocket, _ := os.Stat(filepath.Join(root, "/run/systemd/private"))
	if (!inContainer || systemdSocket != nil && systemdSocket.Mode()&os.ModeSocket != 0) && directory("/run/systemd/system") && (executable("/usr/bin/systemctl") || executable("/bin/systemctl")) {
		return "systemd"
	}
	if (!inContainer || regular("/run/openrc/softlevel")) && directory("/run/openrc") {
		for _, path := range []string{"/sbin/openrc-run", "/sbin/rc-service", "/sbin/rc-update", "/sbin/supervise-daemon"} {
			if !executable(path) {
				return ""
			}
		}
		return "openrc"
	}
	if inContainer && supportsPIDFD() {
		return "container"
	}
	return ""
}

func (m *Managed) unitPath(name string) string {
	if m.container {
		return filepath.Join(m.root, name, containerMarker)
	}
	file := "viorka-engine-" + name
	if !m.openrc {
		file += ".service"
	}
	return filepath.Join(m.units, file)
}

func (m *Managed) unitMode() os.FileMode {
	if m.openrc {
		return 0755
	}
	return 0644
}

func (m *Managed) ownsUnit(data []byte) bool {
	header := unitMarker
	if m.openrc {
		header = openrcHeader
	}
	return strings.HasPrefix(string(data), header)
}

func (m *Managed) openrcCtl(ctx context.Context, name, operation string) error {
	service := "viorka-engine-" + name
	switch operation {
	case "daemon-reload":
		// OpenRC reads the service script on every invocation.
		return nil
	case "enable":
		return m.run(ctx, "/sbin/rc-update", "add", service, "default")
	case "disable":
		// rc-update del fails for absent membership. Inspect actual runlevels
		// to make stopping an installed-but-never-started engine idempotent.
		levels, err := os.ReadDir(m.runlevels)
		if err != nil {
			return err
		}
		for _, level := range levels {
			if !level.IsDir() {
				continue
			}
			_, err := os.Lstat(filepath.Join(m.runlevels, level.Name(), service))
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return err
			}
			if err := m.run(ctx, "/sbin/rc-update", "del", service, level.Name()); err != nil {
				return err
			}
		}
		return nil
	case "is-active":
		return m.run(ctx, "/sbin/rc-service", service, "status")
	case "stop":
		return m.run(ctx, "/sbin/rc-service", "--ifstarted", service, "stop")
	case "start", "restart":
		return m.run(ctx, "/sbin/rc-service", service, operation)
	default:
		return errors.New("unsupported OpenRC operation")
	}
}

// A stopped init system may still have its own boot registration. Refuse
// to create a second service for the same engine when switching backends.
func (m *Managed) checkOtherService(name string) error {
	for _, path := range []string{
		filepath.Join(m.hostRoot, "etc/init.d", "viorka-engine-"+name),
		filepath.Join(m.hostRoot, "etc/systemd/system", "viorka-engine-"+name+".service"),
		filepath.Join(m.root, name, containerMarker),
	} {
		if path != m.unitPath(name) {
			if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
				return errors.New("service exists for another init system")
			}
		}
	}
	return nil
}
