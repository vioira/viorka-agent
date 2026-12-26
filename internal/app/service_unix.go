//go:build !windows

package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"runtime"
	"syscall"
	"time"

	managed "github.com/vioira/viorka-agent/internal/runtime"
	"github.com/vioira/viorka-agent/internal/updater"
)

func supervise(ctx context.Context, errOut io.Writer) error {
	// On procd, settle the boot clock before evaluating pending deadlines
	// or starting the 25-second trial/rollback health check.
	if waitForProcdClock != nil {
		waitForProcdClock(ctx, errOut)
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	if os.Getenv("VIORKA_CONTAINER_UPDATE") == "1" {
		previous := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(containerLog, nil)))
		defer slog.SetDefault(previous)
	} else if os.Getenv("VIORKA_OPENRC_SYSLOG") == "1" {
		w := &openRCLog{socket: "/dev/log", fallback: "/root/.viorka-agent/openrc-fallback.log", stderr: errOut}
		defer w.Close()
		previous := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(w, nil)))
		defer slog.SetDefault(previous)
	}
	return updater.Supervise(ctx)
}

const containerLog = privateLog("/root/.viorka-agent/container.log")

func runCommand(ctx context.Context, args []string, out, errOut io.Writer) int {
	if args[0] == "run" && waitForProcdClock != nil && !updater.Managed() {
		waitForProcdClock(ctx, errOut)
		if ctx.Err() != nil {
			return 0
		}
	}
	if runtime.GOOS == "linux" && os.Getenv("VIORKA_OPENRC_SYSLOG") == "1" && args[0] == "run" {
		w := &openRCLog{socket: "/dev/log", fallback: "/root/.viorka-agent/openrc-fallback.log", stderr: errOut}
		defer w.Close()
		errOut = w
	}
	if runtime.GOOS == "linux" && args[0] == "run" {
		switch {
		case os.Getenv("VIORKA_CONTAINER_SERVICE") == "1":
			if err := managed.ClaimContainerAgent(false); err != nil {
				fmt.Fprintln(errOut, err)
				return 1
			}
			errOut = containerLog
		case os.Getenv("VIORKA_CONTAINER_UPDATE") == "1":
			errOut = containerLog
		case os.Getenv("VIORKA_CONTAINER_LOG") == "1":
			// Legacy launchers have already acquired the service lease.
			syscall.CloseOnExec(3)
			errOut = containerLog
		}
	}

	if (runtime.GOOS == "darwin" || runtime.GOOS == "freebsd") && args[0] == "run" && os.Getenv("VIORKA_PROBE_SERVICE") == "1" {
		errOut = privateLog("/var/db/viorka-agent/agent.log")
		return connect(ctx, args, out, errOut, func() error {
			_, err := fmt.Fprintln(errOut, "Viorka Agent service initialized")
			return err
		})
	}
	return connect(ctx, args, out, errOut, nil)
}

func platformCommand(args []string, out, errOut io.Writer) int {
	switch args[0] {
	case "container-service", "container-exec":
		if len(args) != 2 {
			return 2
		}
		if args[0] == "container-service" && args[1] == "--supported" {
			if !managed.ContainerSupported() {
				return 1
			}
			fmt.Fprintln(out, "container.service.v1")
			return 0
		}
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		var err error
		if args[0] == "container-exec" {
			err = managed.LaunchContainerService(ctx, args[1])
		} else {
			err = managed.ContainerAgentService(ctx, args[1])
			// The child may die before it can write its first log entry.
			// Only log the controller's error after service ownership checks.
			if errors.Is(err, managed.ErrContainerAgentStart) {
				if _, logErr := fmt.Fprintf(containerLog, "%s %v\n", time.Now().UTC().Format(time.RFC3339), err); logErr != nil {
					fmt.Fprintln(errOut, "cannot write container.log:", logErr)
				}
			}
		}
		if errors.Is(err, managed.ErrContainerStopped) {
			fmt.Fprintln(out, "stopped")
			return 3
		}
		if err != nil {
			fmt.Fprintln(errOut, err)
			return 1
		}
		if args[1] == "status" {
			fmt.Fprintln(out, "running")
		}
		return 0
	case "uninstall-engine":
		if len(args) == 2 && args[1] == "--mode" {
			dirs, err := localEngineDirs()
			if err != nil {
				fmt.Fprintln(errOut, err)
				return 1
			}
			if len(dirs) == 0 {
				fmt.Fprintln(out, "protected")
			} else {
				fmt.Fprintln(out, "managed")
			}
			return 0
		}
		if len(args) == 2 && args[1] == "--supported" {
			fmt.Fprintln(out, "local-uninstall.v1")
			return 0
		}
		if len(args) != 3 || (args[2] != "keep" && args[2] != "purge") {
			return 2
		}
		if err := uninstallLocalEngine(args[1], args[2] == "purge"); err != nil {
			fmt.Fprintln(errOut, err)
			return 1
		}
		return 0
	case "singbox-start":
		if len(args) != 1 || runtime.GOOS != "linux" || os.Geteuid() != 0 {
			return 1
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := managed.LaunchManagedSingbox(ctx); err != nil {
			fmt.Fprintln(errOut, "受管 sing-box 配置或计量恢复失败")
			return 1
		}
		return 0
	case "hy2-hopping":
		if len(args) != 2 || runtime.GOOS != "linux" || os.Geteuid() != 0 {
			return 1
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := managed.RestoreHopping(ctx, args[1]); err != nil {
			fmt.Fprintln(errOut, "Hysteria2 端口跳跃恢复失败")
			return 1
		}
		return 0
	case "realm-admission":
		if len(args) != 1 || runtime.GOOS != "linux" || os.Geteuid() != 0 {
			return 1
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := managed.RestoreRealmAdmission(ctx); err != nil {
			fmt.Fprintln(errOut, "受管 Realm 线路准入恢复失败")
			return 1
		}
		return 0

	}
	return 2
}
