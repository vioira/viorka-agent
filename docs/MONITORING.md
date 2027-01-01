# 节点监控与流量账本（Telemetry v3）

Agent 仅实现 **Telemetry v3**（`node.telemetry.v3`），已移除旧版 v1/v2 监控协议及自动回退路径。权威监控契约位于 Panel 仓库的 `api/agent/v1/TELEMETRY_V3.md`。

`agent.json` 中 `telemetry_v3` 默认为 `true`；设为 `false` 可完全停用监控采集与上报，不影响管理连接、任务执行或代理引擎。

## 1. 协商与启动激活

1. 管理 WSS 握手（`system.hello`）声明 `node.telemetry.v3` 及可选扩展能力：`node.telemetry.activation.v1`、`node.traffic.v1`、`node.traffic.daily.v1`、`node.uptime.slow.v1`、`node.tcp_probe.v2`、`node.tcp_probe.settings.v2`、`node.tcp_probe.expanded.v1`、`node.tcp_probe.concurrency.v1`、`node.icmp_probe.v1`。
2. 握手完成后，Agent 在 10 秒内等待 Panel 发送 `node.telemetry.ready`（携带初始 `TelemetrySettings` 与本会话启用的扩展标志）；超时会断开重连（`ready_timeout`），不回退旧协议。
3. Agent 校验设置，在私有状态目录中原子写入一份完整快照（`0600`）。含并发字段的版本写入 `node-telemetry-settings-concurrency.json`，其余版本写入 `node-telemetry-settings.json`，成功后回传 `node.settings.v3_result`（`state: "applied"`）。若双方启用 `activation_ack`，须再收到关联该消息的 `node.telemetry.activated` 后才开始发送指标。
4. 新版 Agent 启动时核验两个文件中的节点、Panel 和配置内容，使用版本号较高的一份。同版本内容冲突时拒绝启动。回滚后旧版只读原文件，重连时由 Panel 根据能力重新下发。
5. `telemetryRunner` 在整个 `run` 进程生命周期内复用同一 `run_id` 与计数基线，普通管理连接重连不会重建 CPU、网卡或磁盘基线。

## 2. 采集分组与口径

各平台共用采样时序、计数器回退检测、流量校准、账本和补传逻辑。缺失或失败字段通过错误码与空值表达，不补零。下表的文件路径和整盘 I/O 统计适用于 Linux。Linux 直接读取 `/proc` 与 `/sys`，不调用外部命令。

| 原生探针 | CPU、内存和系统信息 | 网络与存储 |
| --- | --- | --- |
| FreeBSD | `kern.cp_time`、VM 页计数和交换设备、启动时间、进程表、负载、系统版本 | 路由接口表的 64 位字节计数、TCP/UDP PCB 数、根文件系统容量 |
| macOS | Mach 累计 CPU 时间和 VM 统计、交换空间、启动会话 UUID、进程表、负载、系统版本 | `NET_RT_IFLIST2` 的 64 位字节计数、TCP/UDP PCB 数、根文件系统容量 |
| Windows | 系统时间、物理内存、分页文件、启动标识和运行时长、进程数、系统版本 | IP Helper 的接口收发字节、TCP/UDP 端点表、系统卷容量 |

原生探针当前不汇总整盘 I/O，标记 `disk_io_unavailable`。Windows 缺少 Unix 负载均值，标记 `load_unavailable`。三者均不声明 Linux 的 `node.resources.v1`。Windows ICMP 使用 IP Helper，Unix 使用 ICMP 套接字，实际成功率还受权限、路由和防火墙影响。

Windows 网卡在协议中使用 `if` 加接口索引，例如 `if12`，回环为 `lo`。FreeBSD 和 macOS 沿用系统网卡名，默认额外排除 `lo0`、`utun*`、`awdl*` 和 `llw*`。本地 `network_filter.include` 增补默认集合。只统计指定网卡时，在 Panel 流量设置中精确选择接口。

| 分组 | 采集内容 | 调度周期与超时 | 说明 |
| --- | --- | --- | --- |
| `fast` | CPU 占用率（`/proc/stat`）、内存/Swap（`/proc/meminfo`）、TCP/UDP `inuse`（`/proc/net/sockstat{,6}`）、网卡速率与计数（`/proc/net/dev`）、月/日流量视图；未协商慢速时长时附带 `/proc/uptime` | 普通模式按 `C`（1–60s，默认 30s）；实时模式按 `W`（1–5s，默认 2s）；单次超时 5s | 冷启动首次拿到有效网卡基线后 1 秒加采一次 fast，以尽快计算初始速率；速率差值窗口上限 600s |
| `full` | 系统负载（`/proc/loadavg`）、当前命名空间进程数（`/proc` 枚举上限 65536）、去重本地文件系统容量、底层整盘磁盘 I/O 汇总、OS Release；启用探测时附带最新 `tcp_probes` 快照 | 始终按 `R`（30–180s，默认 60s）；单次超时 5s | 仅统计本地白名单文件系统（`ext2/3/4`、`xfs`、`btrfs`、`f2fs`、`jfs`、`reiserfs`、`nilfs2`、`bcachefs`、`vfat`、`exfat`、`ntfs3`，以及挂载在 `/` 的 `overlay`、`overlayfs`、`simfs`、`zfs`），最多 32 个去重文件系统，使用 `O_PATH\|O_DIRECTORY\|O_NOFOLLOW`、`fstat` 和 `fstatfs`；磁盘 I/O 排除 `loop*`/`ram*`/`zram*`/`sr*`、分区及有 `slaves` 的堆叠设备（最多 64 设备），汇总字节速率、IOPS、IOPS 加权 await 与最高 util |
| `public_ip` | 固定来源公网 IPv4/IPv6；协商 `node.uptime.slow.v1` 后附带主机运行时长 | 每 600s 刷新一次，缓存复用保持原 `sampled_at` 与序号；单次总超时 22s（worker 24s） | 直连出站、不走代理、不跟重定向、校验公网地址；IPv4 顺序为 `visa.cn/cdn-cgi/trace` → `qualcomm.cn/cdn-cgi/trace` → `api.ipify.org`，IPv6 顺序为 `api6.ipify.org` → `ipv6.icanhazip.com` → `cloudflare.com/cdn-cgi/trace` |
| `tcp_probe` | 最多 30 个目标，Panel 默认下发 TCP 建连（`主机:端口`，未指定端口时使用 443），可选 ICMP Echo（`icmp:主机`） | 独立 worker 固定每 20s 一轮，统计窗口固定 120s（每目标最多 6 个样本）。单目标超时由本地配置设为 100–1000ms，默认 1000ms | `node.telemetry.ready` 确认 `tcp_probe: true` 后才探测。ICMP 另需协商 `node.icmp_probe.v1`，优先使用非特权 ping socket，系统禁止时尝试原始套接字。DNS 解析后仅过滤 `0.0.0.0`、`::` 等未指定地址与多播地址，按顺序直连首个可用单播地址（含回环、内网、CGNAT 等受限地址）；RTT 不含 DNS；上报中位数 `ping`（全败为 `-1`）与整数商 `loss`；不发 TLS/HTTP 业务载荷 |

Linux 容量采集优先读 `/proc/self/mountinfo`，读取或解析失败时改读 `/proc/mounts`。两者均限制为 256 KiB、4096 行、128 个本地候选挂载。先采集根目录，再按挂载表设备号、目录实际设备号和文件系统 ID 去重。容器内的 `/` 若实际指向外层数据卷，不再访问该卷在外层的路径。匿名 overlay 根与块设备的总量、已用量和可用量都相同时，仅合并一次。

已用字节按总块数减空闲块数计算，可用字节按非特权用户可用块数计算。某个目录无法读取时会尝试同设备的其他挂载点。若独立设备仍然采集失败或没有有效容量，`full` 返回 `disk_unavailable`，省略三个容量字段，磁盘 I/O 单独采集。

普通模式默认同时探测 8 个目标，纯探针和显式指定 `engine` 的低资源模式默认 2 个。管理员可在 Panel 的「系统设置 → 通用 → 探测并发上限」分别设置 1 至 30。并发数最多为当前目标数。每个工作协程完成一项后立即领取下一项，最终按配置顺序上报。轮次达到 12 秒上限时只发布已完成的结果，下一轮从未完成的位置继续。

探测目标、超时或生效的并发上限变化时，Agent 取消当前轮次，丢弃旧结果。仅更改域名大小写、末尾根标签或 IP 和端口的等价写法时，保留同一目标的窗口历史。停用探测后不再开始新的目标。Windows 正在执行的同步 ICMP 调用可能要等到单次超时才返回。

本机文件描述符、内存、网络缓冲区耗尽或无法打开 ICMP 套接字时，Agent 跳过受影响目标的本次采样，保留 120 秒窗口内的有效历史。目标拒绝连接、超时和普通 DNS 解析失败仍计入失败率。

资产清单和遥测共享 IPv4、IPv6 两个独立的观测缓存，同一地址族的并发查询共用一次探测。成功观测缓存 5 分钟，连续失败时分别等待 5 分钟、10 分钟，恢复后重置。一次上报只有一个地址采样时间，取已知地址中最早的观测时间；两族均失败时取最近一次失败的时间。运行时长仍保留单独的观测时间。

只采集到一种公网地址时，样本保留另一种地址的 `ipv4_unavailable` 或 `ipv6_unavailable`。心跳和运行日志中的 `ip_error` 表示两种地址均未取得，或采集任务本身失败。需要双栈时，可用 `viorka-agent doctor --public-ip` 分别检查每个来源，并核对相应的地址和默认路由。

另有两个独立于 Telemetry v3 的轻量资产机制：

- **节点资产（`node.inventory.v1`）**：上线及每 5 分钟上报 OS 发行版与公网 IP 快照（24 秒探测超时）。
- **逻辑 CPU 核数（`node.cpu_cores.v1`）**：Linux 下读取 `/proc/self/status` 的 `Cpus_allowed_list`，原生探针采用 Go 运行时可见的逻辑 CPU 数，每小时复查（出错 10 分钟），仅在变化时随心跳上报。

## 3. 周期控制、实时租约与上报连接

设置由 `node.settings.v3` 下发（`connection_mode: "auto_http_wss"`），要求单调递增 `revision`，仅持久化成功后生效：

- **普通模式**。无实时订阅时 `fast` 按 `C` 采集，`full` 与上报按 `R` 执行，允许 `C > R`。修改 `R` 保留 `fast` 相位，逾期后按当前时钟继续。
- **普通上报轮次**。每轮开始时记录各组已入队的最大序号。按队列顺序每次取一批，收到有效确认后再取下一批。原始批次配额根据轮次开始时的待发字节数确定，基础配额为 8 批，最多 29 批。队列清空即停止发送原始样本。若轮次开始时已有封账的历史桶，随后可独立补传 1 批。整轮共用 15 秒，续发不推迟下一轮的 `R` 起算点。等待确认期间照常采集，新样本留待后续上报。失败时停止续发，保留未确认数据并执行原有退避。
- **实时 WSS 模式（有实时订阅）**。Panel 通过 `node.metrics.demand` 下发绑定 `session_generation` 与单调 `demand_revision` 的启用指令，Agent 启动固定 90 秒单调时钟租约（不持久化，断线即失效）。等待在途发送结束后切换为 `W` 周期采集并经管理 WSS 分帧上报，回传 `node.metrics.demand_result`。此时 `C` 仅保存、待退出实时后生效，`full` 仍保持 `R`。旧上报失败只撤销对应版本的租约，Agent 仍按最新的停用或续订指令返回关联回执。
- **WSS 单连接**。`node.telemetry.ready` 必须确认 `websocket_only`。普通与实时上报均沿用管理连接的单 writer，每帧最多 64 KiB，并逐帧匹配 `node.metrics.receipt`。普通、实时、历史与用户计量共用滚动 60 秒内最多 90 帧的调度预算，为控制消息留出余量。断线时继续有界采样，重连后补传。用户计量独立分页，按接收顺序发送并等待确认。每次提交生成新的 message_id 并用作 batch_id。回执须使用独立 ID，correlation_id 和 batch_id 均须匹配待确认请求。收到 overloaded 或 rate_limited 时保留未确认样本和日账并退避，管理连接继续处理心跳和任务。

## 4. 内存补传缓冲与失败退避

### 有界内存缓冲（`telemetry_window.go`）

- `telemetry_buffer_bytes` 设置本地预算。选定引擎或启用纯探针时默认 **256 KiB / 256 条**，其余默认 **512 KiB / 512 条**，也可配置 **1 MiB / 1024 条**。待发送、发送中与最新快照共享编码字节预算，远程设置不可提高预算。
- 单批采样编码上限为 **56 KiB**（预留 8 KiB 给外层 JSON/信封与日流量），单批最多 300 条 `fast`、8 条 `full`、2 条 `public_ip`；单条超限直接丢弃并计数。
- 对于按字节切分的队列，前一批放不下下一批的第一条样本，因此相邻两批合计超过 56 KiB。每轮按待发字节数除以 56 KiB 后向下取整，乘以 2 再加 1，结果限制在 8 至 29 批之间。按最短上报周期 30 秒计算，每分钟两轮各 29 批原始数据和 1 批历史，仍可为用户计量留出 30 帧。
- 待发送样本按原 `sampled_at` 最多保留 **5 分钟**，公网 IP 最新快照最多保留 **900 秒**；容量不足优先淘汰最旧待发送点。
- 协商 `node.telemetry.history.v1` 后，因超时或容量淘汰且从未尝试发送的普通主机样本会按原采样时间汇入 **5 分钟 UTC 桶**。汇总保留首末采样时间、缺口标记和每个指标的计数、最小值、最大值和均值，最多保留 **12 小时、144 桶**。桶封账后单独经 WSS 发送，每批最多 16 桶，Panel 在历史落盘后回执，重投保持原内容并按节点、运行 ID 和桶起点去重。汇总仅修复历史图表，实时快照、告警、日/月流量和用户计量继续使用各自的数据与回执。
- 发送失败或 WSS 部分确认时，未确认后缀按原序号与原时间戳重新排入队首。重连协商成功后，Agent 清除传输冷却并安排补传。若新连接不支持慢速运行时长，缺少读数的 `fast` 样本标记 `uptime_unavailable`，公网 IP 样本移除慢速运行时长。Agent 还会移除未协商的资源和探测扩展，并按重新编码后的长度核算缓存用量。实际发送仍受拒绝退避与 `Retry-After` 约束。
- 普通上报只在首批原始样本中附带待确认日记录，后续批次沿用同一管理连接。切换实时模式、改变普通上报间隔或重连时终止旧轮次的续发。

### 共享重试与熔断状态机（`telemetry_retry.go`）

- `overloaded` 与 `rate_limited` 使用同一拒绝计数（上限 7）。连续 1–2 次按 `R` 等待，第 3 至第 7 次分别等待 **2 / 3 / 5 / 7 / 10 分钟**。
- `session_expired` / `stale_session` 对当前会话冷却 120 秒。
- `invalid_batch` / `invalid_response` 对相应采样档位冷却 120 秒。
- `network_error` / `stale_demand` / `lease_expired` 标记 `degraded`。普通上报成功或重连后允许重新协商实时上报。这些错误不计入拒绝阶梯。
- `session_invalid` / `identity_revoked` / `node_disabled` / `tls_error`：永久阻断（`blocked`），不绕过认证。

## 5. 月流量账本、校准与日流量

流量账本保存在固定文件 `<state_dir>/traffic.dat`（`0600`，上限 256 KiB，含版本化快照与 SHA-256 校验，绑定 `panel_url` 与 `node_id`）。

- **防篡改与故障保护**：写盘前核对磁盘现有文件内容哈希；若启动时文件损坏/权限异常或运行中被外部替换，进入 `blocked` 状态并保留原文件，月流量上报退化，**绝不自动清零或覆盖**。
- **保存节奏**。后台每 60 秒检查变更。普通模式按分钟保存，纯探针首次保存及失败重试仍按分钟执行，成功后的常规写入合并至约每 5 分钟一次。到达日界或计费周期边界后，在下一次分钟检查时提前保存。旧快照缺少边界时保持按分钟检查。写盘不阻塞采样，正常退出强制保存（超时 5 秒），流量校准和日对账修正仍立即持久化。
- **断电风险**。合并写入可减少闪存写入次数，也会推迟已对账日记录的可见时间。如果设备突然断电且内核计数器重置，最后一次成功写盘后的流量可能缺失。
- **计费周期与规则**。声明 `node.traffic.v1` 后，`TelemetrySettings.traffic` 可指定精确网卡白名单（不存在则拒绝应用）、重置日期（1–31，短月取末日）、时分与 IANA 时区。应用配置或重启后的首次有效采样按当前规则确定起止时间，旧账本中的过渡周期不再限制起点。更改重置规则会立即请求一次快速采样，常规上报间隔保持不变。日界和月重置时刻都触发快速采样，两者重合时只采一次。计费时区跳过重置时刻时取跳变后的首个有效时刻，重复时取第一次。
- **账期切换**。重置时刻归下一期。起点提前时沿用已记录的累计，起点推迟时剔除可能包含上期流量的旧累计。仅在相邻读数都属于本期时计入增量，无法还原的边界缺口标为 `boundary_estimated`。校准回执只对应原账期起点。更换网卡白名单仅重建速率基线，保留本周期累计。
- **流量校准（`traffic.calibrate`）**。Agent 先将执行意图写入 `tasks.json`，再将目标值和幂等记录原子写入 `traffic.dat`。新校准解除此前的周期统计缺口，不改变日账本或重放后出现的新缺口。单周期最多校准 64 次，超出后新任务以 `traffic_calibration_limit` 失败。账期变化返回 `traffic_cycle_changed`，首次执行前账本不可用返回 `traffic_ledger_unavailable`。重投复用已保存的终态。写盘结果不明时，重投按原幂等键核对账本。流量额度与计费方式仅用于展示，Agent 不执行限速或断网。
  - 只有协商 `node.traffic.calibration.errors.v1` 且 Panel 确认 `hello_ack.calibration_errors` 时才发送细分错误码。其他会话收到 `traffic_period_changed` 或 `traffic_unavailable`。
  - `tasks.json` 保留旧版字段和通用错误码。细分原因存入 `calibration-errors.json`，以幂等键及完整主回执的摘要匹配。升级时自动转换曾直接写入主日志的细分错误码。补充文件缺失、损坏或不匹配时，重投仍返回已保存的通用失败结果。主日志损坏时拒绝重放并保留原文件。
  - 重投须匹配任务 ID、幂等键、执行截止时间、账期和字节数。若在账本提交后、终态落盘前中断，Agent 按原键核对账本。超过执行期限后只能确认已有记录，不能重新设定累计值。未找到对应记录或账本不可读时，保留未确认的执行意图。
- **日流量（`node.traffic.daily.v1`）**。基于原始网卡增量按配置时区累计，独立于月校准。日界线触发一次强制采样，增量按实际采样所属区间归账，不再按时间比例估算。每批指标最多附带 16 条日记录，积压时取最旧 15 条和最新一条。Panel 在日记录事务提交后返回 `daily_traffic_acks`，Agent 用匹配的 `(day_start, revision)` 清理已结束日，保留最新一条。
- **日流量对账（`node.traffic.daily.reconcile.v1`）**。与新版 Panel 协商后，Agent 只发送检查点中已持久化的日快照，日累计的可见时间取决于账本保存、上报周期和上一批回执。回执丢失或进程重启会重报同一快照。发生计数回退时，Agent 将 Panel 确认的接收、发送累计和本地在途增量原子写入账本，并继续使用已保存的网卡基线。已结束且无新增量的计费日立即退出待报队列，账本保留最近一批已校准结清的旧日，最多 16 条。校准保存失败时由账本继续重试，普通监控独立上报。主机重启后首个计数器读数建立新基线，该段流量标记为不完整。网卡集合或身份变化、计数回退时仅计入可核对的差值，标记采样不完整。某些旧日持续冲突时，收到有效回执后下一批从冲突日之后轮换，保留最新一日并循环重试。
- **日流量历史缺口**。本地最多保留 366 条日记录。超过上限时淘汰最旧记录，相邻两次观测相隔超过 366×24 小时时从当日重建。两种情况都可能丢弃未确认记录，并在最新记录标记历史缺口（`quality` 位 `8`）。

## 6. 运行诊断与验收边界

### 心跳诊断

启用遥测时，Agent 在握手中声明 `node.diagnostics.v1`。Panel 确认 `hello_ack.diagnostics` 并完成遥测激活后，管理心跳可携带 `diagnostics`。调度器发布只读快照，心跳发送时再计算最老待发样本的等待秒数和下一次常规上报前的退避秒数。遥测收到限流或过载拒绝时，管理心跳仍可报告积压情况。旧 Panel 未确认时省略整个诊断字段。

采集时间和异常标志按最近一次任务记录。账本保存时间只取已验证的持久化检查点，包含重启时校验通过的上次记录。合并写入、无变更或保存失败都不会推进保存时间。重试批次只统计实际再次取出已发送样本的普通样本队列批次，重新排队样本数可以更大。心跳只含受限的数值、标志和错误码，不附带本地日志、凭据或原始错误。断线重连沿用同一调度器的计数，进程重启后重新累计。

### 本地诊断日志

- 启用并协商完成后，调度器每分钟在 `info` 级别输出一条脱敏的 `Telemetry status`（包含当前模式、C/R/W、租约剩余、各 worker 最后完成/错误状态、待发/在途样本数与字节、淘汰/重排队/确认计数、拒绝次数与等待秒数）；退出时记录 `Telemetry shutdown`。
- `acknowledged_batches` 和 `acknowledged_sample_bytes` 分别累计完整确认的批数和已确认的编码样本字节数。相邻两次日志的差值可用于计算吞吐量。`frame_wait_seconds` 表示滚动帧预算的剩余等待时间。
- `estimated_report_bytes` 用最新 `fast` 的编码大小乘以向上取整的 `R / C`，再加最新主机 `full` 的编码大小。`report_budget_bytes` 取本地缓存上限和 29 批采样字节上限的较小值。实际容量还受批次边界、记录条数、其他样本及回执耗时影响。普通模式下估算超限，或用满本轮配额仍有本轮原始数据待发时，调度器会在诊断检查中提示容量不足。后者计入 `batch_limited_rounds`。若该计数或 `dropped_limit` 持续增加，优先缩短 `R`，也可延长 `C`。多网卡节点可能在第一轮上报前就耗尽本地缓存。
- **验收边界**：Go 单元/并发竞争测试、procfs/sysfs 夹具测试及本地 TLS 进程测试覆盖上述状态机与采集逻辑；但 macOS 本地测试不覆盖真实 Linux 内核采集、cgroup 64/128 MiB 硬限额及多日 NAT 实机长稳，跨平台变更需结合真实 Linux 节点验证。


### Linux 资源额度

协商 `node.resources.v1` 后，完整采样组附带本进程 RSS，以及 cgroup v2 可见层级的内存和 PID 额度。按控制器分别选择最小的有限上限，配对读取该组的 `current`；服务限额更严时同时保留可见节点额度。PID 用量包含线程。未委派、不可读及 cgroup v1 环境允许省略相应字段。系统内存仍来自 procfs。

## 托管服务的连接与流量

协商 `engine.service.activity.v1` 后，Agent 在 Telemetry v3 的 full 采样中上报托管服务的本地应用修订、服务 ID 和可用的观测值。TCP 连接按托管进程打开的 socket inode、监听地址和端口归属，仅统计采样时处于 ESTABLISHED 状态的连接。每个服务最多附带 16 个去重后的来源 IP，全节点每次最多 240 个 IP。NAT 或前置中转后的地址是节点直接看到的对端地址。QUIC/UDP 不提供 TCP 在线数。没有观测值时，字段留空。

Agent 使用 Linux nftables 的 `inet viorka_service_accounting` 表对保留的监听地址、传输协议和端口计数。两条链分别统计入站和出站 IP 层字节，包括协议开销及探测流量。节点需要支持 nf_tables 并允许 Agent 使用 CAP_NET_ADMIN。规则经 netlink 原子下发，仅匹配和计数。计数跨 Agent 重启持续，服务端口变化、计数规则删除或节点重启将生成新的计数周期标识。缺少内核能力或计数表异常时，Agent 仍可发送已取得的 TCP 连接观测。

### 独享服务即时计量

Linux 托管的 sing-box、Xray 在启用遥测时另外声明 `engine.service.meter.v1`。仅当 Panel 通过 `system.hello_ack.service_meter` 确认且遥测已激活后，Agent 才在心跳中附带最近一次读取状态，并处理 `engine.service_meter` 请求。该能力独立于共享用户计量。旧 Panel 未协商时，继续使用已有的完整遥测。

Agent 只按本地已应用的引擎、服务 ID 和修订定位计数器。每批最多 96 个不同入口，同一会话只允许一次读取，限时 2 秒。即时请求不安装规则、不清零，也不改变引擎状态。`engine.service_meter_result` 仅在整批可读时携带时间、每个入口的计数周期和累计字节。有效的零读数可以作为基线。缺失方向、缺失标识或不匹配的修订均不能用零替代。

| 心跳状态 | 处理方法 |
| --- | --- |
| `ready` | 最近一次读取成功。新分配仍需按目标核对即时读数。 |
| `waiting` | 尚无完整读数。核对已应用入口和后续完整遥测。 |
| `permission_denied` | 检查 Agent 进程对当前网络命名空间的 `CAP_NET_ADMIN` 权限。独立网络的 Docker 容器可在创建时按需加入 `--cap-add=NET_ADMIN`，无需特权模式。 |
| `unsupported` | 检查 Linux 内核的 nf_tables、netlink 和计数器支持。 |
| `table_error` | 检查本地托管记录和 `inet viorka_service_accounting` 的归属标记、双向链与规则。保留现有配置和计量数据，排查 Agent 日志。 |

仅即时请求可能返回 `revision_mismatch` 或 `busy`，两者都不覆盖心跳中的内核读取状态。配置变更后若没有任何启用的入口，Agent 会按已应用配置停止进程。直接启动时将说明需检查服务开关、限额和计量健康。管理员明确停止的引擎在解除保护后继续保持停止。
