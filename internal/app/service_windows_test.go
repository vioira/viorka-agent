package app

import (
	"context"
	"testing"
	"time"

	"golang.org/x/sys/windows/svc"
)

func TestSCMGracefulStop(t *testing.T) {
	for _, cmd := range []svc.Cmd{svc.Stop, svc.Shutdown} {
		requests := make(chan svc.ChangeRequest, 2)
		changes := make(chan svc.Status, 3)
		drained := false
		requests <- svc.ChangeRequest{Cmd: svc.Interrogate}
		requests <- svc.ChangeRequest{Cmd: cmd}
		_, code := handleService(requests, changes, func(ctx context.Context, ready func() error) int {
			if err := ready(); err != nil {
				return 1
			}
			select {
			case <-ctx.Done():
				drained = true
				return 0
			case <-time.After(time.Second):
				return 1
			}
		})
		if code != 0 || !drained || (<-changes).State != svc.Running || (<-changes).State != svc.Running || (<-changes).State != svc.StopPending {
			t.Fatal("shutdown was not drained")
		}
	}
}

func TestSCMInvalidStateNeverRunning(t *testing.T) {
	changes := make(chan svc.Status, 2)
	_, code := handleService(make(chan svc.ChangeRequest), changes, func(context.Context, func() error) int { return 2 })
	if code != 2 || len(changes) != 0 {
		t.Fatal("reported service ready after preflight failure")
	}
}
