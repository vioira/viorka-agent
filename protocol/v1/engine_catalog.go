package v1

import (
	"cmp"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"
)

//go:embed engine-releases.json
var engineReleasesJSON string

const EngineMuslCapability = "engine.release.musl.v1"

// EnginePlatform identifies the Linux userspace reported by the node.
type EnginePlatform struct {
	Arch string
	Musl bool
}

// Xray's Linux build and Realm's static musl build serve both userspaces.
// Only sing-box publishes a separate musl asset used by the catalog.
func (p EnginePlatform) UsesMuslAsset(name string) bool {
	return p.Musl && name == "sing-box"
}

// EngineRelease describes one official architecture and build variant.
type EngineRelease struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	Arch    string `json:"arch"`
	Musl    bool   `json:"musl,omitempty"`
	URL     string `json:"url"`
	SHA256  string `json:"sha256"`
}

var engineReleases = func() []EngineRelease {
	var seeds []EngineRelease
	if err := json.Unmarshal([]byte(engineReleasesJSON), &seeds); err != nil {
		panic(err)
	}
	return seeds
}()

func EngineReleaseFor(name, version, arch string) (EngineRelease, bool) {
	return (EnginePlatform{Arch: arch}).ReleaseFor(name, version)
}

func (p EnginePlatform) ReleaseFor(name, version string) (EngineRelease, bool) {
	for _, r := range engineReleases {
		if r.Name == name && r.Version == version && r.Arch == p.Arch && r.Musl == p.UsesMuslAsset(name) {
			return r, true
		}
	}
	return EngineRelease{}, false
}

func EngineMinimumVersion(name string) string {
	switch name {
	case "sing-box":
		return "1.14.5"
	case "xray":
		return "26.10.31"
	case "realm":
		return "2.9.6"
	}
	return ""
}

// Stable versions have three canonical decimal components, without a tag prefix,
// leading zeroes, build metadata or prerelease suffixes.
func engineVersionParts(version string) ([3]int, bool) {
	var parts [3]int
	for i := range parts {
		part, rest, ok := strings.Cut(version, ".")
		if ok != (i < 2) || len(part) == 0 || len(part) > 9 || len(part) > 1 && part[0] == '0' {
			return parts, false
		}
		for _, c := range part {
			if c < '0' || c > '9' {
				return parts, false
			}
		}
		parts[i], _ = strconv.Atoi(part)
		version = rest
	}
	return parts, true
}

// CompareEngineVersions orders valid stable versions numerically.
func CompareEngineVersions(a, b string) int {
	x, _ := engineVersionParts(a)
	y, _ := engineVersionParts(b)
	for i := range x {
		if n := cmp.Compare(x[i], y[i]); n != 0 {
			return n
		}
	}
	return 0
}

func EngineVersionSupported(name, version string) bool {
	minimum := EngineMinimumVersion(name)
	v, ok := engineVersionParts(version)
	floor, known := engineVersionParts(minimum)
	return ok && known && v[0] == floor[0] && CompareEngineVersions(version, minimum) >= 0
}

// EngineReleaseAsset derives trusted upstream coordinates; neither the repository
// nor the filename is accepted from an installation request.
func EngineReleaseAsset(name, version, arch string) (repo, asset string, ok bool) {
	return (EnginePlatform{Arch: arch}).ReleaseAsset(name, version)
}

func (p EnginePlatform) ReleaseAsset(name, version string) (repo, asset string, ok bool) {
	arch := p.Arch
	if !EngineVersionSupported(name, version) || arch != "amd64" && arch != "arm64" {
		return "", "", false
	}
	switch name {
	case "sing-box":
		suffix := ".tar.gz"
		if p.UsesMuslAsset(name) {
			suffix = "-musl.tar.gz"
		}
		return "SagerNet/sing-box", "sing-box-" + version + "-linux-" + arch + suffix, true
	case "xray":
		if arch == "amd64" {
			return "XTLS/Xray-core", "Xray-linux-64.zip", true
		}
		return "XTLS/Xray-core", "Xray-linux-arm64-v8a.zip", true
	case "realm":
		if arch == "amd64" {
			return "zhboner/realm", "realm-x86_64-unknown-linux-musl.tar.gz", true
		}
		return "zhboner/realm", "realm-aarch64-unknown-linux-musl.tar.gz", true
	}
	return "", "", false
}

func ValidEngineReleaseDigest(digest string) bool {
	if len(digest) != 64 || strings.ToLower(digest) != digest {
		return false
	}
	_, err := hex.DecodeString(digest)
	return err == nil
}
