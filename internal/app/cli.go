package app

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"syscall"

	"github.com/vioira/viorka-agent/internal/config"
	"github.com/vioira/viorka-agent/internal/connection"
	"github.com/vioira/viorka-agent/internal/platform"
	managed "github.com/vioira/viorka-agent/internal/runtime"
	"github.com/vioira/viorka-agent/internal/state"
	"github.com/vioira/viorka-agent/internal/updater"
	"github.com/vioira/viorka-agent/internal/version"
	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

const Version = version.Version

const enterManagedUpdate = 75

var probeInstaller func(context.Context, []string, io.Writer, io.Writer) int

// Main executes the small set of commands that are actually implemented.
func Main(args []string, out, errOut io.Writer) int {
	if len(args) == 0 {
		usage(out)
		return 0
	}
	if platform.ProbeOnly() {
		switch args[0] {
		case "uninstall-engine", "singbox-start", "realm-admission", "hy2-hopping", "container-service", "container-exec":
			fmt.Fprintln(errOut, "此平台仅支持纯探针，无法管理引擎或容器服务。")
			return 1
		}
	}
	switch args[0] {
	case "container-service", "container-exec", "uninstall-engine", "singbox-start", "realm-admission", "hy2-hopping", "windows-service":
		return platformCommand(args, out, errOut)
	case "probe-install":
		if probeInstaller == nil {
			return 2
		}
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		return probeInstaller(ctx, args[1:], out, errOut)
	case "version":
		if len(args) == 2 && args[1] == "--engine-mode" && runtime.GOOS == "linux" {
			if managed.Supported() {
				fmt.Fprintln(out, "managed")
			} else {
				fmt.Fprintln(out, "probe-only")
			}
			return 0
		}
		if len(args) == 2 && args[1] == "--dsm-stop" && runtime.GOOS == "linux" {
			fmt.Fprintln(out, "dsm.stop.v1")
			return 0
		}
		if len(args) == 2 && args[1] == "--openrc-syslog" && runtime.GOOS == "linux" {
			fmt.Fprintln(out, "openrc.syslog.v1")
			return 0
		}
		fmt.Fprintf(out, "viorka-agent %s (%s/%s)\n", Version, runtime.GOOS, platform.Arch())
		return 0
	case "update-supervisor":
		if !platform.SupportsUpdateSupervisor() {
			fmt.Fprintln(errOut, "此平台不支持远程更新，请使用安装器更新。")
			return 2
		}
		if len(args) == 2 && args[1] == "--container" && updater.SignedBuild() && managed.ContainerSupported() {
			fmt.Fprintln(out, updater.ContainerUpdateSupport)
			return 0
		}
		if len(args) == 2 && args[1] == "--delivery" && updater.SignedBuild() {
			fmt.Fprintln(out, v1.UpdateDeliveryCapability)
			return 0
		}
		if len(args) == 2 && args[1] == "--supported" && updater.SignedBuild() {
			fmt.Fprintln(out, v1.AgentUpdateCapability)
			return 0
		}
		if len(args) != 1 {
			return 2
		}
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		if err := supervise(ctx, errOut); err != nil {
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
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		code := runCommand(ctx, args, out, errOut)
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
	if runtime.GOOS != "linux" {
		fmt.Fprintln(w, "Usage: viorka-agent [version|doctor|update-check|config-check|register --config PATH --token-stdin|run --config PATH|probe-install|help]")
		fmt.Fprintln(w, "Native probes require probe_only=true. Use the platform installer for system services.")
		return
	}
	fmt.Fprintln(w, "Usage: viorka-agent [version|container-service start|stop|restart|status|update-check [--prerelease] [--config PATH]|doctor [--public-ip] [--panel --config PATH]|config-check --config PATH [--registration-status] [--require-probe-only]|register --config PATH --token-stdin [--name NAME] [--replace-node ID [--panel-origin URL]]|run --config PATH|help]")
	fmt.Fprintln(w, "Use --token-stdin for registration. Native service operations use the platform installer.")
}

func loadServiceConfig(path string) (config.Local, error) {
	cfg := config.Local{TelemetryV3: true, LogLevel: "warn"}
	if err := state.ReadServiceConfig(path, &cfg); err != nil {
		return config.Local{}, err
	}
	if !cfg.ProbeOnly || cfg.StateDir != filepath.Join(filepath.Dir(path), "state") {
		return config.Local{}, errors.New("expected private probe service configuration")
	}
	return cfg, cfg.Validate()
}

func connect(parent context.Context, args []string, out, errOut io.Writer, ready func() error) int {
	return connectWithInput(parent, args, os.Stdin, out, errOut, ready)
}

func connectWithInput(parent context.Context, args []string, in io.Reader, out, errOut io.Writer, ready func() error) int {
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
	load := loadConfig
	if ready != nil {
		load = loadServiceConfig
	}
	cfg, err := load(*path)
	if err != nil {
		fmt.Fprintln(errOut, err)
		return 2
	}
	// Never hold the state lock waiting for a pipe. Register and Reenroll
	// load and validate the current identity after we acquire it below.
	var token string
	if args[0] == "register" {
		if !*tokenStdin {
			fmt.Fprintln(errOut, "register requires --token-stdin")
			return 2
		}
		token, err = connection.ReadRegistrationToken(parent, in)
		if err != nil {
			fmt.Fprintln(errOut, err)
			return 1
		}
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
	ctx, stop := context.WithCancel(parent)
	defer stop()
	if runtime.GOOS == "linux" && args[0] == "run" && os.Getenv("VIORKA_DSM_SERVICE") == "1" {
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
		if *replaceNode != "" {
			err = client.Reenroll(ctx, token, *replaceNode, *origin)
		} else {
			err = client.Register(ctx, token, *name)
		}
	} else {
		err = client.RunWithReady(ctx, ready)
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
	if err == nil && !cfg.ProbeOnly && (platform.ProbeOnly() || (cfg.Engine != "" || cfg.EngineSessionLimits != nil) && !managed.Supported()) {
		return config.Local{}, errors.New("此平台仅支持纯探针，请设置 probe_only=true 并移除 engine 和 engine_session_limits")
	}
	return cfg, err
}
