package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"runtime"
	"time"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

var officialReleases = &http.Client{
	Timeout:       20 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// resolveRelease accepts only structured versions. A cached Panel catalog can never
// authorize a custom repository, archive, checksum, or prerelease on this node.
func resolveRelease(ctx context.Context, client *http.Client, c v1.EngineCommand, arch string) (v1.EngineRelease, error) {
	var zero v1.EngineRelease
	repo, asset, ok := v1.EngineReleaseAsset(c.Name, c.Version, arch)
	if !ok {
		return zero, errors.New("engine_unsupported")
	}
	if seed, ok := v1.EngineReleaseFor(c.Name, c.Version, arch); ok {
		if c.ReleaseSHA256 != seed.SHA256 {
			return zero, errors.New("engine_checksum")
		}
		return seed, nil
	}
	if !v1.ValidEngineReleaseDigest(c.ReleaseSHA256) {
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
	url := "https://github.com/" + repo + "/releases/download/" + tag + "/" + asset
	for _, a := range release.Assets {
		if a.Name == asset && a.URL == url {
			if a.Digest != "sha256:"+c.ReleaseSHA256 {
				return zero, errors.New("engine_checksum")
			}
			return v1.EngineRelease{Name: c.Name, Version: c.Version, Arch: arch, URL: url, SHA256: c.ReleaseSHA256}, nil
		}
	}
	return zero, errors.New("engine_unsupported")
}

func (m *Managed) downloadRelease(ctx context.Context, c v1.EngineCommand, dir string) (string, error) {
	release, err := resolveRelease(ctx, officialReleases, c, runtime.GOARCH)
	if err != nil {
		return "", err
	}
	path, err := m.download(ctx, release, dir)
	if err != nil && err.Error() != "engine_checksum" {
		return "", errors.New("engine_download_failed")
	}
	return path, err
}
