// Package collector implements safe local node inventory and bounded Linux host metrics.
package collector

import (
	"runtime"

	"github.com/vioira/viorka-agent/internal/platform"
)

type SystemInfo struct {
	GOOS      string `json:"os"`
	GOARCH    string `json:"arch"`
	GoVersion string `json:"go_version"`
}

func Inspect() SystemInfo {
	return SystemInfo{GOOS: runtime.GOOS, GOARCH: platform.Arch(), GoVersion: runtime.Version()}
}
