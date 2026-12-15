//go:build darwin || freebsd || windows

package probeinstall

import (
	"context"
	"fmt"
	"io"
	"os"
	"time"
)

func Command(parent context.Context, args []string, out, errOut io.Writer) int {
	opt, err := parse(parent, args, os.Stdin)
	if err != nil {
		fmt.Fprintln(errOut, err)
		return 2
	}
	i, err := nativeInstallation(opt.status)
	if err != nil {
		fmt.Fprintln(errOut, err)
		return 1
	}
	if opt.status {
		status, err := i.registrationStatus()
		if err != nil {
			fmt.Fprintln(errOut, err)
			return 1
		}
		fmt.Fprintln(out, status)
		return 0
	}
	source, err := os.Executable()
	if err == nil {
		ctx, cancel := context.WithTimeout(parent, 2*time.Minute)
		defer cancel()
		err = i.apply(ctx, source, opt)
	}
	if err != nil {
		fmt.Fprintln(errOut, err)
		return 1
	}
	if opt.uninstall {
		fmt.Fprintln(out, "Probe removed. Configuration, identity and traffic retained in", i.dir)
	} else {
		fmt.Fprintln(out, "Viorka Agent service started in", i.dir)
	}
	return 0
}

func waitFor(ctx context.Context, check func() (bool, error)) error {
	ctx, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	for {
		ok, err := check()
		if err != nil || ok {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}
