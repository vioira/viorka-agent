package platform

import (
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"testing"
)

func TestProcdPID1(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "proc", "1")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	for _, comm := range []string{"systemd", "procd-helper", "procd", "init"} {
		if err := os.WriteFile(filepath.Join(dir, "comm"), []byte(comm+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if isProcd(root) != (comm == "procd") {
			t.Fatalf("incorrect procd detection for %q", comm)
		}
	}
	if runtime.GOOS != "windows" {
		if err := os.Symlink("/sbin/procd", filepath.Join(dir, "exe")); err != nil {
			t.Fatal(err)
		}
		if !isProcd(root) {
			t.Fatal("missed PID 1 running procd as init")
		}
	}
}

func TestUpdateSupervisorPlatforms(t *testing.T) {
	for _, arch := range []string{"amd64", "arm64", "arm", "armv6", "armv7", "mips", "mipsle", "mips64", "mips64le", "riscv64"} {
		for _, goos := range []string{"linux", "darwin", "freebsd", "windows"} {
			want := goos == "linux" && (arch == "amd64" || arch == "arm64")
			if supportsUpdateSupervisor(goos, arch, false) != want || supportsUpdateSupervisor(goos, arch, true) {
				t.Fatalf("unexpected update platform %s/%s", goos, arch)
			}
		}
	}
}

func TestLinuxReleaseArchitectures(t *testing.T) {
	for _, tc := range []struct{ arch, key, value, want string }{
		{"arm", "GOARM", "6,softfloat", "armv6"},
		{"arm", "GOARM", "7,softfloat", "armv7"},
		{"mips", "GOMIPS", "softfloat", "mips"},
		{"mipsle", "GOMIPS", "softfloat", "mipsle"},
		{"mips64", "GOMIPS64", "softfloat", "mips64"},
		{"mips64le", "GOMIPS64", "softfloat", "mips64le"},
		{"arm", "GOARM", "7", ""},
		{"arm", "GOARM", "5,softfloat", ""},
		{"mips", "GOMIPS", "hardfloat", ""},
		{"mips64le", "GOMIPS", "softfloat", ""},
		{"mipsle", "", "", ""},
	} {
		got := buildArch(tc.arch, []debug.BuildSetting{{Key: tc.key, Value: tc.value}})
		if LinuxAsset(got) != (tc.want != "") || tc.want != "" && got != tc.want {
			t.Errorf("%+v: got %q", tc, got)
		}
	}
}

func TestDSMRequiresSynologyAndVersionFiles(t *testing.T) {
	root := t.TempDir()
	for _, d := range []string{"etc", "etc.defaults"} {
		if err := os.Mkdir(filepath.Join(root, d), 0755); err != nil {
			t.Fatal(err)
		}
	}
	touch := func(name string) {
		if err := os.WriteFile(filepath.Join(root, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	touch("etc/VERSION")
	if isDSM(root) {
		t.Fatal("VERSION alone identified DSM")
	}
	touch("etc.defaults/synoinfo.conf")
	if !isDSM(root) {
		t.Fatal("DSM markers missed")
	}
}
