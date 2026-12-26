# 本地配置与状态管理

Agent 采用分层配置模型：本地 `agent.json` 仅保存启动参数，不存放注册令牌或长期会话凭证；身份、监控设置、流量账本与任务 Journal 各自存放在受限权限的状态文件中。

## 1. Bootstrap 配置文件（`agent.json`）

`config-check`、`register`、`run` 默认读取 `~/.viorka-agent/agent.json`，可通过 `--config PATH` 指定。解析器启用严格校验，拒绝未知字段和尾随内容；JSON 中的路径不自动展开 `~`。

FreeBSD 和 macOS 系统服务显式读取 `/var/db/viorka-agent/agent.json`，Windows 服务读取 `%ProgramFiles%\ViorkaAgent\agent.json`。这些服务要求配置保存在私有安装目录内，并将 `state_dir` 固定为同目录的 `state` 子目录。三个平台的 CLI 与服务均要求 `"probe_only": true`，拒绝 `engine` 和 `engine_session_limits`。Windows 的 JSON 路径需转义反斜杠，推荐沿用安装器生成的绝对路径。

以下 Linux 示例校验配置文件格式，不连接 Panel。

```bash
viorka-agent config-check --config examples/agent.example.json
```

检查本地注册状态（会加锁打开 `state_dir`，必要时创建空目录与 `agent.lock`，仅反映本机状态）：

```bash
viorka-agent config-check --config /root/.viorka-agent/agent.json --registration-status
```

### 字段参考

| 字段 | 类型 | 必填 | 默认值 | 校验规则与说明 |
| --- | --- | --- | --- | --- |
| `panel_user_agent` | `string` | 否 | 空 | 仅引导 Panel HTTPS 与 WSS，可在首次连接前指定。保存过面板下发的策略后以后者优先。 |
| `panel_url` | `string` | 是 | 无 | 必须为 `https://` Origin，包含有效主机名或 IP 地址，IPv6 使用方括号。可选端口为 1–65535。禁止用户信息、路径及查询或片段分隔符，包括末尾单独的 `?` 和 `#` |
| `node_name` | `string` | 是 | 无 | 非空白字符串，作为本地启动标签 |
| `state_dir` | `string` | 是 | 无 | 非空白路径，存放身份、设置、账本与任务 Journal |
| `log_level` | `string` | 否 | `"warn"` | 支持 `debug`、`info`、`warn`、`error`；收到 Panel 下发等级后以持久化远程设置为准 |
| `ca_file` | `string` | 否 | `""` | 可选私有 CA PEM 文件路径，附加至系统信任池并继续严格校验主机名 |
| `telemetry_v3` | `bool` | 否 | `true` | `true` 启用 Telemetry v3 协商；`false` 明确关闭监控采集与上报 |
| `probe_only` | `bool` | 否 | `false` | 只运行探针，关闭引擎管理、恢复、证书、REALITY 探测及引擎计量。与 `engine` 和 `engine_session_limits` 互斥 |
| `engine` | `string` | 否 | 省略 | 低资源节点选 `realm`、`sing-box` 或 `xray`。仅为选定引擎接受安装和运行任务，显式停止、卸载和恢复核对仍可处理已有引擎 |
| `engine_session_limits` | `object` | 否 | 省略 | 为选定引擎配置会话策略。字段支持情况见低资源说明 |
| `telemetry_buffer_bytes` | `int` | 否 | `0`（按节点配置选默认值） | 未确认指标内存补传上限，可设为 `262144`（256 KiB / 256 条）、`524288`（512 KiB / 512 条）或 `1048576`（1 MiB / 1024 条）。选定 `engine` 或启用 `probe_only` 时默认 256 KiB，其余默认 512 KiB |
| `dns_fallback_servers` | `string[]` | 否 | `[]` | 最多 3 个不重复单播 `IP:port`（端口 `1..65535`，拒绝域名、组播、未指定地址与 IPv6 zone） |
| `network_filter` | `object` | 否 | 默认过滤 | 可选 `include` / `exclude` 网卡匹配规则 |
| `tcp_probe` | `object` | 否 | `null` | 本地 TCP 探测目标与超时。协商远程设置后，Panel 可覆盖目标列表 |

## 纯探针模式

新装时使用 `--probe-only`，已有配置可显式设置 `"probe_only": true` 并重启 Agent。可先运行 `viorka-agent config-check --config /root/.viorka-agent/agent.json --require-probe-only` 核实配置。省略 `engine` 仍允许在有能力的主机上管理受支持引擎。切换到纯探针后，现有代理进程继续运行，Agent 不再处理引擎任务，包括停止、卸载与恢复。

该模式保留节点检查、Telemetry v3、主机流量账本及 TCP/ICMP 探测。公网 IP 与网络探测共享两个并发名额，仍接受 Panel 的全局及节点专属探测设置。保持 `telemetry_v3` 开启才能采集和上报监控。纯探针合并常规写盘，详见[账本保存节奏](MONITORING.md#5-月流量账本校准与日流量)。

FreeBSD、macOS、Windows、ARM32、MIPS、群晖 DSM 和使用 procd 的系统要求 `probe_only` 为 `true`。安装器会为新节点自动写入，Linux 前台安装也适用。Linux ARM64、AMD64 上由官方 procd 监管服务启动的签名探针可在 Panel 开启自动更新或手动升级，仍禁止管理引擎。其他上述环境使用安装器升级。可运行 `viorka-agent update-check` 查询当前架构的可用版本。

Linux 上，无 root 权限或缺少受支持的引擎管理环境时，新装默认开启纯探针。此时显式指定 `--engine` 会在注册前被拒绝。已有配置不会被安装器改写。运行时也会核实当前权限和服务管理能力，缺少能力时不读取引擎恢复记录，不声明引擎能力。

## 低资源 NAT VPS

新节点可给安装脚本传入 `--engine=realm`、`--engine=sing-box` 或 `--engine=xray`。纯 TCP/UDP 中转选 Realm，订阅节点按入口协议和授权变更要求选择引擎。单引擎节点在 systemd 上常驻 Agent 与引擎两个进程，OpenRC 另有两个 `supervise-daemon`。

选定引擎后，配置上限为 8 个启用入口、4 个自定义出站和 16 条路由。共享用户上限为 128 个有效授权，sing-box 另限制 512 条预估用户路由和 256 个带计量标记的出站。已有节点可显式更改本地 `engine` 并重启 Agent。启动引擎前，Agent 确认其他受管引擎已停止，并核对即将加载的本地配置和有效授权。已有配置超限时，需先发布符合上限的配置。

`engine_session_limits` 由本地配置选择，重新应用引擎后生效。省略的字段沿用原行为。

| 引擎 | 字段 | 生效范围 |
| --- | --- | --- |
| Realm | `tcp_flows_per_listener`、`udp_flows_per_listener` | 1–4096，按监听端口分别在节点内核限制新增跟踪流。TCP 握手和关闭阶段可能占用额度，UDP 五元组的跟踪寿命由内核决定。需要 Linux nftables 连接跟踪及 `CAP_NET_ADMIN` |
| Realm | `udp_idle_seconds` | 1–900 秒，Realm 原生释放空闲 UDP 转发会话 |
| Xray | `tcp_idle_seconds` | 1–900 秒，应用于 HTTP 和 SOCKS5 的代理 TCP 隧道 |

不受选定引擎和入口支持的策略会被拒绝。Realm 内核流量上限和引擎空闲回收分别生效。供应商 NAT 网关的配额、跟踪和空闲时钟由供应商控制。Xray 启用 TCP 空闲回收时使用缓冲转发，让原生空闲计时持续生效。

完整示例：

```json
{
  "panel_url": "https://panel.example.com",
  "node_name": "nat-tokyo-01",
  "state_dir": "/root/.viorka-agent/state",
  "log_level": "warn",
  "telemetry_v3": true,
  "telemetry_buffer_bytes": 524288,
  "dns_fallback_servers": ["192.0.2.53:53"],
  "network_filter": {
    "include": ["wg-public"],
    "exclude": ["eth-backup"]
  },
  "tcp_probe": {
    "targets": ["example.com:443"],
    "timeout_ms": 1000
  }
}
```

## 2. 可选配置详解

### 2.1 日志等级（`log_level`）

`log_level` 为最低输出阈值：

- `error`：仅错误与退出失败。
- `warn`（默认）：警告与错误。
- `info`：额外输出每分钟一条 `Telemetry status`、引擎任务起止与连接信息。
- `debug`：额外输出设置应用诊断、引擎执行阶段详情及每目标每轮 `TCP probe` 诊断。

`run` 的启动、握手成功、连接断开重试与停止消息不受 `log_level` 过滤，输出到服务日志（前台为 `stderr`，新版 OpenRC 模板为本地 syslog）。

在启用 `telemetry_v3` 并完成协商后，Panel 可通过 `node.settings.v3` 动态下发日志等级并原子写入对应的遥测设置快照。重启时若存在已保存的远程等级，优先于本地 `agent.json` 中的 `log_level`；远程设置省略等级时默认按 `warn` 处理。

### 2.2 备用 DNS（`dns_fallback_servers`）

配置备用 DNS 后，解析器（`internal/network/dns.go`）仍优先使用系统默认解析器；**仅当发生真实 `net.DNSError`（解析失败或超时）时**，才按配置顺序使用标准库纯 Go 解析器通过 **DNS over TCP** 尝试备用服务器，不依赖 UDP，也不修改宿主机 `/etc/resolv.conf`。

- 单次 DNS 尝试预算不超过 1 秒，并受调用方整体 deadline 约束。
- 系统 DNS 解析成功后，TCP 建连失败或 TLS 错误不会触发备用 DNS。
- 生效范围：Panel HTTPS/WSS 连接、资产与监控公网 IP 探测、TCP 线路探测、`doctor --panel` / `--public-ip` 以及 `update-check --config PATH`。HTTPS/WSS 仍使用原始域名校验 TLS 主机名。

### 2.3 网卡过滤（`network_filter`）

Panel 指定的精确网卡白名单临时覆盖本地过滤规则。清空名单后，Telemetry v3 恢复本地 `network_filter` 和对应的 `filter_revision`，重新建立速率基线并保留账本累计值。

- 默认排除：`lo`、`docker*`、`veth*`、`br*`、`tun*`、`wg*`、`tailscale*`、`zerotier*`、`tap*`。FreeBSD 和 macOS 还排除 `lo0`、`utun*`、`awdl*` 和 `llw*`。Windows 的协议网卡名为 `if` 加接口索引，回环为 `lo`。
- 优先级：先应用默认排除，再应用 `include` 覆盖默认排除，最后应用 `exclude` 强制排除。
- 约束：`include` 与 `exclude` 各最多 64 项，每项 `1..64` 字节且列表内不可重复，仅接受 `[A-Za-z0-9._:-]` 与可选单个末尾 `*` 前缀匹配。
- 规则经规范排序生成稳定的 SHA-256 `filter_revision`，列表重排不改变口径标识。默认排除属于启发式规则，不保证等同服务商计费流量。

### 2.4 本地 TCP 探测（`tcp_probe`）

协商 `node.tcp_probe.status.v1` 且 Panel 在 `node.telemetry.ready` 启用 `probe_status` 后，Agent 在配置应用回执中报告实际来源（`global`、`node` 或 `local`）和目标数量。回执不含本地地址列表。数量为 0 表示没有目标，实际探测结果请查看后续采样。旧 Panel 未启用时保持原有回执格式。

并发上限由 Panel 管理。协商 `node.tcp_probe.concurrency.v1` 后，普通节点使用 `concurrency`，纯探针或显式配置 `engine` 的节点使用 `low_resource_concurrency`。未下发相应字段时分别使用 8 和 2。本地配置文件无需新增字段。并发上限对 TCP 和 ICMP 都生效。

Panel 协商 `node.tcp_probe.settings.v2` 后，可通过 `TelemetrySettings.tcp_probe` 覆盖目标列表。该字段省略时使用本地目标。超时始终由本地配置决定，省略本地 `tcp_probe` 时使用 1000 毫秒。即使配置了目标，Agent 也只在 `node.telemetry.ready` 确认 `tcp_probe: true` 后执行探测。

显式设置 `engine` 的节点在继承模式下使用本地 `tcp_probe`。本地没有目标时，周期线路探测保持停用。Panel 为节点单独指定的 TCP 或 ICMP 目标仍可覆盖本地设置，显式空列表可停用探测。

- `targets`：最多 30 个不重复的 `host:port`（端口 `1..65535`，允许域名及回环、私网、CGNAT 等单播地址，仅过滤 `0.0.0.0`、`::` 等未指定地址及多播地址）。
- `timeout_ms`：本地 `tcp_probe` 非空时必填，范围 `100..1000` 毫秒（覆盖 DNS 解析与 TCP 建连总预算）。
- 采集周期与统计窗口固定为 20 秒与 120 秒。旧配置需要删除 `interval_seconds` 和 `window_seconds`。

### 2.5 指标补传缓冲（`telemetry_buffer_bytes`）

默认 `524288`（512 KiB，上限 512 条），低内存节点可设为 `262144`（256 KiB，上限 256 条），或按历史保留需求设为 `1048576`（1 MiB，上限 1024 条）。Panel 远程设置无法提高本地预算。预算统计待发送、发送中与最新快照共享的已编码采样数据。进程 RSS 还受 Go 堆和临时编解码分配影响。详细队列与补传规则见 [监控文档](MONITORING.md#4-内存补传缓冲与失败退避)。

## 3. 配置分层与本地状态文件

| 层级 | 来源 | 存储位置与权限 | 说明 |
| --- | --- | --- | --- |
| Bootstrap | 本地运维/安装器 | `agent.json`（`0600`） | Panel 初始地址、状态路径与本地运行参数 |
| Panel User-Agent | 安装引导或已认证 WSS 下发 | `<state_dir>/panel-user-agent.json`（Unix `0600`） | 初始 Panel 地址、节点 ID、修订与请求头值 |
| Identity | 本地生成 + 注册响应 | `<state_dir>/identity.json`（`0600`） | Ed25519 私钥、`node_id`、`panel_url`、`active_origin` |
| Remote Settings | Panel `node.settings.v3` | `<state_dir>/node-telemetry-settings.json` 或带并发字段的 `<state_dir>/node-telemetry-settings-concurrency.json`（`0600`） | 单调 `revision`、采集/上报周期、日志等级、流量与探测设置 |
| Traffic Ledger | Agent 本地采集与校准 | `<state_dir>/traffic.dat`（`0600`） | 带 SHA-256 校验的月计费周期累计、日流量与校准幂等记录 |
| Task Journal | Agent 任务执行器 | `<state_dir>/tasks.json`、`<state_dir>/engine-tasks.json`、`<state_dir>/certificate-tasks.json`（`0600`） | 幂等去重、阶段检查点与终态结果。读取时核对任务标识、资源与回执，拒绝 `null` 和损坏记录并保留原文件 |
| Engine State | 托管引擎运行时 | `/var/lib/viorka-engines/<name>/state.json`（`0600`） | 托管引擎 ID、Observed Revision、配置与运行意愿 |

### 状态目录安全要求

- Unix 使用当前用户所有的 `0700` 目录，拒绝末级符号链接。`agent.lock` 使用非阻塞排他 `flock`。写入时先同步同目录的 `.pending-*`，原子替换后再同步目录。
- Unix 使用 `O_NOFOLLOW|O_NONBLOCK|O_CLOEXEC` 打开文件，按文件描述符检查普通文件、精确 `0600`、单硬链接及当前 UID。Windows 通过文件句柄检查类型、硬链接数、所有者及私有 DACL，拒绝路径重解析点。系统服务目录仅允许 SYSTEM 和本地管理员组访问。使用 `LockFileEx` 独占状态，写入后同步并用 `MoveFileEx` 写穿替换。表中八进制权限仅适用于 Unix。
- 两份遥测设置快照各自上限为 64 KiB，`traffic.dat` 上限为 256 KiB。身份与任务 Journal 等通用状态文件上限为 4 MiB。文件损坏或不满足访问限制时保留原文件。

### 全局节点 User-Agent

默认沿用 HTTP 客户端的请求头。需手工引导时，`panel_user_agent` 可填 1 到 192 个可打印 ASCII 字符，禁止首尾空格、双引号与反斜杠。已有面板策略时修改启动配置不会覆盖它。仅 Panel 的注册、挑战、会话及 WSS 握手使用此头，下载更新、探针和第三方请求不使用它。

支持 `panel.user_agent.v1` 的 Agent 会在已认证 WSS 接收全局修订。保存成功后以新值重新连接，重复下发相同值不触发重连。旧修订或同一修订不同值会被拒绝。面板关闭已配置的策略时下发空值，恢复默认请求头。不要将状态文件复制到其他节点。

## 4. Panel 公开地址迁移（`panel.origin.v1`）

注册和迁移使用 HTTPS Origin，端口范围为 1 至 65535。建议直接使用 Panel 激活后的小写 ASCII 域名，省略末尾点和默认端口，IPv6 地址须加方括号。兼容单个末尾点和 IDNA 域名，拒绝用户信息、路径、空端口、查询和片段（包括空的 `?` 或 `#`）。Agent 校验地址时保留签名绑定的原始字符串。

`agent.json` 中的 `panel_url` 是初始信任地址。与支持 `panel.origin.v1` 的 Panel 配合时：

1. 发起 `/api/v1/agents/challenge` 时，若 Panel 返回合法的 `migrate_to` HTTPS Origin，Agent 向新地址请求并验证签名 Challenge，随后向已信任地址提交签名换取会话。
2. 新管理 WSS 握手收到 `hello_ack.origin_migration = true` 后，Agent 将新地址作为 `active_origin` 原子写入 `identity.json`，并在初始心跳上报 `applied_origin`。
3. 后续重启优先使用 `identity.json` 中的 `active_origin` 连接；原有 `node_id`、密钥、任务记录和 `traffic.dat` 保持不变。
4. 若运行中 Panel 触发地址刷新，服务端会以关闭码 `4002` 关闭连接，Agent 立即轮换会话并按上述流程迁移。迁移过渡期内，旧域名需保持可信 HTTPS 指向同一 Panel，以便离线节点恢复后完成迁移。
