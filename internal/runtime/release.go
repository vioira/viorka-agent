package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"time"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

var officialReleases = &http.Client{
	Timeout:       20 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// HostEnginePlatform is used both by system.hello and by local release resolution.
func HostEnginePlatform() v1.EnginePlatform {
	return detectEnginePlatform("/", runtime.GOARCH)
}

func detectEnginePlatform(root, arch string) v1.EnginePlatform {
	platform := v1.EnginePlatform{Arch: arch}
	var musl string
	switch arch {
	case "arm64":
		musl = "/lib/ld-musl-aarch64.so.1"
	case "amd64":
		musl = "/lib/ld-musl-x86_64.so.1"
	default:
		return platform
	}
	info, err := os.Stat(filepath.Join(root, musl))
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
		return platform
	}
	// A glibc system can have musl installed, and gcompat provides a glibc
	// loader on musl. The distro shell identifies the native libc in both cases.
	// With a static or absent shell, prefer the available musl loader.
	loader, _ := elfInterpreter(filepath.Join(root, "bin/sh"))
	platform.Musl = loader == "" || filepath.Base(loader) == filepath.Base(musl)
	return platform
}

// resolveRelease accepts only structured versions. A cached Panel catalog can never
// authorize a custom repository, archive, checksum, or prerelease on this node.
func resolveRelease(ctx context.Context, client *http.Client, c v1.EngineCommand, platform v1.EnginePlatform) (v1.EngineRelease, error) {
	var zero v1.EngineRelease
	platforms := []v1.EnginePlatform{platform}
	if platform.UsesMuslAsset(c.Name) {
		// A task queued before the Panel learned the node's libc can pin the
		// default asset. Only its exact official digest authorizes that archive.
		platforms = append(platforms, v1.EnginePlatform{Arch: platform.Arch})
	}
	var repo string
	type releaseAsset struct {
		name string
		musl bool
	}
	var assets []releaseAsset
	for _, candidate := range platforms {
		source, asset, ok := candidate.ReleaseAsset(c.Name, c.Version)
		if !ok {
			return zero, errors.New("engine_unsupported")
		}
		if seed, ok := candidate.ReleaseFor(c.Name, c.Version); ok {
			if c.ReleaseSHA256 == seed.SHA256 {
				return seed, nil
			}
			continue
		}
		repo = source
		assets = append(assets, releaseAsset{name: asset, musl: candidate.UsesMuslAsset(c.Name)})
	}
	if len(assets) == 0 || !v1.ValidEngineReleaseDigest(c.ReleaseSHA256) {
		return zero, errors.New("engine_checksum")
	}
	tag := "v" + c.Version
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.github.com/repos/"+repo+"/releases/tags/"+tag, nil)
	if err != nil {
		return zero, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return zero, errors.New("engine_download_failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return zero, errors.New("engine_download_failed")
	}
	const maxMetadata = 4 << 20
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxMetadata+1))
	if err != nil || len(b) > maxMetadata {
		return zero, errors.New("engine_download_failed")
	}
	var release struct {
		Tag        string `json:"tag_name"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
		Assets     []struct {
			Name   string `json:"name"`
			Digest string `json:"digest"`
			URL    string `json:"browser_download_url"`
		} `json:"assets"`
	}
	if json.Unmarshal(b, &release) != nil || release.Tag != tag || release.Draft || release.Prerelease {
		return zero, errors.New("engine_unsupported")
	}
	failure := "engine_unsupported"
	for _, asset := range assets {
		url := "https://github.com/" + repo + "/releases/download/" + tag + "/" + asset.name
		for _, a := range release.Assets {
			if a.Name != asset.name || a.URL != url {
				continue
			}
			if a.Digest == "sha256:"+c.ReleaseSHA256 {
				return v1.EngineRelease{Name: c.Name, Version: c.Version, Arch: platform.Arch, Musl: asset.musl, URL: url, SHA256: c.ReleaseSHA256}, nil
			}
			failure = "engine_checksum"
		}
	}
	return zero, errors.New(failure)
}

func (m *Managed) downloadRelease(ctx context.Context, c v1.EngineCommand, dir string) (string, error) {
	release, err := resolveRelease(ctx, officialReleases, c, HostEnginePlatform())
	if err != nil {
		return "", err
	}
	path, err := m.download(ctx, release, dir, c.ReleaseProxy)
	if err != nil && err.Error() != "engine_checksum" {
		return "", errors.New("engine_download_failed")
	}
	return path, err
}
