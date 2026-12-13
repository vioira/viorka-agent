package collector

import (
	"context"
	"errors"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/vioira/viorka-agent/internal/config"
)

func TestTCPProbeReconfigureCancelsRound(t *testing.T) {
	initial := &config.TCPProbe{Targets: []string{"one.example:443", "two.example:443"}, TimeoutMS: 1000, Concurrency: 1}
	for _, tc := range []struct {
		name string
		next *config.TCPProbe
	}{
		{"disabled", nil},
		{"targets", &config.TCPProbe{Targets: []string{"new.example:443"}, TimeoutMS: 1000, Concurrency: 1}},
		{"timeout", &config.TCPProbe{Targets: initial.Targets, TimeoutMS: 500, Concurrency: 1}},
		{"concurrency", &config.TCPProbe{Targets: initial.Targets, TimeoutMS: 1000, Concurrency: 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := probeForTest()
				p.Configure(initial)
				// Two targets run serially. Hold the first dial until Configure
				// interrupts it and ensure the second target is never started.
				var dials []context.Context
				p.dial = func(ctx context.Context, _, _ string) (net.Conn, error) {
					dials = append(dials, ctx)
					<-ctx.Done()
					return nil, ctx.Err()
				}
				at := time.Now()
				go func() {
					if batch, err := p.Sample(t.Context(), at); err != nil || batch != nil {
						t.Errorf("superseded round returned %+v, %v", batch, err)
					}
				}()
				synctest.Wait()
				p.Configure(initial)
				if len(dials) != 1 || dials[0].Err() != nil {
					t.Fatal("expected one probe to remain active after identical settings")
				}
				p.Configure(tc.next)
				synctest.Wait()
				if !errors.Is(dials[0].Err(), context.Canceled) {
					t.Fatalf("old dial still active or timed out: %v", dials[0].Err())
				}
				if len(dials) != 1 || p.snapshot.Load() != nil || len(p.histories) != 0 || !p.next.IsZero() || p.stopRound != nil {
					t.Fatal("superseded round continued or left state behind")
				}
				if tc.next != nil {
					p.dial = func(context.Context, string, string) (net.Conn, error) {
						return nil, errors.New("refused")
					}
					batch, err := p.Sample(t.Context(), at)
					if err != nil || batch == nil || len(batch.Targets) != len(tc.next.Targets) || batch.Targets[0].Target != tc.next.Targets[0] {
						t.Fatalf("new configuration was not sampled immediately: %+v, %v", batch, err)
					}
				}
			})
		})
	}
}
