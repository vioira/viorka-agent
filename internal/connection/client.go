package connection

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/vioira/viorka-agent/internal/collector"
	"github.com/vioira/viorka-agent/internal/config"
	"github.com/vioira/viorka-agent/internal/executor"
	"github.com/vioira/viorka-agent/internal/network"
	"github.com/vioira/viorka-agent/internal/platform"
	"github.com/vioira/viorka-agent/internal/realityprobe"
	managed "github.com/vioira/viorka-agent/internal/runtime"
	"github.com/vioira/viorka-agent/internal/state"
	"github.com/vioira/viorka-agent/internal/updater"
	"github.com/vioira/viorka-agent/internal/version"
	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

var ErrIdentityRejected = errors.New("agent identity rejected; contact administrator")

// Private management WSS close code defined by Panel api/agent/v1.
const agentStopping = websocket.StatusCode(4001)

const (
	incomingQueueDepth = 8
	incomingQueueBytes = 2 * v1.MaxCertificateDispatchBytes
)

type incomingMessage struct {
	envelope v1.Envelope
	bytes    int64
}

type Client struct {
	panelHeader             atomic.Pointer[panelHeader]
	engineWork              *engineWork
	supportsEngines         func() bool
	serviceMeters           *managed.Managed
	cpuCores                cpuCoreSample
	activeOrigin            atomic.Pointer[string]
	activeSocket            atomic.Pointer[websocket.Conn]
	dailyReadFailed         bool // owned by the telemetry sender
	userTrafficSupported    atomic.Bool
	activitySupported       atomic.Bool
	resourcesSupported      atomic.Bool
	slowUptimeSupported     atomic.Bool
	historyReplaySupported  atomic.Bool
	dailyTrafficSupported   atomic.Bool
	dailyReconcileSupported atomic.Bool
	dailyLedger             *state.TrafficLedger
	icmpProbeSupported      atomic.Bool
	tcpProbeSupported       atomic.Bool
	trafficCalibrate        func(context.Context, string, v1.TrafficCalibration, time.Time) (*v1.TrafficCalibration, error)
	lifecycleLogger         *slog.Logger
	logger                  *slog.Logger
	logLevel                *slog.LevelVar
	telemetrySource         func() (telemetrySources, error)
	telemetryEnabled        bool // local telemetry control
	telemetry               *telemetryRunner
	telemetryBridge         telemetryWSS
	sessions                sessionCoordinator
	cfg                     config.Local
	http                    *http.Client
	store                   *state.Store
	inventory               func(context.Context, time.Duration) v1.NodeInventory
	runCtx                  context.Context
	assets                  *assetSampling
	addresses               *collector.PublicIPs
	probeBudget             *network.ProbeBudget
}

func New(cfg config.Local, s *state.Store) (*Client, error) {
	return newClient(cfg, s, managed.Supported)
}

func newClient(cfg config.Local, s *state.Store, supportsEngines func() bool) (*Client, error) {
	// Resolve this before registration reads recovery data or allocates collectors.
	// Revalidate support on each handshake, never upgrade a probe implicitly.
	if !cfg.ProbeOnly && !supportsEngines() {
		cfg.ProbeOnly = true
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	if cfg.CAFile != "" {
		pool, err := x509.SystemCertPool()
		if err != nil {
			pool = x509.NewCertPool()
		}
		b, err := os.ReadFile(cfg.CAFile)
		if err != nil {
			return nil, err
		}
		if !pool.AppendCertsFromPEM(b) {
			return nil, fmt.Errorf("invalid CA certificate")
		}
		tlsConfig.RootCAs = pool
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = tlsConfig
	if len(cfg.DNSFallbackServers) > 0 {
		dns := network.NewDNS(cfg.DNSFallbackServers)
		transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
			ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			return dns.DialContext(ctx, network, address)
		}
	}
	level := new(slog.LevelVar)
	level.Set(parseLogLevel(cfg.LogLevel))
	var probeBudget *network.ProbeBudget
	if cfg.LowResource() {
		probeBudget = network.NewProbeBudget(2)
		if cfg.TelemetryBufferBytes == 0 {
			cfg.TelemetryBufferBytes = 256 << 10
		}
	}
	addresses := collector.NewPublicIPs(cfg.DNSFallbackServers...).WithBudget(probeBudget)
	client := &Client{
		cfg: cfg, store: s, logLevel: level, telemetryEnabled: cfg.TelemetryV3,
		addresses: addresses, probeBudget: probeBudget, inventory: collector.NewInventory(addresses).SampleEvery,
		supportsEngines: supportsEngines,
		logger:          slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level})),
		http:            &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}
	if err := client.loadPanelHeader(); err != nil {
		return nil, err
	}
	return client, nil
}
func (c *Client) Close() { c.http.CloseIdleConnections() }
func (c *Client) post(ctx context.Context, path string, v, out any) error {
	return c.postAt(ctx, c.origin(), path, v, out)
}
func (c *Client) postAt(ctx context.Context, origin, path string, v, out any) error {
	return c.postPanel(ctx, origin, path, v, out, "")
}
func (c *Client) postPanel(ctx context.Context, origin, path string, v, out any, registrationUA string) error {
	if !config.ValidPanelOrigin(origin) {
		return fmt.Errorf("invalid Panel origin")
	}
	ctx, stop := context.WithTimeout(ctx, 30*time.Second)
	defer stop()
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	r, err := http.NewRequestWithContext(ctx, "POST", origin+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	r.Header.Set("Content-Type", "application/json")
	c.setPanelHeader(r.Header, registrationUA)
	if path == "/api/v1/agents/challenge" {
		r.Header.Set("Viorka-Agent-Origin", origin)
	}
	res, err := c.http.Do(r)
	if err != nil {
		return connectionError("authentication", connectionReason(err), err)
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		failure := &connectionFailure{phase: "authentication", reason: "http_error", status: res.StatusCode}
		if res.StatusCode == http.StatusTooManyRequests {
			failure.rateLimited(res)
			return failure
		}
		if res.StatusCode == 401 || res.StatusCode == 403 {
			failure.reason, failure.cause = "identity_rejected", ErrIdentityRejected
		}
		// A syntactically valid remote code can itself be a credential.
		body, readErr := io.ReadAll(io.LimitReader(res.Body, 16385))
		var response struct {
			Code string `json:"code"`
		}
		if readErr == nil && len(body) <= 16384 && json.Unmarshal(body, &response) == nil &&
			knownPanelCode(response.Code) {
			failure.reason = response.Code
		}
		return failure
	}
	b, err = io.ReadAll(io.LimitReader(res.Body, 16385))
	if err != nil {
		return connectionError("authentication", "invalid_response", err)
	}
	if len(b) > 16384 {
		return connectionError("authentication", "response_too_large", nil)
	}
	if err := v1.Decode(b, out); err != nil {
		return connectionError("authentication", "invalid_response", err)
	}
	return nil
}
func (c *Client) credentials(ctx context.Context, id state.Identity) (sessionCredential, error) {
	binding := sha256.Sum256(append([]byte(c.cfg.PanelURL+"\x00"+id.NodeID+"\x00"), id.PrivateKey...))
	return c.sessions.Get(ctx, hex.EncodeToString(binding[:]), func(ctx context.Context) (sessionCredential, error) { return c.issueSession(ctx, id) })
}
func (c *Client) session(ctx context.Context, id state.Identity) (string, error) {
	v, err := c.credentials(ctx, id)
	return v.Token, err
}
func ID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b[:])
}

// The receipt is durable before this signal is returned. The service manager
// re-enters the stable launcher even if the last acknowledgement was lost.
var ErrUpdatePending = errors.New("managed Agent update pending")

func (c *Client) Run(ctx context.Context) error {
	return c.RunWithReady(ctx, nil)
}

// RunWithReady reports local readiness after validating identity and loading
// persistent state. A temporary Panel outage must not block service startup.
func (c *Client) RunWithReady(ctx context.Context, ready func() error) (runErr error) {
	c.lifecycle().Info("Agent starting; connecting to Panel")
	if _, err := c.cpuCores.observe(time.Now(), 0, collector.LogicalCPUs); err != nil {
		c.log().Warn("logical CPU count unavailable", "error", err)
	}
	defer func() {
		if errors.Is(runErr, ErrUpdatePending) {
			c.lifecycle().Info("Agent handing off to update supervisor")
		} else if runErr != nil {
			c.lifecycle().Error("Agent run failed")
		} else {
			c.lifecycle().Info("Agent stopped")
		}
	}()
	id, err := c.store.Identity(c.cfg.PanelURL, false)
	if err != nil {
		return err
	}
	if id.NodeID == "" {
		return fmt.Errorf("enrollment incomplete")
	}
	if err = c.restoreOrigin(id); err != nil {
		return err
	}
	saved, err := loadTelemetrySettings(c.store, id)
	if err != nil {
		return err
	}
	if saved.current != nil {
		c.applyLogLevel(saved.current.LogLevel)
	}
	exec, err := executor.New(c.store, id.NodeID)
	if err != nil {
		return err
	}
	// Report local readiness, then wait for the supervisor's commit before
	// publishing helpers, accepting tasks or writing new task results.
	if err = updater.Ready(ctx); err != nil {
		return err
	}
	if !c.cfg.ProbeOnly && (c.cfg.Engine == "" || c.cfg.Engine == "sing-box") {
		bounded, cancel := context.WithTimeout(ctx, 10*time.Second)
		runtime := managed.NewManaged(c.log())
		err := runtime.SyncSingboxBootstrap(bounded)
		cancel()
		if err != nil {
			// Leave management available for diagnosis and retry on the next apply.
			c.log().Error("Could not sync sing-box restore-users", "error", err)
		}
		if managed.SupportsSingboxAdmission() {
			stopGuard := runtime.WatchSingboxAdmission(ctx)
			defer stopGuard()
		}
	}
	if ready != nil {
		if err := ready(); err != nil {
			return err
		}
	}
	exec.Logger = c.log()
	exec.EngineProfile = c.cfg.Engine
	exec.EngineSessionLimits = c.cfg.EngineSessionLimits
	// Keep socket I/O alive until the graceful close frame is sent. Canceling
	// an in-flight websocket.Read first would tear down the transport.
	runCtx, stopSampling := context.WithCancel(context.WithoutCancel(ctx))
	shutdownDone := make(chan struct{})
	stopShutdown := context.AfterFunc(ctx, func() {
		defer close(shutdownDone)
		defer stopSampling()
		if conn := c.activeSocket.Load(); conn != nil && ctx.Err() == context.Canceled {
			if err := conn.Close(agentStopping, "agent stopping"); err != nil {
				c.log().Debug("graceful stop notification unavailable")
			}
		}
	})
	defer func() {
		if !stopShutdown() {
			<-shutdownDone
		}
	}()
	c.runCtx = runCtx
	defer func() { stopSampling(); runErr = errors.Join(runErr, c.waitCollectors()) }()
	delay := time.Second
	for {
		started := time.Now()
		err = c.connect(runCtx, id, exec)
		if ctx.Err() != nil {
			return nil
		}
		if errors.Is(err, ErrUpdatePending) {
			return err
		}
		if errors.Is(err, ErrIdentityRejected) || errors.Is(err, errTelemetryStopped) {
			c.logConnectionEnd(err, time.Since(started), 0, true)
			return err
		}
		var certErr *tls.CertificateVerificationError
		if errors.As(err, &certErr) {
			c.logConnectionEnd(err, time.Since(started), 0, true)
			return fmt.Errorf("Panel TLS verification failed: %w", err)
		}
		if time.Since(started) > time.Minute {
			delay = time.Second
		}
		retry := delay
		var failure *connectionFailure
		if errors.As(err, &failure) {
			retry = max(retry, failure.retryAfter)
		}
		c.logConnectionEnd(err, time.Since(started), retry, false)
		j, _ := rand.Int(rand.Reader, big.NewInt(int64(delay/2)))
		wait := time.NewTimer(retry + time.Duration(j.Int64()))
		select {
		case <-ctx.Done():
			wait.Stop()
			return nil
		case <-wait.C:
		}
		delay = min(delay*2, 30*time.Second)
	}
}
func (c *Client) connect(ctx context.Context, id state.Identity, exec *executor.Executor) (connectErr error) {
	credential, err := c.credentials(ctx, id)
	token := credential.Token
	if err != nil {
		return connectionError("authentication", "", err)
	}
	ctx, endSession := context.WithCancelCause(ctx)
	defer endSession(context.Canceled)
	sessionTimer := time.AfterFunc(time.Until(credential.ExpiresAt.Add(-30*time.Second)), func() { endSession(errSessionRotation) })
	defer sessionTimer.Stop()
	renewal := managementRenewal{credential: credential}
	defer func() {
		if renewal.proofID != "" {
			c.sessions.retire(credential.Generation, nil)
		}
	}()
	sessionCtx := ctx
	defer func() {
		if errors.Is(context.Cause(sessionCtx), errSessionRotation) {
			connectErr = connectionError("session", "session_rotation", errSessionRotation)
		}
	}()
	// A failed trial must rediscover the latest target through the last
	// confirmed origin, even if only the WSS upgrade or hello failed.
	if credential.Origin != "" && credential.Origin != c.origin() {
		defer func() {
			if credential.Origin != c.origin() {
				c.sessions.retire(credential.Generation, nil)
			}
		}()
	}
	dialCtx, stop := context.WithTimeout(ctx, 15*time.Second)
	headers := http.Header{"Authorization": []string{"Bearer " + token}}
	c.setPanelHeader(headers, "")
	conn, res, err := websocket.Dial(dialCtx, "wss"+strings.TrimPrefix(c.credentialOrigin(credential), "https")+"/api/v1/agents/ws", &websocket.DialOptions{HTTPClient: c.http, HTTPHeader: headers})
	stop()
	if err != nil {
		status := 0
		if res != nil {
			status = res.StatusCode
		}
		if status == http.StatusPreconditionFailed {
			return &connectionFailure{phase: "dial", reason: "user_agent_required", status: status}
		}
		if status == http.StatusTooManyRequests {
			failure := &connectionFailure{phase: "dial", status: status}
			failure.rateLimited(res)
			return failure
		}
		if credential.Origin != "" && credential.Origin != c.origin() {
			return connectionError("migration", "target_unavailable", nil)
		}
		cause := err
		if status == 401 || status == 403 {
			cause = ErrIdentityRejected
			if !c.sessions.Reject(credential.Generation, false) {
				cause = errSessionChanged
			}
		}
		return &connectionFailure{phase: "dial", status: status, cause: cause}
	}

	defer conn.CloseNow()
	// The upgraded connection is no longer pooled. Release any idle sockets
	// left by HTTPS challenge and session issuance.
	c.http.CloseIdleConnections()
	conn.SetReadLimit(v1.MaxMessageBytes)
	ctx, cancelCause := context.WithCancelCause(ctx)
	cancel := func() { cancelCause(context.Canceled) }
	defer cancel()
	send := func(e v1.Envelope) error {
		b, err := json.Marshal(e)
		if err != nil {
			return err
		}
		c, stop := context.WithTimeout(ctx, 5*time.Second)
		defer stop()
		if err := conn.Write(c, websocket.MessageText, b); err != nil {
			return connectionError("write", "", err)
		}
		return nil
	}
	capabilities := []string{"node.inspect", "node.inventory.v1", v1.OriginMigrationCapability, v1.PanelUserAgentCapability, v1.SessionRenewalCapability, v1.CalibrationErrorsCapability}
	managedEnabled := !c.cfg.ProbeOnly && c.supportsEngines != nil && c.supportsEngines()
	if managedEnabled {
		capabilities = append(capabilities, v1.RealityProbeCapability)
	}
	capabilities = append(capabilities, "node.cpu_cores.v1")
	if runtime.GOOS == "linux" && c.telemetryEnabled {
		capabilities = append(capabilities, v1.ResourceCapability)
	}
	canUpdate := updater.CanUpdate(ctx)
	delivery := canUpdate && updater.SupportsDelivery(ctx)
	if delivery {
		capabilities = append(capabilities, v1.UpdateDeliveryCapability)
	}
	if canUpdate {
		capabilities = append(capabilities, v1.AgentUpdateCapability)
	}
	engineSelected := func(name string) bool { return c.cfg.Engine == "" || c.cfg.Engine == name }
	relayEnabled := managedEnabled && engineSelected("realm")
	proxyEnabled := managedEnabled && (engineSelected("sing-box") || engineSelected("xray"))
	relayAdmission := relayEnabled && managed.SupportsRelayAdmission()
	if relayAdmission {
		capabilities = append(capabilities, v1.EngineRelayAdmissionCapability)
	}
	singboxAdmission := c.telemetryEnabled && managedEnabled && engineSelected("sing-box") && managed.SupportsSingboxAdmission()
	if singboxAdmission {
		capabilities = append(capabilities, v1.EngineSingboxAdmissionCapability)
	}
	singboxUsers := c.telemetryEnabled && managedEnabled && engineSelected("sing-box") && managed.SupportsSingboxUsers()
	xrayUsers := c.telemetryEnabled && managedEnabled && engineSelected("xray")
	if singboxUsers {
		capabilities = append(capabilities, v1.EngineSingboxUserCapability)
	}
	udpAvailable := managedEnabled && managed.SupportsQUIC()
	quicEnabled := proxyEnabled && udpAvailable
	hoppingEnabled := quicEnabled && managed.SupportsHopping()
	if hoppingEnabled {
		capabilities = append(capabilities, v1.Hysteria2HoppingCapability)
	}
	if quicEnabled {
		capabilities = append(capabilities, v1.Hysteria2Capability, v1.Hysteria2OptionsCapability, v1.CertificateCapability)
		if engineSelected("sing-box") {
			capabilities = append(capabilities, v1.TUICCapability)
		}
	}
	if relayEnabled && udpAvailable {
		capabilities = append(capabilities, v1.RealmUDPCapability)
	}
	if managedEnabled {
		capabilities = append(capabilities, v1.EngineCapability, v1.EngineDownloadProxyCapability, v1.EngineEndpointsCapability, v1.EngineRecoveryCapability)
		if managed.HostEnginePlatform().Musl {
			capabilities = append(capabilities, v1.EngineMuslCapability)
		}
		if c.cfg.Engine != "" {
			capabilities = append(capabilities, "engine.profile."+c.cfg.Engine+".v1")
		}
		if c.telemetryEnabled {
			capabilities = append(capabilities, v1.EngineServiceActivityCapability)
			if runtime.GOOS == "linux" && proxyEnabled {
				capabilities = append(capabilities, v1.EngineServiceMeterCapability)
			}
			if xrayUsers {
				capabilities = append(capabilities, v1.EngineUserCapability)
			}
		}
		if proxyEnabled {
			capabilities = append(capabilities, v1.ShadowsocksInboundCapability, v1.SOCKS5InboundCapability, v1.HTTPInboundCapability, v1.EngineOutboundIPModeCapability)
			if engineSelected("sing-box") {
				capabilities = append(capabilities, v1.ShadowsocksOutboundCapability)
			}
		}
		if relayEnabled {
			capabilities = append(capabilities, v1.RelayProbeCapability)
		}
	}
	if c.telemetryEnabled {
		capabilities = append(capabilities, v1.TrafficCapability, v1.DailyTrafficCapability, v1.DailyTrafficReconcileCapability)
	}
	if c.telemetryEnabled {
		capabilities = append(capabilities, v1.DiagnosticsCapability, v1.TelemetryCapability, v1.TelemetryActivationCapability, v1.TelemetryWebSocketCapability, v1.TelemetryHistoryCapability, v1.SlowUptimeCapability, v1.TCPProbeCapability, v1.TCPProbeSettingsCapability, v1.ExpandedTCPProbeCapability, v1.TCPProbeConcurrencyCapability, v1.TCPProbeStatusCapability, v1.ICMPProbeCapability)
	}
	if err = send(v1.Message("system.hello", id.NodeID, ID(), v1.Hello{AgentVersion: version.Version, ProtocolVersions: []string{v1.Version}, Capabilities: capabilities, OS: runtime.GOOS, Arch: platform.Arch()})); err != nil {
		return err
	}
	hctx, hstop := context.WithTimeout(ctx, 10*time.Second)
	_, b, err := conn.Read(hctx)
	hstop()
	if err != nil {
		if websocket.CloseStatus(err) == v1.OriginRefreshCloseCode {
			c.sessions.retire(credential.Generation, nil)
		}
		return connectionError("handshake", "", err)
	}
	envelope, err := v1.Parse(b, id.NodeID)
	if err != nil {
		return connectionError("handshake", "invalid_envelope", err)
	}
	var ack v1.HelloAck
	if envelope.Type != "system.hello_ack" || v1.Decode(envelope.Payload, &ack) != nil || ack.ProtocolVersion != v1.Version || ack.HeartbeatSeconds < 5 || ack.HeartbeatSeconds > 60 {
		return connectionError("handshake", "unsupported_hello", nil)
	}
	if ack.Diagnostics && !c.telemetryEnabled {
		return connectionError("handshake", "unexpected_diagnostics_capability", nil)
	}
	certificates := ack.CertificateManagement && quicEnabled
	if ack.ServiceMeter && (!proxyEnabled || !c.telemetryEnabled || runtime.GOOS != "linux") {
		return connectionError("handshake", "unexpected_service_meter_capability", nil)
	}
	if ack.RealityProbe && !managedEnabled {
		return connectionError("handshake", "unexpected_reality_probe_capability", nil)
	}
	if ack.CertificateManagement && !quicEnabled {
		return connectionError("handshake", "unexpected_certificate_capability", nil)
	}
	if certificates {
		conn.SetReadLimit(v1.MaxCertificateDispatchBytes)
	}
	// A damaged local update journal must not prevent the management session
	// from coming online. Re-delivery remains available for reconciliation.
	reportUpdateReceipt := func(task string) (keepWatching bool, sendErr error) {
		reply, err := updater.CompletedUpdate(id.NodeID, task)
		if err != nil {
			c.log().Warn("Agent update receipt could not be read", "task_id", task, "error", err)
			return false, nil
		}
		if reply == nil {
			return true, nil
		}
		msg := v1.Message("task.result", id.NodeID, ID(), reply)
		msg.CorrelationID = reply.TaskID
		return false, send(msg)
	}
	if ack.UpdateReceiptTask != "" {
		if !delivery || len(ack.UpdateReceiptTask) > 128 {
			return connectionError("handshake", "unexpected_update_receipt", nil)
		}
		if _, err = reportUpdateReceipt(ack.UpdateReceiptTask); err != nil {
			return err
		}
	}
	var sentCPUs uint64
	if ack.KnownCPUCores != nil {
		if *ack.KnownCPUCores > 65536 {
			return connectionError("handshake", "invalid_cpu_capability", nil)
		}
		sentCPUs = *ack.KnownCPUCores
	}
	attachCPUs := func(h *v1.Heartbeat) {
		if ack.KnownCPUCores == nil {
			return
		}
		changed, err := c.cpuCores.observe(time.Now(), sentCPUs, collector.LogicalCPUs)
		if err != nil {
			c.log().Warn("CPU affinity unavailable", "error", err)
		}
		if changed != nil {
			h.CPUCores = changed
			sentCPUs = *changed
		}
	}
	initial := v1.Heartbeat{}
	if ack.OriginMigration {
		origin := c.credentialOrigin(credential)
		if origin != c.origin() {
			id.ActiveOrigin = origin
			if err = c.store.Write("identity.json", id); err != nil {
				return fmt.Errorf("persist migrated Panel origin: %w", err)
			}
			c.activeOrigin.Store(&origin)
		}
		initial.AppliedOrigin = origin
	} else if credential.Origin != "" && credential.Origin != c.origin() {
		return connectionError("migration", "capability_missing", nil)
	}
	attachCPUs(&initial)
	if initial.CPUCores != nil || ack.OriginMigration {
		if err = send(v1.Message("node.heartbeat", id.NodeID, ID(), initial)); err != nil {
			return err
		}
	}
	if c.runCtx == nil {
		c.runCtx = ctx
		defer func() { cancel(); connectErr = errors.Join(connectErr, c.waitCollectors()) }()
	}
	// Assets have a bounded independent worker, started after negotiation.
	var inventory <-chan struct{}
	if ack.InventoryVersion != nil {
		if *ack.InventoryVersion != 1 {
			return connectionError("handshake", "unsupported_inventory", nil)
		}
		if c.assets == nil {
			c.assets = startAssets(c.runCtx, c.inventory)
		} else {
			c.assets.notify()
		}
		inventory = c.assets.wake
	}
	c.activeSocket.Store(conn)
	defer c.activeSocket.CompareAndSwap(conn, nil)
	c.lifecycle().Info("Panel connected; session established", "protocol_version", ack.ProtocolVersion, "heartbeat_seconds", ack.HeartbeatSeconds)
	incoming := make(chan incomingMessage, incomingQueueDepth)
	var incomingBytes atomic.Int64
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer cancel()
		window := time.Now()
		count := 0
		for {
			typ, b, err := conn.Read(ctx)
			if err != nil {
				if websocket.CloseStatus(err) == v1.OriginRefreshCloseCode {
					c.sessions.retire(credential.Generation, nil)
				}
				cancelCause(connectionError("read", "", err))
				return
			}
			if typ != websocket.MessageText {
				cancelCause(connectionError("read", "unexpected_message_type", nil))
				return
			}
			if time.Since(window) >= time.Minute {
				window, count = time.Now(), 0
			}
			count++
			if count > 120 {
				cancelCause(connectionError("read", "message_rate_exceeded", nil))
				return
			}
			frameBytes := int64(len(b))
			if len(incoming) == cap(incoming) || incomingBytes.Add(frameBytes) > incomingQueueBytes {
				cancelCause(connectionError("read", "incoming_queue_full", nil))
				return
			}
			e, err := v1.ParsePanelMessage(b, id.NodeID, certificates)
			if err != nil {
				cancelCause(connectionError("read", "invalid_envelope", err))
				return
			}
			select {
			case incoming <- incomingMessage{envelope: e, bytes: frameBytes}:
			case <-ctx.Done():
				return
			}
		}
	}()
	defer func() {
		if cause := context.Cause(ctx); cause != nil && errors.Is(connectErr, context.Canceled) {
			connectErr = cause
		}
		cancel()
		conn.CloseNow()
		<-done
	}()
	tick := time.NewTicker(time.Duration(ack.HeartbeatSeconds) * time.Second)
	defer tick.Stop()
	telemetry := &telemetryClientSession{
		client: c, identity: id, credential: credential,
		allowServiceActivity: managedEnabled && c.telemetryEnabled,
		allowUserTraffic:     xrayUsers || singboxUsers,
	}
	defer telemetry.close()
	// Keep the negotiation deadline until the Panel confirms activation when
	// the capability was negotiated.
	var negotiationTimer *time.Timer
	var negotiationExpired <-chan time.Time
	if c.telemetryEnabled {
		negotiationTimer = time.NewTimer(10 * time.Second)
		negotiationExpired = negotiationTimer.C
		defer negotiationTimer.Stop()
	}

	workCtx, stopWorkers := context.WithCancel(ctx)
	var workers sync.WaitGroup
	defer func() { stopWorkers(); workers.Wait() }()
	pingResults := make(chan error, 1)
	pingPending := false
	startPing := func() {
		if pingPending {
			return
		}
		pingPending = true
		// Ping writes a WebSocket control frame and waits for the reader to
		// receive Pong. The library serializes frame writes with the app writer.
		workers.Go(func() {
			pingCtx, stop := context.WithTimeout(workCtx, 10*time.Second)
			defer stop()
			pingResults <- conn.Ping(pingCtx)
		})
	}
	heartbeat := func(err error) error {
		pingPending = false
		if err != nil {
			return connectionError("heartbeat", "", err)
		}
		h := v1.Heartbeat{}
		if ack.ServiceMeter && telemetry.applied && !telemetry.awaitingActivation {
			h.ServiceMeter = c.serviceMeters.ServiceMeterStatus()
		}
		attachCPUs(&h)
		if ack.Diagnostics && c.telemetry != nil && telemetry.applied && !telemetry.awaitingActivation {
			h.Diagnostics = c.telemetry.health.Load().report(time.Now())
		}
		if ack.OriginMigration {
			h.AppliedOrigin = c.credentialOrigin(credential)
		}
		return send(v1.Message("node.heartbeat", id.NodeID, ID(), h))
	}
	meterResults := make(chan v1.Envelope, 1)
	meterBusy := false
	probeResults := make(chan v1.Envelope, 4)
	activeProbes := 0
	maxProbes := cap(probeResults)
	if c.cfg.Engine != "" {
		maxProbes = 1
	}

	var updateTick <-chan time.Time
	var updateTicker *time.Ticker
	var activeUpdate string
	stopUpdateWatch := func() {
		if updateTicker != nil {
			updateTicker.Stop()
			updateTicker = nil
			updateTick = nil
		}
	}
	defer stopUpdateWatch()
	// Attempts and pending dispatches are local to this authenticated session.
	// A reconnect can attach a newer attempt to work already in progress.
	var observedAttempt uint64
	var waiting *v1.TaskDispatch
	endpoints := make(map[string]v1.EngineEndpointBackup, 3)
	sendTaskAck := func(d v1.TaskDispatch, attempt uint64) error {
		reply := v1.TaskReply{TaskID: d.TaskID, Attempt: attempt, ResourceID: d.ResourceID, State: "accepted"}
		msg := v1.Message("task.ack", id.NodeID, ID(), reply)
		msg.CorrelationID = d.TaskID
		return send(msg)
	}
	acceptTask := func(d v1.TaskDispatch) error {
		if err := context.Cause(ctx); err != nil {
			return err
		}
		if !nodeTask(d.Operation) {
			if err := sendTaskAck(d, *d.Attempt); err != nil {
				return err
			}
		}
		observedAttempt = *d.Attempt
		if c.engineWork == nil {
			execute := exec.ExecuteEngine
			switch d.Operation {
			case v1.CertificateSyncOperation, v1.CertificateInspectOperation:
				execute = exec.ExecuteCertificate
			case "node.inspect", "traffic.calibrate":
				// The executor's journal has one owner, even across socket reconnects.
				exec.Calibrate = c.trafficCalibrate
				exec.CalibrationReceipt = nil
				if c.dailyLedger != nil {
					exec.CalibrationReceipt = c.dailyLedger.CalibrationReceipt
				}
				execute = exec.ExecuteContext
			}
			c.engineWork = startEngineWork(c.runCtx, d, execute)
		} else {
			c.engineWork.dispatch.Attempt = d.Attempt
		}
		return nil
	}
	var pendingFrame *telemetryFrameRequest
	for {
		var engineResults <-chan engineResult
		if c.engineWork != nil {
			engineResults = c.engineWork.result
		} else if waiting != nil {
			if nodeTask(waiting.Operation) || time.Now().Before(waiting.DeadlineAt) {
				if err := acceptTask(*waiting); err != nil {
					return err
				}
			}
			waiting = nil
			continue
		} else if ctx.Err() == nil {
			for name, backup := range endpoints {
				delete(endpoints, name)
				c.engineWork = startEngineWork(ctx, v1.TaskDispatch{}, func(ctx context.Context, _ v1.TaskDispatch) (v1.TaskReply, error) {
					bounded, stop := context.WithTimeout(ctx, 5*time.Second)
					defer stop()
					if err := managed.NewManaged(c.log()).StoreEndpointBackup(bounded, backup); err != nil {
						c.log().Error("Published endpoints could not be saved", "error", err)
					}
					return v1.TaskReply{}, nil
				})
				engineResults = c.engineWork.result
				break
			}
		}
		var controls <-chan telemetryControl
		var runnerDone <-chan struct{}
		var frames <-chan *telemetryFrameRequest
		if c.telemetry != nil {
			controls = c.telemetry.controls
			runnerDone = c.telemetry.done
		}
		if telemetry.applied && pendingFrame == nil {
			frames = telemetry.port.requests
		}
		// Ready/settings/demand replies and heartbeats precede bulk metrics.
		select {
		case control := <-controls:
			if err = telemetry.control(control, send); err != nil {
				return err
			}
			continue
		default:
		}
		select {
		case pingErr := <-pingResults:
			if err = heartbeat(pingErr); err != nil {
				return err
			}
			continue
		case <-tick.C:
			startPing()
			continue
		default:
		}
		if pendingFrame != nil && len(incoming) == 0 {
			err = telemetry.port.write(pendingFrame, func(writeCtx context.Context, raw []byte) error {
				bounded, stop := context.WithTimeout(writeCtx, 5*time.Second)
				defer stop()
				if err := conn.Write(bounded, websocket.MessageText, raw); err != nil {
					return connectionError("write", "", err)
				}
				return nil
			})
			pendingFrame = nil
			if err != nil {
				return err
			}
			continue
		}
		select {
		case <-updateTick:
			keepWatching, err := reportUpdateReceipt(activeUpdate)
			if err != nil {
				return err
			}
			if !keepWatching {
				stopUpdateWatch()
			}
		case <-negotiationExpired:
			negotiationExpired = nil
			if telemetry.generation == "" || telemetry.awaitingActivation {
				reason := "ready_timeout"
				if telemetry.awaitingActivation {
					reason = "activation_timeout"
				}
				return connectionError("telemetry_negotiation", reason, nil)
			}
		case <-runnerDone:
			return fmt.Errorf("%w: %v", errTelemetryStopped, c.telemetry.err)
		case control := <-controls:
			if err = telemetry.control(control, send); err != nil {
				return err
			}
		case frame := <-frames:
			pendingFrame = frame
		case <-credential.Changed:
			return errSessionChanged
		case response := <-meterResults:
			meterBusy = false
			if err = send(response); err != nil {
				return err
			}
		case response := <-probeResults:
			activeProbes--
			if err = send(response); err != nil {
				return err
			}
		case completed := <-engineResults:
			dispatch := c.engineWork.dispatch
			c.engineWork = nil
			if dispatch.TaskID == "" {
				continue
			}
			if observedAttempt == 0 {
				// No re-delivery on this session. A later attempt reads the journal.
				if completed.err != nil {
					c.log().Error("Detached task failed before recording a result")
				}
				continue
			}
			if completed.err != nil {
				return completed.err
			}
			if nodeTask(dispatch.Operation) {
				if err := sendTaskAck(dispatch, observedAttempt); err != nil {
					return err
				}
			}
			completed.reply.Attempt = observedAttempt
			observedAttempt = 0
			// Keep the precise journal receipt across reconnects. Older Panels
			// accept only the two original calibration refusal codes.
			if dispatch.Operation == "traffic.calibrate" && !ack.CalibrationErrors {
				completed.reply.ErrorCode = executor.LegacyCalibrationError(completed.reply.ErrorCode)
			}
			msg := v1.Message("task.result", id.NodeID, ID(), completed.reply)
			msg.CorrelationID = completed.reply.TaskID
			if err = send(msg); err != nil {
				return err
			}
			if dispatch.Operation == v1.EngineUserOperation && completed.reply.State == "succeeded" &&
				completed.reply.Engine != nil && completed.reply.Engine.UserState != nil && !completed.reply.Engine.UserState.PersistencePending &&
				c.telemetry != nil && c.userTrafficSupported.Load() {
				c.telemetry.requestMeter()
			}
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-inventory:
			value := c.assets.snapshot()
			if value.SampledAt.IsZero() {
				continue
			}
			if err = send(v1.Message("node.inventory", id.NodeID, ID(), value)); err != nil {
				return err
			}
		case pingErr := <-pingResults:
			if err = heartbeat(pingErr); err != nil {
				return err
			}
		case <-tick.C:
			startPing()
		case message := <-incoming:
			incomingBytes.Add(-message.bytes)
			e := message.envelope
			if e.Type == v1.PanelUserAgentType {
				if err := c.applyPanelHeader(e, id.NodeID, send); err != nil {
					return err
				}
				continue
			}
			if e.Type == v1.SessionRenewalChallengeType || e.Type == v1.SessionRenewedType {
				if c.telemetryEnabled && (!telemetry.applied || telemetry.awaitingActivation) {
					return connectionError("session", "unnegotiated_session_renewal", nil)
				}
				if e.Type == v1.SessionRenewalChallengeType {
					err = renewal.challenge(e, id, c.credentialOrigin(credential), send)
				} else {
					err = renewal.renewed(e, &c.sessions, sessionTimer)
				}
				if err != nil {
					return err
				}
				continue
			}
			if handled, handleErr := telemetry.handle(e, send); handled {
				if telemetry.generation != "" && !telemetry.awaitingActivation && negotiationTimer != nil {
					negotiationTimer.Stop()
					negotiationExpired = nil
				}
				if handleErr != nil {
					return connectionError("telemetry_control", "invalid_control", handleErr)
				}
				continue
			}
			if e.Type == "engine.service_meter" {
				var q v1.TelemetryServiceMeterRequest
				if !ack.ServiceMeter || !telemetry.applied || telemetry.awaitingActivation || e.CorrelationID != "" || e.Revision != nil || v1.ValidateTelemetryJSON(e.Payload, "TelemetryServiceMeterRequest", false) != nil || v1.Decode(e.Payload, &q) != nil || !q.Valid() {
					return connectionError("service_meter", "invalid_request", nil)
				}
				reply := func(result v1.TelemetryServiceMeterResult) v1.Envelope {
					response := v1.Message("engine.service_meter_result", id.NodeID, ID(), result)
					response.CorrelationID = e.MessageID
					return response
				}
				if age := time.Since(e.SentAt); meterBusy || age > 10*time.Second || age < -10*time.Second {
					if err = send(reply(v1.TelemetryServiceMeterResult{Status: v1.ServiceMeterBusy, SampledAt: time.Now().UTC()})); err != nil {
						return err
					}
					continue
				}
				meterBusy = true
				reader := c.serviceMeters
				workers.Go(func() {
					readCtx, stop := context.WithTimeout(workCtx, 2*time.Second)
					defer stop()
					message := reply(reader.ReadServiceMeters(readCtx, q))
					select {
					case meterResults <- message:
					case <-workCtx.Done():
					}
				})
				continue
			}
			if e.Type == "engine.reality_probe" {
				var request v1.RealityProbeRequest
				if !ack.RealityProbe || e.Revision != nil || e.CorrelationID != "" || v1.Decode(e.Payload, &request) != nil || !request.Valid() {
					return connectionError("reality_probe", "invalid_request", nil)
				}
				reply := func(result v1.RealityProbeResult) v1.Envelope {
					message := v1.Message("engine.reality_probe_result", id.NodeID, ID(), result)
					message.CorrelationID = e.MessageID
					return message
				}
				// Freshness limits probe work. A late request must not interrupt the management session.
				failure := ""
				if age := time.Since(e.SentAt); age > time.Minute || age < -time.Minute {
					failure = "timeout"
				} else if activeProbes >= maxProbes || !c.probeBudget.TryAcquire() {
					failure = "busy"
				}
				if failure != "" {
					if err = send(reply(v1.RealityProbeResult{Names: []string{}, Failure: failure})); err != nil {
						return err
					}
					continue
				}
				activeProbes++
				workers.Go(func() {
					defer c.probeBudget.Release()
					message := reply(realityprobe.Measure(workCtx, request))
					select {
					case probeResults <- message:
					case <-workCtx.Done():
					}
				})
				continue
			}
			if e.Type == "engine.endpoints" {
				var b v1.EngineEndpointBackup
				if !managedEnabled {
					return connectionError("engine.endpoints", "engine_unavailable", nil)
				}
				if e.Revision != nil || e.CorrelationID != "" || v1.Decode(e.Payload, &b) != nil {
					return errors.New("invalid engine endpoint backup")
				}
				switch b.Name {
				case "sing-box", "xray", "realm":
					endpoints[b.Name] = b
				default:
					return errors.New("invalid engine endpoint backup")
				}
				continue
			}
			var d v1.TaskDispatch
			if e.Type != "task.dispatch" || e.Revision != nil || v1.DecodeTaskDispatch(e.Payload, &d, certificates) != nil || e.CorrelationID != d.TaskID {
				return connectionError("task", "invalid_dispatch", nil)
			}
			certTask := d.Operation == v1.CertificateSyncOperation || d.Operation == v1.CertificateInspectOperation
			offProfile := d.Engine != nil && !engineSelected(d.Engine.Name)
			if certTask && (!certificates || d.ValidateCertificateDispatch(time.Now()) != nil) ||
				!certTask && (d.CertificateSync != nil || d.CertificateInspect != nil) ||
				!certificates && !offProfile && d.Engine != nil && d.Engine.UsesPanelCertificate() {
				return connectionError("task", "invalid_certificate_dispatch", nil)
			}
			if d.Operation == v1.AgentUpdateOperation {
				if !canUpdate || d.UpdateDelivery != nil && !delivery {
					return errors.New("update capability unavailable")
				}
				if c.engineWork != nil {
					continue
				}
				reply, err := updater.UpdateReply(ctx, id.NodeID, d)
				if err != nil {
					return err
				}
				kind := "task.result"
				if reply.State == "accepted" {
					kind = "task.ack"
					if d.UpdateDelivery != nil {
						activeUpdate = d.TaskID
						if updateTicker == nil {
							updateTicker = time.NewTicker(time.Second)
							updateTick = updateTicker.C
						}
					}
				} else {
					stopUpdateWatch()
				}
				msg := v1.Message(kind, id.NodeID, ID(), reply)
				msg.CorrelationID = d.TaskID
				err = send(msg)
				if reply.State == "accepted" && updater.DirectService() {
					return errors.Join(ErrUpdatePending, err)
				}
				if err != nil {
					return err
				}
				continue
			}
			if d.AgentUpdate != nil || d.UpdateDelivery != nil {
				return errors.New("unexpected update payload")
			}
			if certTask || v1.EngineOperation(d.Operation) {
				if !managedEnabled {
					return connectionError("task", "engine_unavailable", nil)
				}
				if offProfile && d.Operation != v1.EngineRecoverOperation && d.Operation != "engine.stop" && d.Operation != "engine.uninstall" {
					return connectionError("task", "engine_profile_mismatch", nil)
				}
				if d.Engine != nil && d.Engine.OutboundIpMode != "" && !proxyEnabled {
					return connectionError("task", "outbound_ip_mode_unavailable", nil)
				}
				if d.Engine != nil && d.Engine.UsesHysteria2Options() && !quicEnabled {
					return connectionError("task", "hysteria2_options_unavailable", nil)
				}
				if d.Engine != nil && d.Engine.UsesHopping() && !hoppingEnabled {
					return connectionError("task", "hopping_unavailable", nil)
				}
				if d.Engine != nil && !offProfile && !relayAdmission {
					if d.Engine.RelayAdmissionOnly {
						return connectionError("task", "relay_admission_unavailable", nil)
					}
					for _, svc := range d.Engine.Services {
						if svc != nil && svc.AdmissionBlocked {
							return connectionError("task", "relay_admission_unavailable", nil)
						}
					}
				}
				if d.Engine != nil && !offProfile && (d.Operation == v1.EngineUserOperation || d.Operation == v1.EngineUserListOperation || d.Engine.UsesSharedUsers()) && !c.telemetryEnabled {
					return connectionError("task", "shared_users_unavailable", nil)
				}
				if d.Operation == v1.EngineSingboxAdmissionOperation && !singboxAdmission {
					return connectionError("task", "singbox_admission_unavailable", nil)
				}
				if d.Engine != nil && !offProfile && d.Engine.Name == "sing-box" && (d.Engine.SingboxMetering || d.Operation == v1.EngineSingboxUserOperation || d.Engine.UsesSharedUsers()) && !singboxUsers {
					return connectionError("task", "singbox_users_unavailable", nil)
				}
				if d.Engine != nil && !offProfile {
					for _, svc := range d.Engine.Services {
						if svc != nil && svc.Protocol == "udp" && !udpAvailable {
							return connectionError("task", "realm_udp_unavailable", nil)
						}
						if svc != nil && v1.IsQUICInbound(svc.Protocol) && !quicEnabled {
							return connectionError("task", "quic_inbound_unavailable", nil)
						}
					}
				}
				if !certTask && (d.Engine == nil || d.Engine.Validate(d.Operation) != nil || d.Attempt == nil || *d.Attempt == 0 || d.Operation == v1.EngineRecoverOperation && d.ResourceID != id.NodeID) {
					return connectionError("task", "invalid_engine_task", nil)
				}
			} else if err := exec.ValidateNodeTask(d); err != nil {
				return connectionError("task", "invalid_node_task", err)
			}
			if c.engineWork != nil {
				if !c.engineWork.matches(d) {
					// Retain one unacknowledged dispatch only on its issuing socket.
					if waiting == nil || waiting.TaskID == d.TaskID && *waiting.Attempt < *d.Attempt {
						waiting = &d
					}
					continue
				}
				if *d.Attempt < *c.engineWork.dispatch.Attempt || *d.Attempt < observedAttempt {
					continue
				}
			}
			if err := acceptTask(d); err != nil {
				return err
			}
		}
	}
}

func (c *Client) waitCollectors() error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var result error
	wait := func(done <-chan struct{}) {
		select {
		case <-done:
		case <-ctx.Done():
			result = errors.Join(result, fmt.Errorf("collector shutdown: %w", ctx.Err()))
		}
	}
	if c.assets != nil {
		wait(c.assets.done)
		c.assets = nil
	}
	if c.telemetry != nil {
		result = errors.Join(result, c.telemetry.stop(ctx))
		c.telemetry = nil
	}
	// On process shutdown, keep the state-directory lock until the active task
	// finishes its bounded cancellation/rollback and durable journal write.
	if c.engineWork != nil {
		completed := <-c.engineWork.result
		result = errors.Join(result, completed.err)
		c.engineWork = nil
	}
	c.runCtx = nil
	return result
}
