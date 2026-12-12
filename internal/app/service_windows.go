package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/eventlog"
)

const serviceName = "ViorkaAgent"

func supervise(context.Context, io.Writer) error { return errors.ErrUnsupported }

func watchDSMStop(context.Context, func(), io.Writer, int) error { return errors.ErrUnsupported }

func runCommand(ctx context.Context, args []string, out, errOut io.Writer) int {
	return connect(ctx, args, out, errOut, nil)
}

func platformCommand(args []string, _, errOut io.Writer) int {
	if len(args) != 3 || args[0] != "windows-service" || args[1] != "--config" || args[2] == "" {
		return 2
	}
	if err := svc.Run(serviceName, windowsService{args[2]}); err != nil {
		fmt.Fprintln(errOut, err)
		return 1
	}
	return 0
}

type serviceLog struct{ *eventlog.Log }

func (l serviceLog) Write(p []byte) (int, error) {
	msg := strings.TrimSpace(string(p))
	var err error
	if strings.Contains(msg, "level=ERROR") {
		err = l.Error(1, msg)
	} else {
		err = l.Info(1, msg)
	}
	if err != nil {
		return 0, err
	}
	return len(p), nil
}

type windowsService struct{ config string }

func (s windowsService) Execute(_ []string, requests <-chan svc.ChangeRequest, changes chan<- svc.Status) (bool, uint32) {
	changes <- svc.Status{State: svc.StartPending, WaitHint: 15000}
	log, err := eventlog.Open(serviceName)
	if err != nil {
		return true, 1
	}
	defer log.Close()
	return handleService(requests, changes, func(ctx context.Context, ready func() error) int {
		return connect(ctx, []string{"run", "--config", s.config}, io.Discard, serviceLog{log}, ready)
	})
}

func handleService(requests <-chan svc.ChangeRequest, changes chan<- svc.Status, run func(context.Context, func() error) int) (bool, uint32) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan int, 1)
	ready := make(chan struct{})
	go func() { done <- run(ctx, func() error { close(ready); return nil }) }()
	select {
	case code := <-done:
		return code != 0, uint32(code)
	case <-ready:
	case <-time.After(14 * time.Second):
		return true, 1
	}
	status := svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
	changes <- status
	for {
		select {
		case code := <-done:
			return code != 0, uint32(code)
		case r, ok := <-requests:
			if !ok || r.Cmd == svc.Stop || r.Cmd == svc.Shutdown {
				changes <- svc.Status{State: svc.StopPending, WaitHint: 30000}
				cancel()
				select {
				case code := <-done:
					return code != 0, uint32(code)
				case <-time.After(29 * time.Second):
					return true, 1
				}
			}
			if r.Cmd == svc.Interrogate {
				changes <- status
			}
		}
	}
}
