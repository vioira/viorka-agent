package app

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"github.com/vioira/viorka-agent/internal/connection"
	"github.com/vioira/viorka-agent/internal/platform"
	managed "github.com/vioira/viorka-agent/internal/runtime"
	"github.com/vioira/viorka-agent/internal/state"
	"github.com/vioira/viorka-agent/internal/updater"
	"github.com/vioira/viorka-agent/internal/version"
	v1 "github.com/vioira/viorka-agent/protocol/v1"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/vioira/viorka-agent/internal/config"
)

const Version = version.Version

const enterManagedUpdate = 75

// Main executes the small set of commands that are actually implemented.
func Main(args []string, out, errOut io.Writer) int {
	if len(args) == 0 {
		usage(out)
		return 0
	}
	if runtime.GOOS == "linux" && os.Getenv("VIORKA_OPENRC_SYSLOG") == "1" && (args[0] == "run" || (args[0] == "update-supervisor" && len(args) == 1)) {
		w := &openRCLog{socket: "/dev/log", fallback: "/root/.viorka-agent/openrc-fallback.log", stderr: errOut}
		defer w.Close()
		errOut = w
		if args[0] == "update-supervisor" {
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(w, nil)))
			defer slog.SetDefault(previous)
		}
	}
	if runtime.GOOS == "linux" && args[0] == "run" && os.Getenv("VIORKA_CONTAINER_LOG") == "1" {
		syscall.CloseOnExec(3) // Keep the service lease out of subsequent child execs.
		errOut = privateLog("/root/.viorka-agent/container.log")
	}
	if platform.ProbeOnly() {
		switch args[0] {
		case "uninstall-engine", "singbox-start", "realm-admission", "container-service", "container-exec":
			fmt.Fprintln(errOut, "此平台仅支持纯探针，无法管理引擎或容器服务。")
			return 1
		case "update-supervisor":
			fmt.Fprintln(errOut, "此平台不支持远程更新，请使用安装器更新。")
			return 2
		}
	}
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
	case "version":
		if len(args) == 2 && args[1] == "--dsm-stop" && runtime.GOOS == "linux" {
			fmt.Fprintln(out, "dsm.stop.v1")
			return 0
		}
		if len(args) == 2 && args[1] == "--openrc-syslog" {
			fmt.Fprintln(out, "openrc.syslog.v1")
			return 0
		}
		fmt.Fprintf(out, "viorka-agent %s (%s/%s)\n", Version, runtime.GOOS, platform.Arch())
		return 0
	case "update-supervisor":
		if len(args) == 2 && args[1] == "--delivery" && updater.SignedBuild() {
			fmt.Fprintln(out, v1.UpdateDeliveryCapability)
			return 0
		}
		if len(args) == 2 && args[1] == "--supported" && updater.SignedBuild() {
			fmt.Fprintln(out, "agent.update.v1")
			return 0
		}
		if len(args) != 1 {
			return 2
		}
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		if err := updater.Supervise(ctx); err != nil {
			fmt.Fprintln(errOut, err)
			return 1
		}
		return 0
	case "update-check":
		return updateCheck(args[1:], out, errOut)
	case "doctor":
		return doctor(args[1:], out, errOut)
	case "config-check":
		flags := flag.NewFlagSet("config-check", flag.ContinueOnError)
		flags.SetOutput(errOut)
		path := flags.String("config", "", "local JSON config (default ~/.viorka-agent/agent.json)")
		registrationStatus := flags.Bool("registration-status", false, "also check local identity and print registered or needs-registration")
		requireProbeOnly := flags.Bool("require-probe-only", false, "require probe_only=true in the local config")
		if err := flags.Parse(args[1:]); err != nil || flags.NArg() != 0 {
			return 2
		}
		cfg, err := loadConfig(*path)
		if err != nil {
			fmt.Fprintf(errOut, "invalid configuration: %v\n", err)
			return 2
		}
		if *requireProbeOnly && !cfg.ProbeOnly {
			fmt.Fprintln(errOut, "invalid configuration: probe_only must be true")
			return 2
		}
		if *registrationStatus {
			return checkRegistration(cfg, out, errOut)
		}
		fmt.Fprintln(out, "configuration format OK (connection not attempted)")
		return 0
	case "run", "register":
		code := connect(args, out, errOut)
		if code == enterManagedUpdate {
			if err := updater.EnterUpdate(); err != nil {
				fmt.Fprintln(errOut, err)
				return 1
			}
		}
		return code
	case "help", "-h", "--help":
		usage(out)
		return 0
	default:
		fmt.Fprintf(errOut, "unknown command: %s\n", args[0])
		usage(errOut)
		return 2
	}
}

func usage(w io.Writer) {
	fmt.Fprintln(w, "Usage: viorka-agent [version|container-service start|stop|restart|status|update-check [--prerelease] [--config PATH]|doctor [--public-ip] [--panel --config PATH]|config-check --config PATH [--registration-status] [--require-probe-only]|register --config PATH --token-stdin [--name NAME] [--replace-node ID [--panel-origin URL]]|run --config PATH|help]")
	fmt.Fprintln(w, "M0 supports enrollment, WSS and read-only node.inspect tasks.")
}

func connect(args []string, out, errOut io.Writer) int {
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	flags.SetOutput(errOut)
	path := flags.String("config", "", "local JSON config (default ~/.viorka-agent/agent.json)")
	name := flags.String("name", "", "node display name for batch registration; defaults to hostname")
	replaceNode := flags.String("replace-node", "", "explicitly replace identity for this node; preserves local state")
	origin := flags.String("panel-origin", "", "HTTPS Panel origin for explicit node replacement")
	tokenStdin := flags.Bool("token-stdin", false, "read registration token from standard input")
	if err := flags.Parse(args[1:]); err != nil {
		return 2
	}
	if flags.NArg() != 0 || (*origin != "" && *replaceNode == "") || (args[0] != "register" && *replaceNode != "") || (args[0] != "register" && *name != "") || (*replaceNode != "" && *name != "") || (args[0] == "run" && *tokenStdin) {
		return 2
	}
	cfg, err := loadConfig(*path)
	if err != nil {
		fmt.Fprintln(errOut, err)
		return 2
	}
	store, err := state.Open(cfg.StateDir)
	if err != nil {
		fmt.Fprintln(errOut, err)
		return 1
	}
	defer store.Close()
	client, err := connection.New(cfg, store)
	if err != nil {
		fmt.Fprintln(errOut, err)
		return 1
	}
	defer client.Close()
	client.SetLogOutput(errOut)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if args[0] == "run" && os.Getenv("VIORKA_DSM_SERVICE") == "1" {
		if !cfg.ProbeOnly {
			fmt.Fprintln(errOut, "DSM service requires probe_only")
			return 2
		}
		if err := watchDSMStop(ctx, stop, errOut, 3); err != nil {
			fmt.Fprintln(errOut, err)
			return 1
		}
	}
	if args[0] == "register" {
		if !*tokenStdin {
			fmt.Fprintln(errOut, "register requires --token-stdin")
			return 2
		}
		var b []byte
		b, err = io.ReadAll(io.LimitReader(os.Stdin, 130))
		if err == nil {
			token := strings.TrimSpace(string(b))
			if len(token) != 64 {
				err = fmt.Errorf("invalid enrollment token length")
			} else {
				if *replaceNode != "" {
					err = client.Reenroll(ctx, token, *replaceNode, *origin)
				} else {
					err = client.Register(ctx, token, *name)
				}
			}
		}
	} else {
		err = client.Run(ctx)
	}
	if err != nil {
		fmt.Fprintln(errOut, err)
		if errors.Is(err, connection.ErrUpdatePending) && ctx.Err() == nil {
			return enterManagedUpdate
		}
		if args[0] == "run" && connection.IsUnauthorized(err) {
			return 77
		}
		return 1
	}
	if args[0] == "register" {
		fmt.Fprintln(out, "identity registered and saved")
	}
	return 0
}

func checkRegistration(cfg config.Local, out, errOut io.Writer) int {
	store, err := state.Open(cfg.StateDir)
	if err != nil {
		fmt.Fprintf(errOut, "check local registration: %v\n", err)
		return 1
	}
	defer store.Close()
	registered, err := store.Registered(cfg.PanelURL)
	if err != nil {
		fmt.Fprintf(errOut, "check local registration: %v\n", err)
		return 1
	}
	if registered {
		fmt.Fprintln(out, "registered")
	} else {
		fmt.Fprintln(out, "needs-registration")
	}
	return 0
}

// loadConfig resolves the default only when no explicit config path was supplied.
func loadConfig(path string) (config.Local, error) {
	if path == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return config.Local{}, fmt.Errorf("resolve config home: %w", err)
		}
		path = filepath.Join(home, ".viorka-agent", "agent.json")
	}
	cfg, err := config.LoadFile(path)
	if err == nil && platform.ProbeOnly() && !cfg.ProbeOnly {
		return config.Local{}, errors.New("此平台仅支持纯探针，请设置 probe_only=true 并移除 engine 和 engine_session_limits")
	}
	return cfg, err
}
