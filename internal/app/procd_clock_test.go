//go:build !windows

package app

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestProcdBootClock(t *testing.T) {
	for _, tc := range []struct {
		name        string
		uptime      time.Duration
		clockBehind time.Duration
		syncAfter   time.Duration
		unsupported bool
		cancelAfter time.Duration
		wantDelay   time.Duration
		wantLog     string
	}{
		{name: "already synchronized"},
		{name: "normal restart", uptime: 2 * time.Minute, syncAfter: time.Hour},
		{name: "NTP catches up", syncAfter: 4 * time.Second, wantDelay: 4 * time.Second, wantLog: "waiting"},
		{name: "clock predates executable", clockBehind: 3 * time.Second, wantDelay: 3 * time.Second, wantLog: "waiting"},
		{name: "unsupported kernel", unsupported: true, wantLog: "unavailable"},
		{name: "unsupported with stale clock", unsupported: true, clockBehind: time.Minute, uptime: 115 * time.Second, wantDelay: 5 * time.Second, wantLog: "timed out"},
		{name: "manual clock", uptime: 117 * time.Second, syncAfter: time.Hour, wantDelay: 3 * time.Second, wantLog: "timed out"},
		{name: "service stopped", syncAfter: time.Hour, cancelAfter: 500 * time.Millisecond, wantDelay: 500 * time.Millisecond, wantLog: "waiting"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tc.cancelAfter > 0 {
					time.AfterFunc(tc.cancelAfter, cancel)
				}
				var log strings.Builder
				start := time.Now()
				waitForBootClock(ctx, &log, tc.uptime, start.Add(tc.clockBehind), func() (bool, error) {
					if tc.unsupported {
						return false, errors.ErrUnsupported
					}
					return time.Since(start) >= tc.syncAfter, nil
				})
				if elapsed := time.Since(start); elapsed != tc.wantDelay || !strings.Contains(log.String(), tc.wantLog) {
					t.Fatalf("waited %v, want %v, log %q", elapsed, tc.wantDelay, log.String())
				}
				if tc.wantLog == "" && log.Len() != 0 {
					t.Fatalf("unexpected clock wait: %s", log.String())
				}
			})
		})
	}
}
