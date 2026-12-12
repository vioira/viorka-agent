//go:build !windows

package app

import (
	"context"
	"fmt"
	"io"
	"time"
)

var waitForProcdClock func(context.Context, io.Writer)

const bootClockWindow = 2 * time.Minute

// Wait only before the first connection. A missing time service must not block
// a manually set clock indefinitely. TLS still validates the actual wall time.
func waitForBootClock(ctx context.Context, log io.Writer, uptime time.Duration, earliest time.Time, synced func() (bool, error)) {
	if ctx.Err() != nil || uptime < 0 || uptime >= bootClockWindow {
		return
	}
	// The timer uses monotonic time, so wall-clock corrections cannot extend it.
	deadline := time.NewTimer(bootClockWindow - uptime)
	defer deadline.Stop()
	ready := func() bool {
		if time.Now().Before(earliest) {
			return false
		}
		ok, err := synced()
		if err != nil {
			fmt.Fprintf(log, "procd clock status unavailable (%v), continuing with TLS verification\n", err)
			return true
		}
		return ok
	}
	if ready() {
		return
	}
	fmt.Fprintln(log, "procd waiting for clock synchronization before connecting to Panel")
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-deadline.C:
			fmt.Fprintln(log, "procd clock wait timed out, continuing with TLS verification")
			return
		case <-tick.C:
			if ready() {
				return
			}
		}
	}
}
