package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

type releaseTransport func(*http.Request) (*http.Response, error)

func (rt releaseTransport) RoundTrip(r *http.Request) (*http.Response, error) { return rt(r) }

func mockSingboxUpgradeRelease(t *testing.T, c v1.EngineCommand) v1.EngineCommand {
	t.Helper()
	c.ReleaseSHA256 = strings.Repeat("c", 64)
	previousClient := officialReleases
	t.Cleanup(func() { officialReleases = previousClient })
	repo, asset, _ := HostEnginePlatform().ReleaseAsset(c.Name, c.Version)
	tag := "v" + c.Version
	url := "https://github.com/" + repo + "/releases/download/" + tag + "/" + asset
	officialReleases = &http.Client{Transport: releaseTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/repos/"+repo+"/releases/tags/"+tag {
			t.Fatal(r.URL)
		}
		w := httptest.NewRecorder()
		err := json.NewEncoder(w).Encode(map[string]any{"tag_name": tag, "assets": []map[string]string{{"name": asset, "browser_download_url": url, "digest": "sha256:" + c.ReleaseSHA256}}})
		return w.Result(), err
	})}
	return c
}

func TestDetectEnginePlatform(t *testing.T) {
	const musl = "/lib/ld-musl-aarch64.so.1"
	const glibc = "/lib/ld-linux-aarch64.so.1"
	for _, tc := range []struct {
		name, arch, shell string
		loaders           []string
		wantMusl          bool
	}{
		{"musl", "arm64", musl, []string{musl}, true},
		{"musl with gcompat", "arm64", musl, []string{musl, glibc}, true},
		{"glibc with optional musl", "arm64", glibc, []string{musl, glibc}, false},
		{"glibc only", "arm64", glibc, []string{glibc}, false},
		{"minimal musl", "amd64", "", []string{"/lib/ld-musl-x86_64.so.1"}, true},
		{"foreign musl", "amd64", "", []string{musl}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			for _, loader := range tc.loaders {
				path := filepath.Join(root, loader)
				if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("fixture"), 0755); err != nil {
					t.Fatal(err)
				}
			}
			if tc.shell != "" {
				if err := os.Mkdir(filepath.Join(root, "bin"), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(interpreterFixture(t, root, tc.shell), filepath.Join(root, "bin/sh")); err != nil {
					t.Fatal(err)
				}
			}
			if got := detectEnginePlatform(root, tc.arch); got.Arch != tc.arch || got.Musl != tc.wantMusl {
				t.Fatalf("got platform %+v", got)
			}
		})
	}
}

func TestSingboxReleasePinsSelectExactVariant(t *testing.T) {
	const arch = "arm64"
	native := v1.EnginePlatform{Arch: arch, Musl: true}
	standard := v1.EnginePlatform{Arch: arch}
	for _, version := range []string{v1.EngineMinimumVersion("sing-box"), "1.14.6"} {
		t.Run(version, func(t *testing.T) {
			baseDigest, muslDigest := strings.Repeat("a", 64), strings.Repeat("b", 64)
			var client *http.Client
			if version == v1.EngineMinimumVersion("sing-box") {
				base, haveBase := standard.ReleaseFor("sing-box", version)
				musl, haveMusl := native.ReleaseFor("sing-box", version)
				if !haveBase || !haveMusl || base.SHA256 == musl.SHA256 {
					t.Fatal("expected two distinct embedded digests")
				}
				baseDigest, muslDigest = base.SHA256, musl.SHA256
			} else {
				client = &http.Client{Transport: releaseTransport(func(r *http.Request) (*http.Response, error) {
					tag := "v" + version
					if r.URL.String() != "https://api.github.com/repos/SagerNet/sing-box/releases/tags/"+tag {
						t.Fatal(r.URL)
					}
					var assets []map[string]string
					for _, a := range []struct{ suffix, digest string }{{"", baseDigest}, {"-musl", muslDigest}} {
						name := "sing-box-" + version + "-linux-arm64" + a.suffix + ".tar.gz"
						assets = append(assets, map[string]string{
							"name": name, "digest": "sha256:" + a.digest,
							"browser_download_url": "https://github.com/SagerNet/sing-box/releases/download/" + tag + "/" + name,
						})
					}
					w := httptest.NewRecorder()
					err := json.NewEncoder(w).Encode(map[string]any{"tag_name": tag, "assets": assets})
					return w.Result(), err
				})}
			}
			for _, tc := range []struct {
				name         string
				platform     v1.EnginePlatform
				digest       string
				wantMusl, ok bool
			}{
				{"native musl", native, muslDigest, true, true},
				{"old Panel on musl", native, baseDigest, false, true},
				{"native glibc", standard, baseDigest, false, true},
				{"musl on glibc", standard, muslDigest, false, false},
				{"incorrect pin", native, strings.Repeat("f", 64), false, false},
			} {
				t.Run(tc.name, func(t *testing.T) {
					c := v1.EngineCommand{Name: "sing-box", Version: version, ReleaseSHA256: tc.digest}
					got, err := resolveRelease(t.Context(), client, c, tc.platform)
					if !tc.ok {
						if err == nil || err.Error() != "engine_checksum" {
							t.Fatalf("unexpected result: %+v, %v", got, err)
						}
						return
					}
					if err != nil || got.SHA256 != tc.digest || got.Musl != tc.wantMusl || strings.HasSuffix(got.URL, "-musl.tar.gz") != tc.wantMusl {
						t.Fatalf("unexpected release: %+v, %v", got, err)
					}
				})
			}
		})
	}
}

func TestReleaseResolution(t *testing.T) {
	c := v1.EngineCommand{Name: "realm", Version: "2.10.0", ReleaseSHA256: strings.Repeat("b", 64)}
	url := "https://github.com/zhboner/realm/releases/download/v2.10.0/realm-x86_64-unknown-linux-musl.tar.gz"
	for _, tc := range []struct {
		tag, assetURL, digest string
		pre, ok               bool
	}{
		{"v2.10.0", url, "sha256:" + c.ReleaseSHA256, false, true},
		{"v2.10.0", url, "sha256:" + c.ReleaseSHA256, true, false},
		{"v3.0.0", url, "sha256:" + c.ReleaseSHA256, false, false},
		{"v2.10.0", "https://example.org/realm", "sha256:" + c.ReleaseSHA256, false, false},
		{"v2.10.0", url, "sha256:" + strings.Repeat("0", 64), false, false},
	} {
		client := &http.Client{Transport: releaseTransport(func(r *http.Request) (*http.Response, error) {
			if r.URL.String() != "https://api.github.com/repos/zhboner/realm/releases/tags/v2.10.0" {
				t.Fatalf("unexpected metadata URL %s", r.URL)
			}
			w := httptest.NewRecorder()
			err := json.NewEncoder(w).Encode(map[string]any{"tag_name": tc.tag, "prerelease": tc.pre, "assets": []map[string]string{{"name": "realm-x86_64-unknown-linux-musl.tar.gz", "browser_download_url": tc.assetURL, "digest": tc.digest}}})
			return w.Result(), err
		})}
		result, err := resolveRelease(t.Context(), client, c, v1.EnginePlatform{Arch: "amd64"})
		if (err == nil) != tc.ok || tc.ok && (result.URL != url || result.SHA256 != c.ReleaseSHA256) {
			t.Fatalf("resolve %+v: %+v, %v", tc, result, err)
		}
	}
	c.Version = "3.0.0"
	if _, err := resolveRelease(t.Context(), nil, c, v1.EnginePlatform{Arch: "amd64"}); err == nil {
		t.Fatal("cross-major release accepted")
	}
	c.Version = "2.9.6"
	if _, err := resolveRelease(t.Context(), nil, c, v1.EnginePlatform{Arch: "amd64"}); err == nil {
		t.Fatal("modified seed digest accepted")
	}
}

func TestUpgradeSingbox(t *testing.T) {
	m, dir, c := singboxFixture(t)
	if err := os.Chmod(m.root, 0700); err != nil {
		t.Fatal(err)
	}
	m.supported = func() bool { return true }
	m.run = func(_ context.Context, path string, args ...string) error {
		if path == systemctl() && args[0] == "is-active" {
			return errors.New("inactive")
		}
		return nil
	}
	m.openrc = false
	if err := os.WriteFile(m.unitPath(c.Name), m.unit(c.Name, dir), 0644); err != nil {
		t.Fatal(err)
	}
	m.checkVersion = checkBinaryVersion
	c.Services = nil
	c.Version = "1.14.5"
	oldBinary := []byte("#!/bin/sh\necho 'sing-box version 1.14.5'\n")
	if err := os.WriteFile(filepath.Join(dir, c.Name), oldBinary, 0700); err != nil {
		t.Fatal(err)
	}
	if err := m.save(t.Context(), c.Name, managedState{EngineID: "id", Command: c, Installed: true}); err != nil {
		t.Fatal(err)
	}
	c.Revision++
	c.Version = "1.14.6"
	r, err := m.Execute(t.Context(), "id", "engine.inspect", c)
	if err != nil || r.ErrorCode != "" || r.Version != "1.14.5" {
		t.Fatalf("inspected requested version instead of installed: %+v, %v", r, err)
	}
	c = mockSingboxUpgradeRelease(t, c)
	m.download = func(_ context.Context, _ v1.EngineRelease, dir string, _ string) (string, error) {
		return stageBinaryFixture(dir, oldBinary)
	}
	r, err = m.Execute(t.Context(), "id", "engine.upgrade", c)
	if err != nil || r.ErrorCode != "engine_binary_unusable" {
		t.Fatalf("accepted mislabeled binary %+v, %v", r, err)
	}
	m.download = func(_ context.Context, _ v1.EngineRelease, dir string, _ string) (string, error) {
		return stageBinaryFixture(dir, []byte("#!/bin/sh\necho 'sing-box version 1.14.6'\n"))
	}
	inactive := m.run
	mockSystemdState(m, c.Name, "active")
	var restarts int
	m.run = func(_ context.Context, path string, args ...string) error {
		if path == systemctl() && args[0] == "restart" {
			restarts++
			if restarts == 1 {
				return errors.New("injected restart failure")
			}
		}
		return nil
	}
	r, err = m.Execute(t.Context(), "id", "engine.upgrade", c)
	restored, readErr := os.ReadFile(filepath.Join(dir, c.Name))
	if err != nil || r.ErrorCode != "engine_start_failed" || restarts != 2 || readErr != nil || string(restored) != string(oldBinary) {
		t.Fatalf("did not restore the previous running binary: %+v restarts=%d read=%v", r, restarts, readErr)
	}
	m.run = inactive
	mockSystemdState(m, c.Name, "inactive")
	r, err = m.Execute(t.Context(), "id", "engine.upgrade", c)
	if err != nil || r.ErrorCode != "" || r.Version != "1.14.6" || r.Status != "stopped" {
		t.Fatalf("upgrade %+v, %v", r, err)
	}
	after, err := m.state(c.Name)
	if err != nil || after.Command.Version != c.Version || after.Command.ReleaseSHA256 != "" || after.Command.Revision != c.Revision {
		t.Fatalf("upgrade state %+v %v", after, err)
	}
	c.Revision++
	c.ReleaseSHA256 = ""
	c.Version = "1.14.5"
	r, err = m.Execute(t.Context(), "id", "engine.inspect", c)
	if err != nil || r.ErrorCode != "" || r.Version != "1.14.6" || r.InstalledRevision == nil || *r.InstalledRevision != c.Revision-1 {
		t.Fatalf("inspect %+v, %v", r, err)
	}
	for _, target := range []string{"1.14.4", "1.14.5", "1.14.6", "2.0.0"} {
		c.Version = target
		c.ReleaseSHA256 = strings.Repeat("c", 64)
		r, err = m.Execute(t.Context(), "id", "engine.upgrade", c)
		if err != nil || r.ErrorCode != "engine_unsupported" {
			t.Fatalf("accepted upgrade to %s: %+v, %v", target, r, err)
		}
	}
}

func TestUpgradeStoppedSingboxPreservesSharedUsers(t *testing.T) {
	ctx := t.Context()
	m, dir, _ := stoppedSingboxFixture(t)
	if err := os.Chmod(m.root, 0700); err != nil {
		t.Fatal(err)
	}
	m.openrc, m.supported = false, func() bool { return true }
	m.checkVersion = checkBinaryVersion
	command, grant := sharedSingboxFixture(t, "socks5", "")
	command.RunIntent = "stopped"
	var checked string
	m.run = func(_ context.Context, path string, args ...string) error {
		if path == systemctl() {
			if args[0] != "is-active" {
				t.Fatalf("changed service state while upgrading stopped sing-box: %v", args)
			}
			return errors.New("inactive")
		}
		if args[0] == "check" {
			checked = args[2]
		}
		return nil
	}
	m.readSupervisor = func(_ context.Context, out io.Writer, _ string, _ ...string) error {
		_, err := fmt.Fprintf(out, "ActiveState=inactive\nFragmentPath=%s\nDropInPaths=\nNeedDaemonReload=no\n", m.unitPath("sing-box"))
		return err
	}
	if err := os.WriteFile(m.unitPath("sing-box"), m.managedUnit("sing-box", dir, true), 0644); err != nil {
		t.Fatal(err)
	}
	oldBinary := []byte("#!/bin/sh\necho 'sing-box version " + command.Version + "'\n")
	path := filepath.Join(dir, "sing-box")
	if err := os.WriteFile(path, oldBinary, 0700); err != nil {
		t.Fatal(err)
	}
	generation, err := m.stageSingboxUsers(ctx, dir, command, []singboxGrant{grant})
	if err != nil {
		t.Fatal(err)
	}
	if err := selectSingboxLink(dir, generation); err != nil {
		t.Fatal(err)
	}
	tail := &v1.EngineSingboxCounter{ServiceID: grant.ServiceID, GrantID: "revoked", CredentialVersion: 1, Generation: strings.Repeat("a", 32), Uplink: 123, Downlink: 456}
	record := singboxUserRecord{ServiceID: grant.ServiceID, User: &grant, Version: 2, CredentialVersion: 2}
	record.Meter = counterForUser(record, singboxMeterCounter{Generation: strings.Repeat("b", 32), Uplink: 100, Downlink: 200})
	journal := singboxUserJournal{
		EngineID: "id", Serial: (grant.Mark >> 8) + 1,
		Current: singboxUserConfig{Generation: generation, Command: command, Users: map[string]singboxUserRecord{grant.GrantID: record}},
		Tails:   map[uint32]*v1.EngineSingboxCounter{grant.Mark + 0x100: tail},
	}
	if err := journal.save(ctx, dir); err != nil {
		t.Fatal(err)
	}
	journalPath := filepath.Join(dir, singboxUserFile)
	before, err := os.ReadFile(journalPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.save(ctx, "sing-box", managedState{EngineID: "id", Command: command, Installed: true}); err != nil {
		t.Fatal(err)
	}
	upgrade := mockSingboxUpgradeRelease(t, v1.EngineCommand{Name: "sing-box", Version: "1.14.6", Revision: command.Revision + 1, RunIntent: "stopped"})
	newBinary := []byte("#!/bin/sh\necho 'sing-box version " + upgrade.Version + "'\n")
	m.download = func(_ context.Context, _ v1.EngineRelease, dir string, _ string) (string, error) {
		return stageBinaryFixture(dir, newBinary)
	}
	assertState := func(revision uint64, version string, binary []byte) {
		t.Helper()
		state, err := m.state("sing-box")
		if err != nil || state.Command.Revision != revision || state.Command.Version != version || !state.Command.SingboxMetering || !state.Command.UsesSharedUsers() {
			t.Fatalf("upgrade changed installed configuration: %+v %v", state, err)
		}
		data, err := os.ReadFile(journalPath)
		if err != nil || !bytes.Equal(data, before) {
			t.Fatalf("upgrade changed the user ledger: %v", err)
		}
		data, err = os.ReadFile(path)
		if err != nil || !bytes.Equal(data, binary) {
			t.Fatalf("unexpected installed binary: %v", err)
		}
		if active, err := singboxGeneration(dir); err != nil || active != generation || checked != filepath.Join(dir, generation) {
			t.Fatalf("upgrade did not use the existing generation: active=%s checked=%s error=%v", active, checked, err)
		}
	}
	persistFailure, _ := TrackDiagnostics(ctx, func(stage string) error {
		if stage == "persist_state" {
			return errors.New("injected persistence failure")
		}
		return nil
	})
	result, err := m.Execute(persistFailure, "id", "engine.upgrade", upgrade)
	if err != nil || result.ErrorCode != "engine_io_failed" || result.Status != "stopped" {
		t.Fatalf("upgrade did not roll back after the persistence failure: %+v %v", result, err)
	}
	assertState(command.Revision, command.Version, oldBinary)
	result, err = m.Execute(ctx, "id", "engine.upgrade", upgrade)
	if err != nil || result.ErrorCode != "" || result.Status != "stopped" {
		t.Fatalf("stopped shared sing-box upgrade failed: %+v %v", result, err)
	}
	assertState(upgrade.Revision, upgrade.Version, newBinary)
	assertCurrentBootstrap(t, dir)
}

func TestUnconfirmedServiceStatusBlocksInspectAndUpgrade(t *testing.T) {
	m, dir, c := stoppedSingboxFixture(t)
	m.supported = func() bool { return true }
	if err := os.Chmod(m.root, 0700); err != nil {
		t.Fatal(err)
	}
	c.Services, c.Version = nil, "1.14.5"
	if err := m.save(t.Context(), c.Name, managedState{EngineID: "id", Command: c, Installed: true}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, c.Name), []byte("previous"), 0700); err != nil {
		t.Fatal(err)
	}
	c.Revision++
	c.Version = "1.14.6"
	upgrade := mockSingboxUpgradeRelease(t, c)
	m.run = func(_ context.Context, path string, args ...string) error {
		if path == systemctl() {
			t.Fatalf("unexpected service command: %v", args)
		}
		return nil
	}
	downloads := 0
	m.download = func(_ context.Context, _ v1.EngineRelease, dir string, _ string) (string, error) {
		downloads++
		mockSystemdState(m, c.Name, "activating")
		return stageBinaryFixture(dir, []byte("candidate"))
	}
	for _, status := range []string{"bus error", "activating", "deactivating", "failed", "inactive"} {
		mockSystemdState(m, c.Name, status)
		if status == "bus error" {
			m.readSupervisor = func(context.Context, io.Writer, string, ...string) error { return errors.New("bus unavailable") }
		}
		if status != "inactive" {
			r, err := m.Execute(t.Context(), "id", "engine.inspect", c)
			if err != nil || r.ErrorCode != "engine_result_unknown" || r.Status != "unknown" || r.InstalledRevision != nil {
				t.Fatalf("%s inspection: %+v %v", status, r, err)
			}
		}
		r, err := m.Execute(t.Context(), "id", "engine.upgrade", upgrade)
		if err != nil || r.ErrorCode != "engine_result_unknown" || r.Status != "unknown" {
			t.Fatalf("%s upgrade: %+v %v", status, r, err)
		}
		if (status != "inactive" && downloads != 0) || (status == "inactive" && downloads != 1) {
			t.Fatalf("%s: unexpected download count %d", status, downloads)
		}
		if b, err := os.ReadFile(filepath.Join(dir, c.Name)); err != nil || string(b) != "previous" {
			t.Fatalf("%s: changed installed binary: %v", status, err)
		}
		if st, err := m.state(c.Name); err != nil || st.Command.Version != "1.14.5" || st.Command.Revision != c.Revision-1 {
			t.Fatalf("%s: changed installed state: %v", status, err)
		}
	}
}
