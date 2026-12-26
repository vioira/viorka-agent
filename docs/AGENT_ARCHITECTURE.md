# Viorka Agent 架构说明

Viorka Agent 是面向 VPS、NAT VPS 与受限网络环境的轻量节点控制器，独立于 Panel 仓库（`github.com/vioira/viorka`）进行构建与发布。

## 1. 总体数据流与边界

```mermaid
flowchart TB
  Panel["Viorka Panel (HTTPS / WSS)"] <-->|"HTTPS Session + Outbound WSS"| Conn["internal/connection"]
  Conn -->|"White-listed Tasks"| Exec["internal/executor"]
  Conn <-->|"Fast / Full / IP / TCP Probe / Inventory"| Coll["internal/collector"]
  Conn -->|"agent.update"| Upd["internal/updater"]
  Exec -->|"engine.*"| Rt["internal/runtime (Managed)"]
  Rt -->|"systemd / OpenRC"| Engines["sing-box / Xray / Realm"]
  Conn <-->|"Identity / Settings / Traffic"| Store["internal/state"]
  Exec <-->|"tasks.json / engine-tasks.json"| Store
```

核心边界：

- **数据面解耦**：Agent 不参与代理业务流量转发；`sing-box`、`Xray`、`Realm` 作为独立系统服务运行，Panel 离线或 Agent 停止不影响代理进程。
- **单向出站**：所有管理与监控通信均由 Agent 主动发起 HTTPS/WSS 出站连接，不开放本地控制端口。
- **本地为执行事实**：Panel 下发目标配置与任务，Agent 在本地完成权限、端口、配置校验与健康检查后上报真实观察结果。

## 2. 模块职责与实现状态

使用 Go 1.26.0（见 `go.mod`），全部发行程序以 `CGO_ENABLED=0` 构建。Linux 发行程序为静态二进制，macOS 通过系统库读取 Mach 计数器。版本、节点检查、管理握手和只读版本查询使用同一[发行架构名](../packaging/README.md)。ARM32 额外从构建信息中核对 ARM 代际，ARM32 和 MIPS 构建均须使用软浮点才能匹配发行包。

| 路径 | 当前职责 | 实现状态 |
| --- | --- | --- |
| `cmd/viorka-agent`、`internal/app` | CLI 入口、参数解析、`doctor`、`config-check`、`update-check` 与退出码 | 已实现 |
| `internal/version` | 唯一版本号常量 `Version`（CLI 与 `system.hello` 共用） | 已实现 |
| `internal/config` | `agent.json` 严格解析与校验、`network_filter`、`tcp_probe`、`dns_fallback_servers` | 已实现（不含引擎配置 staging） |
| `internal/network` | 系统优先、仅在 `net.DNSError` 时回退 DNS over TCP 的解析器与拨号器 | 已实现 |
| `internal/state` | 私有状态目录锁（Unix `flock` 或 Windows `LockFileEx`）、`identity.json`、遥测设置快照与月/日流量账本 `traffic.dat` | 已实现 |
| `internal/connection` | 注册/换钥重注册、进程级 `sessionCoordinator`、Origin 迁移、管理 WSS 循环、重连退避与完整 Telemetry v3 调度/传输/补传状态机 | 已实现 |
| `internal/collector` | 系统资产、Linux CPU 核数、fast/full/public_ip/uptime 采集、去重本地文件系统、底层整盘 I/O 汇总、公网 IP 诊断与 TCP 线路探测 | 已实现，支持 Linux、FreeBSD、macOS 和 Windows，详见[指标口径](MONITORING.md) |
| `internal/probeinstall` | FreeBSD rc.d、macOS launchd 和 Windows SCM 安装、升级恢复与安全卸载 | 仅本机安装命令可用 |
| `internal/executor` | `node.inspect`、`traffic.calibrate`、`engine.*` 参数校验与本地任务 Journal（`tasks.json`、`engine-tasks.json`） | 已实现 |
| `internal/runtime` | `Managed` 托管运行时：按架构和 libc 选包、流式下载与版本校验、`sing-box`/`Xray`/`Realm` 渲染与校验、预检、systemd、OpenRC 与容器进程管理、回滚、只读恢复与 Relay 探测 | 已实现（`engine.go` 中的 `Engine` 接口当前无实现体） |
| `internal/updater` | GitHub Release 只读检查、Ed25519 签名验证、独立监管进程 `viorka-agent-supervisor` 切换与试运行回滚 | 已实现 |
| `protocol/v1` | 与 Panel `api/agent/v1` 同步的 Schema、生成模型 `models.gen.go`、严格编解码器、语义校验器与 `engine-releases.json` | 已实现 |
| `internal/supervisor` | 进程监管预留包 | 仅 `doc.go` 占位（实际监督分别位于 `internal/runtime` 与 `internal/updater`） |
| `internal/runtime/{singbox,xray,realm}` | 引擎子包预留目录 | 仅 `doc.go` 占位（实际适配器位于 `internal/runtime/*.go`） |

## 3. 能力协商与协议边界

外层消息封装固定为 `protocol_version: "1.0"`。连接建立后，Agent 在 `system.hello` 中按实际运行环境与配置动态声明能力，Panel 只能派发双方协商确认的操作：

| 声明条件 | 能力标识 | 用途 |
| --- | --- | --- |
| 始终声明 | `node.inspect`、`node.inventory.v1`、`panel.origin.v1`、`system.session.renewal.v1` | 节点检查、OS 与公网 IP 资产上报、Panel 地址迁移、管理连接原地续期 |
| 始终声明 | `panel.user_agent.v1` | 处理 `panel.user_agent`，以同修订的 `panel.user_agent_result` 确认并在值改变后重连 |
| 全部发行平台 | `node.cpu_cores.v1` | Linux 读取 CPU 亲和掩码，原生探针使用 `runtime.NumCPU()` |
| Linux `amd64`/`arm64`，非 DSM，签名构建且官方受管服务匹配 | `agent.update.v1` | Panel 触发的签名自更新与试运行回滚 |
| Linux `amd64`/`arm64` + root + systemd、OpenRC 或无 init 容器，排除 DSM 与纯探针 | `engine.manage.v9`、`engine.endpoints.v1`、`engine.recovery.v1`，以及所选引擎支持的能力 | 托管引擎全生命周期、已发布公网入口备份、恢复核对。配置 `engine` 时声明 `engine.profile.<engine>.v1` |
| `telemetry_v3` 为 `true`（默认） | `node.telemetry.v3`、`node.telemetry.activation.v1`、`node.telemetry.wss.v1`、`node.traffic.v1`、`node.traffic.daily.v1`、`node.uptime.slow.v1`、`node.tcp_probe.v2`、`node.tcp_probe.settings.v2`、`node.tcp_probe.expanded.v1` | Telemetry v3 采集、激活确认、单 WSS 上报、计费周期流量、日流量、慢速运行时长、线路探测与远程配置 |
| Linux 且 `telemetry_v3` 为 `true` | `node.resources.v1` | Agent RSS、可见 cgroup v2 内存和 PID 额度 |

## 4. 管理连接与并发模型

1. `sessionCoordinator` 绑定 `(PanelURL, NodeID, PrivateKey)`，串行执行 HTTPS Challenge-Response。管理 WSS 可原地续期。若续期无法完成，Agent 在原凭证到期前 30 秒主动轮换连接。
2. 单个 reader goroutine 读取文本消息，并在解码前执行每分钟 120 条和入队容量限制。入站队列最多 8 条，累计原始消息最多 256 KiB，达到上限后断开连接。主循环串行写出应用消息，单次写入最多 5 秒。
3. 主循环优先发送 Telemetry 控制回执和 `node.heartbeat`，入站队列清空后再发送指标帧。每次至多一个异步 WebSocket `Ping` 等待 `Pong`，最长 10 秒。等待期间继续处理应用消息。底层 WebSocket 库负责串行写出控制帧和应用帧。
4. Agent 在进程内串行执行节点任务、引擎任务、证书任务与公网入口备份。
   - `node.inspect` 和 `traffic.calibrate` 在终态已持久化后依次发出确认与结果。引擎和证书任务在开始时确认，结果以实际执行为准。
   - 管理 WSS 断开后，正在执行的任务沿用原期限，Agent 可以开始重连。新会话收到内容一致的任务后，可将结果关联到新的 attempt。当前会话最多暂存一条其他未确认任务。公网入口备份每个托管引擎最多暂存最新一份。执行期间延后自更新。
   - 接受新 `agent.update` 时，Agent 先保存幂等键摘要和任务身份，再将 `pending` 更新计划写入 `.agent-update.json` 并返回 `task.ack`（`accepted`）。按需监管模式下，Agent 排空采集并释放状态锁，以同一服务 PID 切换成独立更新监管器。无 init 容器由常驻监管程序持有服务锁，Agent 通过 pidfd 通知它读取任务。两种方式都在准备期间运行旧版 Agent，试运行及回滚完成后才继续接收管理任务。在更新处于已派发、已接收或运行中时，Panel 暂停领取同一节点的其他任务。
5. **断线重连与关闭**：
   - 临时断线采用基础 1 秒起步、每次翻倍至上限 30 秒的指数退避，并叠加 `[0, delay/2)` 随机抖动；会话健康存活超过 1 分钟后重置退避。
   - 遇到 `ErrIdentityRejected`（含 HTTP 401/403）或 `*tls.CertificateVerificationError` 立即终止进程（401 返回退出码 `77`），不通过自动重新注册绕过吊销。
   - 收到 `SIGINT`/`SIGTERM` 时先向在线 WSS 发送关闭码 `4001`，再等待资产采集与 Telemetry runner（含流量账本最终保存）在 10 秒内收敛退出。

## 5. 本地目录与状态布局

Agent 自身数据与托管代理引擎目录物理隔离：

| 目录 / 文件 | 权限 | 用途 |
| --- | --- | --- |
| `~/.viorka-agent/agent.json` | `0600` | 本地 bootstrap 配置（可由 `--config` 覆盖） |
| `~/.viorka-agent/viorka-agent` | `0700` | Agent 主二进制（安装器默认路径） |
| `~/.viorka-agent/viorka-agent-supervisor` | `0700` | 签名发行版自更新监管二进制 |
| `~/.viorka-agent/.agent-update.json` | `0600` | 自更新状态机与试运行记录 |
| `~/.viorka-agent/.agent-update-history.json` | `0600` | 最多 128 条更新身份与历史回执，兼容旧监管程序重写当前记录 |
| `<state_dir>/` | `0700` | Agent 私有状态目录（拒绝符号链接） |
| `<state_dir>/agent.lock` | `0600` | 单实例内核 `flock` 锁文件 |
| `<state_dir>/identity.json` | `0600` | Ed25519 私钥、`node_id`、`panel_url` 与 `active_origin` |
| `<state_dir>/panel-user-agent.json` | `0600` | 当前节点专用的 Panel 请求头与策略修订，仅启用过此功能时存在 |
| `<state_dir>/reenrollment.json` | `0600` | 显式换钥重注册时的幂等重试密钥缓存 |
| `<state_dir>/node-telemetry-settings.json` | `0600` | 未携带并发字段的 Telemetry v3 设置快照 |
| `<state_dir>/node-telemetry-settings-concurrency.json` | `0600` | 携带并发字段的完整设置快照，启动时使用两份快照中版本较高的一份 |
| `<state_dir>/traffic.dat` | `0600` | 带 SHA-256 校验封装的月/日流量与校准账本 |
| `<state_dir>/tasks.json` | `0600` | 节点级任务（`node.inspect`、`traffic.calibrate`）幂等 Journal |
| `<state_dir>/calibration-errors.json` | `0600` | 校准失败的补充原因，最多 1000 条，单独使用不能确认执行结果 |
| `<state_dir>/engine-tasks.json` | `0600` | 引擎任务执行意图、阶段检查点与终态 Journal（`engine.recover` 跳过此文件） |
| `/var/lib/viorka-engines/<engine>/` | `0700` | 托管引擎专属目录（二进制、配置、`state.json`、`published-endpoints.json`） |

## 6. 资源与吞吐边界

- **管理连接**通常为 1 条出站 WSS。启用 Telemetry v3 时，Panel 必须协商 `node.telemetry.wss.v1`，普通和实时遥测共用管理连接。HTTPS 处理注册和会话引导。
- **网络诊断**在纯探针和配置 `engine` 的节点上共享 2 个并发名额，涵盖线路探测、公网 IP 查询和按需 REALITY 探测。Panel 将低资源并发上限设为大于 2 时，超出部分仅供该轮线路探测使用。REALITY 同时最多运行 1 个请求，名额不足时返回 `busy`。周期线路探测到达轮次超时时只发布已完成的结果。管理连接独立于诊断额度。
- **消息与缓存**的 WSS 单帧上限为 64 KiB，证书同步任务和引擎恢复终态回执上限为 128 KiB。本地未确认指标默认最多 512 KiB、512 条，可设为 256 KiB、256 条或 1 MiB、1024 条。单批指标编码限制为 56 KiB。
- **状态文件上限**：通用状态文件上限 4 MiB，两份遥测设置快照各自上限 64 KiB，`traffic.dat` 上限 256 KiB，`tasks.json` 与 `engine-tasks.json` 各自最多保留 1000 条记录（截止时间超过 24 小时可清理）。
- **下载流式落盘**：引擎安装包与自更新包均限制最大 128 MiB，解压落盘采用 32 KiB 固定缓冲区直接写入目标私有目录，避免占用 `/tmp`（常见 tmpfs）内存。
