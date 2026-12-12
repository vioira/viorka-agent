//go:build darwin || freebsd || windows

package app

import "github.com/vioira/viorka-agent/internal/probeinstall"

func init() { probeInstaller = probeinstall.Command }
