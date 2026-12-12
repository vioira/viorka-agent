package app

import (
	"context"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/vioira/viorka-agent/internal/platform"
	"golang.org/x/sys/unix"
)

func init() { waitForProcdClock = checkProcdClock }

func checkProcdClock(ctx context.Context, log io.Writer) {
	if !platform.IsProcd() {
		return
	}
	var info unix.Sysinfo_t
	if err := unix.Sysinfo(&info); err != nil {
		fmt.Fprintf(log, "procd uptime unavailable (%v), continuing with TLS verification\n", err)
		return
	}
	uptime := time.Duration(info.Uptime) * time.Second
	if uptime >= bootClockWindow {
		return
	}
	// The installed image's timestamp is a local hint for routers without an RTC.
	// Never change the system clock or the time used by TLS.
	var earliest time.Time
	if exe, err := os.Stat("/proc/self/exe"); err == nil {
		earliest = exe.ModTime()
	} else {
		fmt.Fprintf(log, "procd executable timestamp unavailable (%v)\n", err)
	}
	waitForBootClock(ctx, log, uptime, earliest, func() (bool, error) {
		var clock unix.Timex // Modes zero only reads kernel state.
		status, err := unix.Adjtimex(&clock)
		return status != unix.TIME_ERROR && clock.Status&unix.STA_UNSYNC == 0, err
	})
}
