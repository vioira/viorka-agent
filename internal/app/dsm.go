//go:build !windows

package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"
	"time"
)

// Older DSM kernels do not have pidfds. The rc.d script passes a private
// read/write FIFO on fd 3 instead. Only the Agent holding it stops, even if
// its PID is reused. Cancellation follows the same path as SIGTERM.
func watchDSMStop(ctx context.Context, stop func(), log io.Writer, fd int) error {
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		return fmt.Errorf("DSM stop pipe: %w", err)
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFIFO || st.Mode&0777 != 0600 || st.Nlink != 1 || int(st.Uid) != os.Geteuid() {
		return errors.New("unsafe DSM stop pipe")
	}
	syscall.CloseOnExec(fd)
	// Register with the Go poller so Close interrupts the read on normal exit.
	if err := syscall.SetNonblock(fd, true); err != nil {
		return fmt.Errorf("DSM non-blocking stop pipe: %w", err)
	}
	f := os.NewFile(uintptr(fd), "DSM stop pipe")
	if err := f.SetReadDeadline(time.Time{}); err != nil {
		f.Close()
		return fmt.Errorf("DSM stop pipe polling: %w", err)
	}
	closeOnExit := context.AfterFunc(ctx, func() { f.Close() })
	go func() {
		defer closeOnExit()
		defer f.Close()
		var b [1]byte
		_, err := f.Read(b[:])
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			fmt.Fprintf(log, "DSM stop pipe: %v\n", err)
		}
		stop()
	}()
	return nil
}
