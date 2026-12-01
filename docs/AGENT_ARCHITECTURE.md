# Viorka Agent 架构说明

Viorka Agent 是面向 VPS、NAT VPS 与受限网络环境的轻量节点控制器，独立于 Panel 仓库（`github.com/vioira/viorka`）进行构建与发布。

## 1. 总体数据流与边界

```mermaid
flowchart TB
  Panel["Viorka Panel (HTTPS / WSS)"] <-->|"HTTPS Session + Outbound WSS"| Conn["internal/connection"]
  Panel <-->|"HTTPS POST (Telemetry v3)"| Conn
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

技术栈：Go 1.26.0（见 `go.mod`），标准库为主，唯一第三方依赖为 `github.com/coder/websocket v1.8.14`，面向 `linux/amd64` 与 `linux/arm64` 支持 `CGO_ENABLED=0` 静态构建。

| 路径 | 当前职责 | 实现状态 |
| --- | --- | --- |
| `cmd/viorka-agent`、`internal/app` | CLI 入口、参数解析、`doctor`、`config-check`、`update-check` 与退出码 | 已实现 |
| `internal/version` | 唯一版本号常量 `Version`（CLI 与 `system.hello` 共用） | 已实现 |
| `internal/config` | `agent.json` 严格解析与校验、`network_filter`、`tcp_probe`、`dns_fallback_servers` | 已实现（不含引擎配置 staging） |
| `internal/network` | 系统优先、仅在 `net.DNSError` 时回退 DNS over TCP 的解析器与拨号器 | 已实现 |
| `internal/state` | `0700` 状态目录锁（`agent.lock`）、`identity.json`、`node-telemetry-settings.json` 与月/日流量账本 `traffic.dat` | 已实现 |
| `internal/connection` | 注册/换钥重注册、进程级 `sessionCoordinator`、Origin 迁移、管理 WSS 循环、重连退避与完整 Telemetry v3 调度/传输/补传状态机 | 已实现 |
| `internal/collector` | 系统资产、Linux CPU 核数、fast/full/public_ip/uptime 采集、去重本地文件系统、底层整盘 I/O 汇总、公网 IP 诊断与 TCP 线路探测 | 已实现（Linux 主机指标；非 Linux 显式报 `unsupported_platform`） |
| `internal/executor` | `node.inspect`、`traffic.calibrate`、`engine.*` 参数校验与本地任务 Journal（`tasks.json`、`engine-tasks.json`） | 已实现 |
| `internal/runtime` | `Managed` 托管运行时：固定清单流式下载、Alpine 3.21 `gcompat` 修复、`sing-box`/`Xray`/`Realm` 渲染与校验、预检、systemd/OpenRC 管理、回滚、只读恢复与 Relay 探测 | 已实现（`engine.go` 中的 `Engine` 接口当前无实现体） |
| `internal/updater` | GitHub Release 只读检查、Ed25519 签名验证、独立监管进程 `viorka-agent-supervisor` 切换与试运行回滚 | 已实现 |
| `protocol/v1` | 与 Panel `api/agent/v1` 同步的 Schema、生成模型 `models.gen.go`、严格编解码器、语义校验器与 `engine-releases.json` | 已实现 |
| `internal/supervisor` | 进程监管预留包 | 仅 `doc.go` 占位（实际监督分别位于 `internal/runtime` 与 `internal/updater`） |
| `internal/runtime/{singbox,xray,realm}` | 引擎子包预留目录 | 仅 `doc.go` 占位（实际适配器位于 `internal/runtime/*.go`） |

## 3. 能力协商与协议边界

外层消息封装固定为 `protocol_version: "1.0"`。连接建立后，Agent 在 `system.hello` 中按实际运行环境与配置动态声明能力，Panel 只能派发双方协商确认的操作：

| 声明条件 | 能力标识 | 用途 |
| --- | --- | --- |
| 始终声明 | `node.inspect`、`node.inventory.v1`、`panel.origin.v1` | 只读节点检查、OS/公网 IP 资产上报、Panel 公开地址迁移 |
| `GOOS == "linux"` | `node.cpu_cores.v1` | 逻辑 CPU 核数（`/proc/self/status` `Cpus_allowed_list`） |
| 签名构建且官方受管服务匹配 | `agent.update.v1` | Panel 触发的签名自更新与试运行回滚 |
| Linux `amd64`/`arm64` + root + systemd/OpenRC | `engine.manage.v8`、`engine.endpoints.v1`、`engine.recovery.v1`、`engine.outbound.shadowsocks.v1`、`engine.relay.probe.v1` | 托管引擎全生命周期、已发布公网入口备份、恢复核对、Shadowsocks 共享出口、Realm 线路检查 |
| `telemetry_v3` 为 `true`（默认） | `node.telemetry.v3`、`node.telemetry.activation.v1`、`node.traffic.v1`、`node.traffic.daily.v1`、`node.uptime.slow.v1`、`node.tcp_probe.v2`、`node.tcp_probe.settings.v2`、`node.tcp_probe.expanded.v1` | Telemetry v3 监控、激活确认、计费周期/日流量、慢速运行时长、TCP 线路探测与远程配置 |
| Linux 且 `telemetry_v3` 为 `true` | `node.resources.v1` | Agent RSS、可见 cgroup v2 内存和 PID 额度 |

## 4. 管理连接与并发模型

1. **会话协调（`sessionCoordinator`）**：进程内单一协调器绑定 `(PanelURL, NodeID, PrivateKey)`，串行执行 Challenge-Response 签发；缓存会话令牌供管理 WSS 与 Telemetry HTTP POST 共用，在到期前 30 秒统一触发刷新并轮换连接，使用本地 `generation` 防止旧请求结果覆盖新会话。
2. **单 reader / 单 writer**：管理 WSS 使用一个独立 reader goroutine 读取文本帧（单帧上限 64 KiB，入队缓冲 8 条，超限断开），主事件循环作为唯一 writer 串行写出（单次写超时 5 秒）。入站速率限制为每分钟 120 条消息。
3. **控制优先调度**：主循环优先写出 Telemetry 控制回执（`node.settings.v3_result`、`node.metrics.demand_result`）与心跳（`Ping` + `node.heartbeat`），仅在入站队列为空时才发送 WSS 监控指标帧，避免监控流量阻塞任务或心跳。
4. **任务并发约束**：
   - `node.inspect` 与 `traffic.calibrate` 在会话循环内同步执行。
   - 引擎与证书任务在 Agent 进程内串行执行。管理 WSS 断开后，正在执行的任务沿用原期限，Agent 可以立即开始重连。新会话重新收到内容一致的任务时，可确认对应 attempt 并在原任务结束后发回结果。其他引擎任务最多暂存一条，只有开始执行时才确认；连接中断时由 Panel 按租约重投。引擎任务执行期间延后自更新。
   - 接受新 `agent.update` 时，Agent 将 `pending` 更新计划写入 `.agent-update.json` 并返回 `task.ack`（`accepted`）。平时由服务管理器直接监管 Agent。接到更新后，Agent 排空采集并释放状态锁，以同一服务 PID 切换成独立更新监管器。监管器在准备期间运行旧版 Agent，校验、切换及试运行结束后重新进入单 Agent 模式。在更新处于已派发、已接收或运行中时，Panel 暂停领取同一节点的其他任务。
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
| `<state_dir>/` | `0700` | Agent 私有状态目录（拒绝符号链接） |
| `<state_dir>/agent.lock` | `0600` | 单实例内核 `flock` 锁文件 |
| `<state_dir>/identity.json` | `0600` | Ed25519 私钥、`node_id`、`panel_url` 与 `active_origin` |
| `<state_dir>/reenrollment.json` | `0600` | 显式换钥重注册时的幂等重试密钥缓存 |
| `<state_dir>/node-telemetry-settings.json` | `0600` | Panel 下发的持久化 Telemetry v3 与日志等级设置 |
| `<state_dir>/traffic.dat` | `0600` | 带 SHA-256 校验封装的月/日流量与校准账本 |
| `<state_dir>/tasks.json` | `0600` | 节点级任务（`node.inspect`、`traffic.calibrate`）幂等 Journal |
| `<state_dir>/engine-tasks.json` | `0600` | 引擎任务执行意图、阶段检查点与终态 Journal（`engine.recover` 跳过此文件） |
| `/var/lib/viorka-engines/<engine>/` | `0700` | 托管引擎专属目录（二进制、配置、`state.json`、`published-endpoints.json`） |

## 6. 资源与吞吐边界

- **连接数**：常态维护 1 条出站管理 WSS，以及无实时订阅时复用的 HTTPS Telemetry POST 连接。
- **消息与缓存上限**：WSS 单帧 64 KiB（`engine.recover` 终态回执特例 128 KiB），HTTP Telemetry 请求体 1 MiB，本地未确认指标内存补传缓冲默认 512 KiB / 512 条（可选 1 MiB / 1024 条），单批指标编码限制 56 KiB。
- **状态文件上限**：通用状态文件上限 4 MiB，`node-telemetry-settings.json` 上限 16 KiB，`traffic.dat` 上限 256 KiB，`tasks.json` 与 `engine-tasks.json` 各自最多保留 1000 条记录（截止时间超过 24 小时可清理）。
- **下载流式落盘**：引擎安装包与自更新包均限制最大 128 MiB，解压落盘采用 32 KiB 固定缓冲区直接写入目标私有目录，避免占用 `/tmp`（常见 tmpfs）内存。
