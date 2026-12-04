package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

type releaseTransport func(*http.Request) (*http.Response, error)

func (rt releaseTransport) RoundTrip(r *http.Request) (*http.Response, error) { return rt(r) }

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
		result, err := resolveRelease(t.Context(), client, c, "amd64")
		if (err == nil) != tc.ok || tc.ok && (result.URL != url || result.SHA256 != c.ReleaseSHA256) {
			t.Fatalf("resolve %+v: %+v, %v", tc, result, err)
		}
	}
	c.Version = "3.0.0"
	if _, err := resolveRelease(t.Context(), nil, c, "amd64"); err == nil {
		t.Fatal("cross-major release accepted")
	}
	c.Version = "2.9.6"
	if _, err := resolveRelease(t.Context(), nil, c, "amd64"); err == nil {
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
	c.ReleaseSHA256 = strings.Repeat("c", 64)
	previousClient := officialReleases
	t.Cleanup(func() { officialReleases = previousClient })
	repo, asset, _ := v1.EngineReleaseAsset(c.Name, c.Version, runtime.GOARCH)
	url := "https://github.com/" + repo + "/releases/download/v" + c.Version + "/" + asset
	officialReleases = &http.Client{Transport: releaseTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/repos/"+repo+"/releases/tags/v1.14.6" {
			t.Fatal(r.URL)
		}
		w := httptest.NewRecorder()
		err := json.NewEncoder(w).Encode(map[string]any{"tag_name": "v1.14.6", "assets": []map[string]string{{"name": asset, "browser_download_url": url, "digest": "sha256:" + strings.Repeat("c", 64)}}})
		return w.Result(), err
	})}
	m.download = func(_ context.Context, _ v1.EngineRelease, dir string) (string, error) {
		return stageBinaryFixture(dir, oldBinary)
	}
	r, err = m.Execute(t.Context(), "id", "engine.upgrade", c)
	if err != nil || r.ErrorCode != "engine_binary_unusable" {
		t.Fatalf("accepted mislabeled binary %+v, %v", r, err)
	}
	m.download = func(_ context.Context, _ v1.EngineRelease, dir string) (string, error) {
		return stageBinaryFixture(dir, []byte("#!/bin/sh\necho 'sing-box version 1.14.6'\n"))
	}
	inactive := m.run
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
