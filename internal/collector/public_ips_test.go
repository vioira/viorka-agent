package collector

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vioira/viorka-agent/internal/network"
)

func TestPublicIPSharedColdStart(t *testing.T) {
	ips := NewPublicIPs()
	var calls atomic.Int32
	start, release := make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	ips.lookup = func(ctx context.Context, v4 bool) (string, error) {
		calls.Add(1)
		if v4 {
			close(start)
			select {
			case <-release:
			case <-ctx.Done():
				return "", ctx.Err()
			}
			return "8.8.8.8", nil
		}
		return "2606:4700:4700::1111", nil
	}
	assets := NewInventory(ips)
	telemetry := NewTelemetryPublicIP(ips)
	assetAt := make(chan time.Time, 1)
	go func() { assetAt <- assets.Sample(ctx).SampledAt }()
	select {
	case <-start:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	// Canceling a second observer must leave the first probe intact.
	wait, stop := context.WithTimeout(ctx, time.Millisecond)
	defer stop()
	if value := ips.family(wait, time.Now(), true); value.value != "" || wait.Err() == nil {
		t.Fatal(value, wait.Err())
	}
	close(release)
	at := time.Now().Add(time.Second)
	group, err := telemetry.Sample(ctx, at)
	if err != nil {
		t.Fatal(err)
	}
	if sampled := <-assetAt; calls.Load() != 2 || group.Ipv4 != "8.8.8.8" || group.Ipv6 == "" || !group.SampledAt.Equal(sampled) || !sampled.Before(at) {
		t.Fatalf("calls=%d, asset=%s, telemetry=%+v", calls.Load(), sampled, group)
	}
}

func TestPublicIPBudgetWaitDoesNotCacheFailure(t *testing.T) {
	budget := network.NewProbeBudget(1)
	if !budget.TryAcquire() {
		t.Fatal("initial slot unavailable")
	}
	p := NewPublicIPs().WithBudget(budget)
	calls := 0
	p.lookup = func(context.Context, bool) (string, error) {
		calls++
		return "8.8.8.8", nil
	}
	at := time.Now()
	ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
	defer cancel()
	if got := p.family(ctx, at, true); got.value != "" || calls != 0 {
		t.Fatalf("lookup ran while the budget was exhausted: %+v", got)
	}
	budget.Release()
	if got := p.family(t.Context(), at, true); got.value != "8.8.8.8" || calls != 1 {
		t.Fatalf("budget wait was cached as a network failure: %+v", got)
	}
	if !budget.TryAcquire() {
		t.Fatal("public IP lookup leaked its diagnostic slot")
	}
	budget.Release()
}

func TestPublicIPNegativeBackoffIsPerFamily(t *testing.T) {
	p := NewPublicIPs()
	v4Calls, v6Calls := 0, 0
	p.lookup = func(_ context.Context, ipv4 bool) (string, error) {
		if ipv4 {
			v4Calls++
			return "8.8.8.8", nil
		}
		v6Calls++
		if v6Calls < 3 {
			return "", errors.New("no route")
		}
		return "2606:4700:4700::1111", nil
	}
	at := time.Now()
	for i, minute := range []int{0, 6, 12, 18} {
		now := at.Add(time.Duration(minute) * time.Minute)
		v4, v6, sampled := p.sample(t.Context(), now)
		if v4 == "" || !sampled.Equal(now) || v4Calls != i+1 || (v6 != "") != (i == 3) {
			t.Fatal(i, v4, v6, sampled, v4Calls, v6Calls)
		}
		if i == 2 && v6Calls != 2 {
			t.Fatalf("failed family rechecked during backoff: %d", v6Calls)
		}
	}
	if v6Calls != 3 {
		t.Fatal(v6Calls)
	}
}
