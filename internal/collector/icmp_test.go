package collector

import (
	"context"
	"errors"
	"net"
	"runtime"
	"syscall"
	"testing"
	"time"
)

// Exercise the OS echo socket without requiring an external network target.
func TestICMPEchoLoopback(t *testing.T) {
	for _, ip := range []string{"127.0.0.1", "::1"} {
		t.Run(ip, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			ms, err := echoRTT(ctx, net.IPAddr{IP: net.ParseIP(ip)})
			if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EAFNOSUPPORT) {
				t.Skip(err)
			}
			// A successful Windows loopback echo can finish within one clock tick.
			if err != nil || ms < 0 || (ms == 0 && runtime.GOOS != "windows") {
				t.Fatalf("RTT %f: %v", ms, err)
			}
		})
	}
}
