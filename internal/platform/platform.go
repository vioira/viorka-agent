// Package platform identifies the release asset and its local capabilities.
package platform

import (
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
)

// Arch is used both in the version checked by the installer and in system.hello.
// GOARCH alone cannot distinguish the two ARM builds. Never let a hard-float
// build masquerade as a portable soft-float release.
func Arch() string { return assetArch() }

var assetArch = sync.OnceValue(func() string {
	switch runtime.GOARCH {
	case "arm", "mips", "mipsle", "mips64", "mips64le":
		if info, ok := debug.ReadBuildInfo(); ok {
			return buildArch(runtime.GOARCH, info.Settings)
		}
		return runtime.GOARCH + "-unknown"
	}
	return runtime.GOARCH
})

func buildArch(arch string, settings []debug.BuildSetting) string {
	for _, s := range settings {
		switch arch {
		case "arm":
			if s.Key == "GOARM" && (s.Value == "6,softfloat" || s.Value == "7,softfloat") {
				return "armv" + s.Value[:1]
			}
		case "mips", "mipsle":
			if s.Key == "GOMIPS" && s.Value == "softfloat" {
				return arch
			}
		case "mips64", "mips64le":
			if s.Key == "GOMIPS64" && s.Value == "softfloat" {
				return arch
			}
		}
	}
	return arch + "-unknown"
}

func LinuxAsset(arch string) bool {
	switch arch {
	case "amd64", "arm64", "armv6", "armv7", "mips", "mipsle", "mips64", "mips64le":
		return true
	}
	return false
}

func IsDSM() bool { return runtime.GOOS == "linux" && isDSM("/") }

func isDSM(root string) bool {
	present := func(name string) bool {
		for _, dir := range []string{"etc.defaults", "etc"} {
			if info, err := os.Stat(filepath.Join(root, dir, name)); err == nil && info.Mode().IsRegular() {
				return true
			}
		}
		return false
	}
	return present("synoinfo.conf") && present("VERSION")
}

func IsProcd() bool { return runtime.GOOS == "linux" && isProcd("/") }

func isProcd(root string) bool {
	init := filepath.Join(root, "proc", "1")
	if comm, err := os.ReadFile(filepath.Join(init, "comm")); err == nil && strings.TrimSpace(string(comm)) == "procd" {
		return true
	}
	exe, err := os.Readlink(filepath.Join(init, "exe"))
	return err == nil && exe == "/sbin/procd"
}

// SupportsUpdateSupervisor only checks the release platform. The launcher,
// signature key and installed service must also be verified at runtime.
func SupportsUpdateSupervisor() bool {
	return supportsUpdateSupervisor(runtime.GOOS, runtime.GOARCH, IsDSM())
}

func supportsUpdateSupervisor(goos, arch string, dsm bool) bool {
	return goos == "linux" && (arch == "amd64" || arch == "arm64") && !dsm
}

// procd can supervise the Agent, but must never manage proxy engines.
func ProbeOnly() bool {
	return !SupportsUpdateSupervisor() || IsProcd()
}
