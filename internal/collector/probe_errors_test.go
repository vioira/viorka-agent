package collector

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"syscall"
	"testing"
	"time"
)

func TestTCPProbeLocalErrorsPreserveHistory(t *testing.T) {
	p := probeForTest()
	p.settings.Targets = []string{"one.example:443", "two.example:80"}
	p.settings.Concurrency = 1 // The dial stub advances the shared test clock.
	clock := time.Now()
	p.now = func() time.Time { return clock }
	var dialErr error
	p.dial = func(_ context.Context, _, addr string) (net.Conn, error) {
		if addr == "1.1.1.1:80" {
			return nil, context.DeadlineExceeded
		}
		if dialErr != nil {
			return nil, dialErr
		}
		clock = clock.Add(5 * time.Millisecond)
		a, b := net.Pipe()
		b.Close()
		return a, nil
	}
	if _, err := p.Sample(t.Context(), clock); err != nil {
		t.Fatal(err)
	}

	clock = clock.Add(TCPProbeInterval)
	dialErr = &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("socket", probeResourceErrors[0])}
	batch, err := p.Sample(t.Context(), clock)
	if !errors.Is(err, dialErr) || batch == nil || len(batch.Targets) != 1 || batch.Targets[0].Target != "two.example:80" || batch.Targets[0].Loss != 100 {
		t.Fatalf("local error should omit only the affected target: %+v %v", batch, err)
	}

	clock = clock.Add(TCPProbeInterval)
	dialErr = syscall.ECONNREFUSED
	batch, err = p.Sample(t.Context(), clock)
	if err != nil || batch == nil || len(batch.Targets) != 2 || batch.Targets[0].Loss != 50 || batch.Targets[0].Ping != 5 {
		t.Fatalf("expected one success and one refusal after recovery: %+v %v", batch, err)
	}

	clock = clock.Add(TCPProbeWindow)
	p.lookup = func(context.Context, string) ([]net.IPAddr, error) {
		return nil, fmt.Errorf("lookup: %w", probeResourceErrors[1])
	}
	batch, err = p.Sample(t.Context(), clock)
	if !errors.Is(err, probeResourceErrors[1]) || batch != nil || p.Snapshot(clock) != nil || len(p.histories) != 0 {
		t.Fatalf("local DNS error retained stale observations: %+v %v", batch, err)
	}
}

func TestLocalProbeError(t *testing.T) {
	for _, code := range append(probeResourceErrors[:], errICMPSocket) {
		err := fmt.Errorf("wrapped: %w", code)
		if localProbeError(err) != err {
			t.Errorf("lost local error: %v", err)
		}
	}
	for _, err := range []error{context.DeadlineExceeded, syscall.ECONNREFUSED, &net.DNSError{IsNotFound: true}} {
		if localProbeError(err) != nil {
			t.Errorf("network failure counted as local: %v", err)
		}
	}
}
