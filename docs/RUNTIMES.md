# 托管代理引擎运行时

Agent 在受支持的 Linux 节点上通过 `internal/runtime`（`Managed` 实现）受控管理代理引擎生命周期。代理业务流量始终由各引擎独立进程承载，Agent 不介入数据转发。

> 注：`internal/runtime/engine.go` 中的 `Engine` 接口及 `internal/runtime/{singbox,xray,realm}`、`internal/supervisor` 子目录当前仅为占位定义；全部实际引擎管理逻辑位于 `internal/runtime/*.go`。

## 1. 支持范围与版本选择

仅当主机同时满足以下条件时，Agent 才在 `system.hello` 中声明 `engine.manage.v9`（及配套 `engine.endpoints.v1`、`engine.recovery.v1`、`engine.outbound.shadowsocks.v1`、`engine.inbound.shadowsocks.v1`、`engine.relay.probe.v1`）：

- 操作系统：`linux`
- 架构：`amd64` 或 `arm64`
- 权限：`euid == 0`（root）
- 后台运行环境：运行中的 **systemd**（`/run/systemd/system` + `systemctl`）或 **OpenRC**（`/run/openrc` + `/sbin/openrc-run`、`/sbin/rc-service`、`/sbin/rc-update`、`/sbin/supervise-daemon`），也支持允许 pidfd 和 POSIX 文件锁的[无 init 容器](../packaging/README.md#无-init-容器和其他后台管理方式)。容器需带有 `/.dockerenv` 或 `/run/.containerenv` 标记，或能确认 Agent 和 PID 1 同处一个非初始 PID 命名空间。

无 init 容器中每个引擎在独立会话中运行。Agent 重启后可重新核对存活进程；默认卸载 Agent 后已有代理仍可转发。容器整体重启后，先启动 Agent，再通过 Panel 启动所需引擎。

### 可安装版本

Agent 检测到 musl 时通过 `system.hello` 上报 `engine.release.musl.v1`。Panel 按节点的架构、libc 和支持的版本范围选择正式版，任务提交时锁定具体版本和安装包 SHA-256。双方内置最低支持版本的官方安装包信息。其他版本由 Agent 独立向固定的 GitHub 官方仓库查询该标签，核对正式发布状态、对应构建的文件名、下载地址和摘要。Agent 声明 `engine.download.proxy.v1` 后，Panel 可以在安装和升级任务中固定节点的 HTTPS 下载代理前缀。代理仅用于安装包下载，官方元数据和摘要仍独立核对。

| 引擎 | 可安装版本 | 平台与归档 | 服务目录与服务名 |
| --- | --- | --- | --- |
| `sing-box` | `>=1.14.5, <2.0.0` | `linux/amd64`、`linux/arm64`（musl 节点选 `-musl.tar.gz`，其余选普通包） | `/var/lib/viorka-engines/sing-box`、`viorka-engine-sing-box` |
| `xray` | `>=26.10.31, <27.0.0` | `linux/amd64`、`linux/arm64`（通用静态 `.zip`） | `/var/lib/viorka-engines/xray`、`viorka-engine-xray` |
| `realm` | `>=2.9.6, <3.0.0` | `linux/amd64`、`linux/arm64`（静态 `linux-musl.tar.gz`） | `/var/lib/viorka-engines/realm`、`viorka-engine-realm` |

每种引擎每节点最多管理一个受管实例。引擎任务和本地托管状态均须满足表中版本范围。升级的目标必须高于本机已安装版本。sing-box 可以在共享开户和按用户计量开启时升级。升级和回滚沿用同一套授权配置、计量计数器和未结算尾量。

## 2. 支持的引擎任务与安全隔离

`internal/executor/engines.go` 仅接受以下白名单操作，并要求 `config_sha256` 与结构化 `EngineCommand` 规范序列化摘要完全一致：

- `engine.install`：下载、校验并安装二进制与服务模板（安装后默认不启动）。
- `engine.upgrade` 备份现有二进制为 `previous-binary` 并按需校验现有配置。启用 sing-box 共享开户时，先用待升级的二进制校验当前配置目录。原服务运行时还会重启并检查健康状态。校验、重启或健康检查失败时按需恢复原二进制。
- 使用 `restore-users` 启动的托管 sing-box 实例在 Agent 启动时自动同步该程序，无需连接 Panel。签名自更新会等监管进程确认试运行成功后再同步。Agent 核对本地安装记录、服务模板和文件归属，副本缺失或内容不一致时用当前 Agent 的可执行文件原子替换，权限为 `0700`。同步本身不会重启 sing-box，也不会修改配置、授权或计量账本。启动时同步失败会记录错误，后续应用共享配置、启动或升级引擎时会再次检查。若此前发布失败，升级 Agent 后在 Panel 点击「重试同步」。
- `engine.apply` 先预检，再渲染、校验并原子切换结构化配置，按目标运行意愿启停。目标为运行时执行健康检查。
- `engine.start` / `engine.stop`：验证二进制与归属后执行服务启停；systemd 和 OpenRC 还同步设置或取消开机自启。
- `engine.uninstall` 停止并禁用托管服务，移除服务文件与引擎二进制，并在 `state.json` 中写入 `installed: false`。使用 `restore-users` 的 sing-box 须先撤销有效授权并结清尾量。卸载时移除该助手选用的配置目录，保留撤销记录和计量序号。随后采用普通模板重装时，这些历史记录不会启用助手，重装后可直接升级。
- `engine.inspect` 只读核对归属、状态与监听。可选 `include_config=true` 读取生效原生配置、`recovery_check=true`（与 `include_config` 互斥）用于备份恢复核对，或 `relay_probe` 执行 Realm 线路检查。sing-box 基础配置切换尚未确认时，检查返回 `engine_result_unknown`，保留配置链接和用户账本。后续获授权的 `engine.apply` 可核对并处理未完成的切换。
- `engine.recover` 使用当前节点 ID 作为 `resource_id`，按 `EngineCommand.Name` 只读核对一个引擎。返回原引擎 ID、配置与实际状态，跳过 `engine-tasks.json` 以避免凭据滞留。首次注册时的 `RecoverySnapshots` 会逐一检查三种固定引擎。

### 第三方服务隔离

- **常规托管操作**检查已有状态中的 `engine_id`，并检查能够读取的服务文件是否带有 Viorka 托管标记前缀。任一不匹配时返回 `engine_external`。
- **引擎安装**额外扫描 `/usr/bin`、`/usr/local/bin`、`/bin`、`/opt` 中的同名二进制、`/etc/init.d/<name>`、常见 systemd unit 路径及 `/proc/<pid>/comm`。发现同类实例或无法枚举 `/proc` 时拒绝安装。`engine.inspect` 带 `recovery_check=true` 且本机记录为未安装时，也执行这项扫描。
- 查询已安装服务的状态时，systemd 上会核对 `FragmentPath`、`DropInPaths` 和 `NeedDaemonReload`。状态查询失败或服务处于过渡状态时，检查和升级返回 `engine_result_unknown`。升级在替换程序前再次确认运行状态未变。
- **注册快照与 `engine.recover`** 只读核对托管状态，包括完整服务模板及文件归属和权限。

## 3. 流式下载与二进制校验

- **下载约束**：默认 HTTPS 直连，最多 5 次重定向且仅允许跳转到 `github.com`、`release-assets.githubusercontent.com`、`objects.githubusercontent.com`，超时 5 分钟；使用代理时还允许前三次重定向至同一个代理来源，每次连接均解析并校验公网 IP。归档上限 128 MiB，解压二进制上限 256 MiB，最多 1024 个归档成员。
- **低内存流式落盘**：归档直接暂存于目标引擎私有目录 `.archive-*` 并同步计算 SHA-256，校验通过后以 32 KiB 固定缓冲区解压至 `.binary-*`，核验 ELF 魔数与 `0700` 权限后原子替换，避免占用 `/tmp`（常见 tmpfs）。
- 发布前及启动、应用配置、检查时执行 `<binary> version`（Realm 使用 `--version`），在 20 秒内核对实际版本。执行返回 `ENOENT` 时读取 ELF 的 `PT_INTERP`，确认加载器缺失则上报 `engine_dependency_missing`。引擎安装和升级均不调用系统包管理器。

## 4. 配置渲染、分流与预检

配置完全由结构化 `EngineCommand` 渲染，不接受自由原生配置文本：

### 4.1 入站、出口与分流

sing-box 与 Xray 可按引擎配置出站地址族。协商 `engine.outbound.ip_mode.v1` 后，`engine.apply` 的 `outbound_ip_mode` 可选 `ipv4_only` 或 `dual_stack`。省略时沿用原有双栈配置，实际可用地址族取决于节点网络。模式不改变入站监听地址和公网端点，Realm 不支持此字段。

选择 `ipv4_only` 后，直连域名必须解析到 IPv4，IPv6 字面地址会被拒绝。sing-box 使用 `dns.strategy=ipv4_only`，在自定义分流之前拒绝 IPv6 目标。连接共享出口时，出口服务器也须具备 IPv4 地址。域名若交给上游代理解析，远端所用地址族由上游决定。Xray 将本地 DNS 限定为 `UseIPv4`，在直连出站设置 `sockopt.domainStrategy=ForceIPv4`，并通过 Freedom 的 `finalRules` 阻断 `::/0`。

- **`sing-box`（`conf.d` 分文件目录）**：
  - `00-base.json`：warn 级别日志、时间戳与 `direct` 出站。
  - `00-egress.json`：本地 DNS（`sb-egress-dns`）、默认直连出站（`sb-egress-direct`）、共享出口、300ms 域名嗅探（可关闭）与分流规则。
  - `01-<service_id>.json`：每个启用服务独立渲染入站，支持明文 SOCKS5 和 HTTP 代理、Hysteria2、TUIC v5、Shadowsocks TCP 或 VLESS（`xtls-rprx-vision`）+ REALITY（1–8 个偶数位十六进制 `short_ids`）入站。
  - 共享出口支持：`direct`、**Shadowsocks**（`aes-128-gcm`、`aes-256-gcm`、`chacha20-ietf-poly1305` 及 SS2022 `2022-blake3-*` Base64 PSK，需同时协商 `engine.outbound.shadowsocks.v1`）、**SOCKS5**（无 TLS）、**HTTP CONNECT**（可选 TLS，禁止作为 `final`，且规则须限定 `network: ["tcp"]`）、**VLESS**（普通 TCP 或 TLS+uTLS+REALITY）。
  - 分流规则：同字段多值为 OR，跨字段使用 `logical: and`；支持 `inbound`、`domain`、`domain_suffix`、`ip_cidr`、`port`、`port_range`、`network`、`geoip`、`geosite` 及 `reject` 动作。`geoip: "private"` 渲染原生 `ip_is_private`，其余 GeoIP/GeoSite 代码引用固定提交的 SagerNet 二进制 `.srs` rule-set（最多 128 个，经 `sb-egress-direct` 拉取）。
  - 通过受控相对符号链接 `conf.d -> .conf-*` 原子切换整组配置，先执行 `sing-box check -C <stage>` 通过后再切换。常规应用与回滚只切换配置链接。旧单文件服务会报告 `engine_external`，由运维处理。
- **`xray`（单文件 `config.json`）**：
  - 支持明文 SOCKS5 和 HTTP 代理、Hysteria2、Shadowsocks TCP 或 VLESS（`xtls-rprx-vision`、`network: "raw"`）+ REALITY 入站与固定 `freedom` 直连出站；使用 `xray run -test -c <staging>` 校验。
- **`realm`（单文件 `config.toml`）**：
  - 默认规则转发 TCP。具备 `engine.relay.udp.v1` 能力的 Agent 支持 UDP 规则，每个 UDP 端点设置 `network = { no_tcp = true, use_udp = true }`。Realm 2.9.6 使用渲染一致性核对。启动后对 TCP 监听执行拨号，对 UDP 监听核对受管进程持有的套接字与配置地址。

SOCKS5 与 HTTP 入口分别要求协商 `engine.inbound.socks5.v1` 和 `engine.inbound.http.v1`。客户端用服务独立的用户名、密码认证。受信任内网的程序可用 SOCKS5 建立 TCP 连接，或用 HTTP 代理发送请求和建立 CONNECT 隧道。

### 4.2 预检、健康检查与回滚

1. **应用前预检（`preflight.go`）**：按 TCP 或 UDP 检查启用服务的监听端口，跳过当前引擎已占用的同协议、同地址端口。SOCKS5、HTTP 和 SS 入站完成端口检查后即可进入原生配置校验。对有握手或转发目标的服务，解析目标地址（5 秒）并拒绝指向本机相同端口的自循环。Realm TCP 另执行 TCP 拨号（3 秒），sing-box/Xray REALITY 执行 TLS 1.3 握手。UDP 的远端可达性须由对应应用协议验证。
2. **服务模板**：
   - systemd：`/etc/systemd/system/viorka-engine-<name>.service`（`0644`），含 `# Managed exclusively by Viorka Agent` 标记、`NoNewPrivileges=true`、`UMask=0077`、`LimitNOFILE=65536`、`Restart=on-failure`（10s 间隔、120s 最多 3 次）、日志输出 `/dev/null`。
   - OpenRC：`/etc/init.d/viorka-engine-<name>`（`0755`），基于 `supervise-daemon`，同样配置 10s/3 次/120s 崩溃恢复、`umask=0077` 与 `/dev/null` 输出。
3. **健康检查**：最多轮询 10 次（间隔 300ms），服务管理器报告 active 后，核对启用的每个监听。TCP 执行本地拨号（超时 300ms），QUIC 入站验证本地握手与证书，Realm UDP 核对进程持有的监听套接字。失败时优先重试尚未就绪的监听；成功前同轮复核其他监听。重新进入非活动状态会清除本轮进程的已通过记录。
4. **切换与回滚**。`apply` 切换配置后，服务操作或健康检查失败会触发回滚。`upgrade` 替换二进制后，配置校验、重启或健康检查失败会触发回滚。Agent 在独立于任务取消的 30 秒窗口内尝试恢复旧配置或二进制及原运行状态。回滚失败返回 `engine_rollback_failed`（`degraded`）。
5. **保存修订**。服务操作和适用的健康检查完成后，Agent 才把新修订写入 `state.json`。普通配置发布或升级保存失败时，Agent 会回读状态，尝试恢复原配置或二进制、运行状态和修订。普通配置发布回滚后还会核对活动配置和服务状态，无法确认恢复时返回 `engine_rollback_failed` 并保留回滚材料。sing-box 共享用户配置切换另由用户账本记录。

### sing-box 按用户临时暂停

启用遥测且管理范围包含 sing-box 时，Linux Agent 按内核能力协商 `engine.singbox.admission.v1`。Agent 与引擎须在同一网络命名空间，具备 `CAP_NET_ADMIN`、nf_tables、连接跟踪、可读的进程与套接字归属。共享身份仍依赖 `engine.user.singbox.v1`、nft 命令、有效的按用户计量和可用的专用标记位。独享 TCP 使用原生 netlink，无需管理 API 或 nft 可执行文件。容器只能在自己的网络命名空间里授予所需能力，避免使用特权容器或宿主机网络。

- `engine.singbox.admission` 与发布、凭据切换和冷启动共用互斥保护。先核对本地引擎 ID、修订、运行意图、配置文件、进程启动时间、监听和授权版本，再由节点生成匹配条件。旧序号不能回滚策略，同序号只能查询或返回已回读确认的结果。任务不接受外部命令、PID、地址、端口、标记或任意过滤式。
- 独立的 `inet viorka_singbox_admission` 表在 input 和 output 双向拦截。独享 TCP 按本机地址与监听端口匹配，保留 RST。共享入口按专属 SO_MARK 和回包的连接跟踪标记匹配，只使用 `0x00ffff00` 内的位。独享 QUIC 使用保留范围 `0x00ff0000` 至 `0x00ffff00`。禁止其他服务或策略路由重用这些位。计量表和计数代次在切换时保留。
- 已建立 TCP 连接通过 Linux `INET_DIAG` 枚举，核对进程持有的文件描述符、inode、地址或标记及 socket cookie 后定向关闭。遇到不支持的内核、归属不明或扫描超限，保留限制并报告待清理。健康检查识别已暂停的监听，由受管进程实际持有的套接字确认健康。
- 首次发布带 QUIC 的服务时会准备仅监听 `127.0.0.1` 的鉴权 API 和独立的 `00-control.json`。`quota-control.json` 与控制配置均为 `0600`，本机凭据不参与配置导出。使用同一受管二进制的固定连接查询和关闭操作，分别核对连接 ID、入站、用户及出口标记。限制业务转发时共享端口可能仍接受认证，QUIC 传输层也可能保持。升级前的 QUIC 服务应在维护时段重新发布以具备定向清理能力。
- `singbox-quota.json` 以 `0600` 原子保存，读取时核验包含本地监听、标记与回执的完整性摘要，未完成时记录新旧限制的并集。先阻断、核对和清理，随后读取计量边界。恢复前单独核对即将放行的连接，避免其他暂停用户的清理延迟阻塞本次恢复。缺少恢复基线时保留限制。确认后的回执用于重连只读核对。首次启用会同步 `restore-users` 并更新下次启动的服务命令，运行中的 sing-box 保持不变。启动助手会在开放监听前恢复规则，即使 Agent 已退出。
- Agent 在 Panel 断线期间继续每 15 秒核验一次已记录的限制，修复受管规则丢失，不接管同名第三方表。退出 Agent 只停止巡检。卸载受管引擎时才解除对应限制。未收到的新额度仍需 Panel 重连后同步。超额到生效受采样、传输和调度延迟影响。

无此能力时仍由 Panel 使用兼容保护。执行失败后区分只读核对缺失、已阻断但清理未完成和无法判断。Panel 仅在重复确认拦截缺失时启用兼容保护，这可能引起重启。不得用删除计量表、关闭限额或清空连接来排障。

## 5. 只读检查、诊断与线路探测

- **任务阶段诊断**。写入 `engine-tasks.json` 的引擎任务会更新执行阶段（`prepare`、`verify_binary`、`download`、`checksum`、`extract`、`install_binary`、`install_service`、`backup`、`validate`、`preflight`、`apply_config`、`start`、`stop`、`enable`、`disable`、`inspect`、`health`、`rollback`、`persist_state`）。任务失败时返回脱敏诊断（阶段、分类原因、可选 HTTP 状态码或退出码）。若进程在任务中途异常中断，重投时直接返回 `engine_result_unknown`（`interrupted: true`）并拒绝重复执行副作用。
- **关闭 sing-box 共享开户与按用户计量**。Agent 在发布配置前核对授权账本和待结算尾量，并清理空的计量表。收到 `engine_meter_counters_remaining` 时，节点保留现有配置和修订。可在节点执行 `nft list table inet viorka_singbox_meter` 核对遗留计数器，核对历史用量并处理残留后，在 Panel 使用「重试同步」确认关闭。
- **读取生效配置（`include_config=true`）**要求文件权限为 `0600`，总大小不超过 32 KiB（JSON 编码上限 48 KiB），且与最后成功渲染结果字节一致。配置了个人凭据入口的引擎会为原生配置读取返回 `engine_config_unavailable`，常规检查仍可核对状态。
- **Realm TCP 线路检查（`engine.relay.probe.v1`）**：在 `engine.inspect` 中携带 `relay_probe` 与 `applied_revision`，仅当受管 Realm 运行中、TCP 规则启用且本地修订匹配时，从本地 `state.json` 读取规则监听和目标地址执行限时 3 秒 TCP 拨号并分别回报结果（`passed`/`timeout`/`dns`/`refused`/`unreachable`），不接受请求中注入任意探测地址。

## 6. 当前未实现与验收边界

- **未实现**：引擎业务流量统计采集（`Engine.Stats` 仅为未实现接口）、被动持续发现第三方代理实例、同引擎多实例托管、非 root/foreground 引擎监管、在线查看代理业务日志，以及同引擎多版本并存切换。
- **验收边界**：CI 已包含 Alpine 3.21 `amd64`/`arm64` 真实 OpenRC 进程生命周期测试（使用本地进程夹具），且支持设置 `VIORKA_TEST_SINGBOX` 运行原生 `sing-box` 配置校验与本地转发夹具测试；但尚不能替代真实公网 Linux 主机上外部客户端对 VLESS REALITY、Shadowsocks 与 Realm 的端到端业务验收。

## QUIC 入站证书

QUIC 入站只使用面板授权并下发的版本化证书。每个服务必须携带具体 SNI、`certificate_source=panel`、证书 ID、版本和叶证书 SHA-256 指纹。Agent 在 `/etc/viorka-agent/certificates` 下管理这些版本，可通过 `VIORKA_ENGINE_TLS_DIR` 指定其他绝对目录。目录禁止组或其他用户写入。

Agent 在系统支持托管引擎且能绑定本机 UDP 时声明 `engine.inbound.hysteria2.v1` 和 `engine.inbound.tuic.v1`。应用前核验监听、证书链、SNI 和私钥配对，启动后验证本地 QUIC 握手。Hysteria2 支持 sing-box 和 Xray，TUIC v5 支持 sing-box。防火墙及 NAT 的公网 UDP 映射须单独验证。

Agent 同时声明 `engine.certificate.v1`。Panel 在握手确认 `certificate_management` 后可下发 `certificate.sync` 和 `certificate.inspect`。首次发布先暂存获授权的证书版本。Agent 验证证书链、叶证书指纹及配对私钥，将两份文件以 0600 权限原子发布到证书目录下的 `.panel/<证书 ID>/v<版本>/`。同一版本的文件不可改写。通常保留最近三个版本，仍被已发布配置引用的旧版本也会保留。

轮换任务按本地已发布引擎 ID、修订、运行意愿和服务集合核对，只改变证书引用。运行中的同一引擎只重启一次，每个已启用 QUIC 服务都须通过 SNI、证书链及 SHA-256 指纹握手验证。已停止的引擎更新配置并保持停止。任一引擎失败时，按相反顺序恢复本次已切换的同节点引擎。回退仅使用仍有效且未撤销的旧证书，运行中的服务重新握手后才报告恢复。执行中断后的同一任务报告 `cert_result_unknown`，面板可以用只读检查区分落盘版本、配置版本和实际握手指纹。


### Hysteria2 网站伪装与流量混淆

支持托管 QUIC 入站时，Agent 同时声明 `engine.inbound.hysteria2.options.v1`。未设置时保持原有配置。网站响应仅使用已经配置的 QUIC 监听，不额外启动 TCP 服务。

- 静态页面通过引擎原生的 `masquerade` 字符串响应提供。标题和正文按纯文本转义，固定返回 HTML、禁止脚本执行。反代模式使用原生 HTTPS `proxy`，重写 Host，保留上游证书校验。
- 反代只接受可信的 HTTPS 域名和默认端口。应用、启动和升级前拒绝本机、非公网或混合解析结果。运行时 DNS 由引擎重新解析，节点仍应通过出站策略限制敏感地址。
- sing-box 使用 `obfs`，Xray 使用 `streamSettings.finalmask.udp`。两者均为 Salamander，密码独立于登录凭据。启用后本机 QUIC 健康检查与证书检查使用相同的封装，不降级到明文 QUIC。普通 HTTP/3 浏览器无法直接打开启用了混淆的伪装页面。

### Hysteria2 端口跳跃

具备托管 QUIC、nftables 管理权限和连接跟踪的 Linux 节点可通告 `engine.inbound.hysteria2.port_hopping.v1`。Panel 下发的 `hopping_ports` 是已换算的节点 UDP 端口。每个服务最多 16 段，sing-box 和 Xray 各自仍只监听主端口。

Agent 检查本机 UDP 监听，再通过 netlink 在独立的 inet 表 `viorka_hy2_singbox` 或 `viorka_hy2_xray` 管理 PREROUTING 端口转换。规则只匹配发往本机的 UDP，限定监听地址和端口范围，跳过主端口，保留原始目的 IP。提交后回读规则，拒绝接管不匹配的表或规则。云端安全组、服务商端口映射以及现有防火墙放行策略由管理员维护。

引擎私有目录的 `hopping.json` 只保存引擎标识、目标监听和区间。systemd 和 OpenRC 在引擎启动前调用本地 `restore-hopping`，容器通过引擎启动入口恢复。停止或卸载 Agent 不清理运行中的引擎规则。停止受管引擎、移除跳跃范围或卸载引擎时清理相应转发规则。应用失败会尝试恢复原规则和配置，检查发现策略或内核规则不一致时返回未确认。

## Xray VLESS REALITY 共享用户

受支持的 Xray 26.x 支持在一个已发布入站上为不同账号在线增删 VLESS 身份。Linux Agent 启用了受管引擎和遥测时，通告 `engine.user.xray.v1`。共享服务的基础配置保留监听、REALITY 和传输参数，客户列表初始为空。私有 `engine.user.change` 任务以实际基础配置修订、服务、授权及版本定位目标，通过节点本机 Xray 管理接口在线操作。节点拒绝过期版本、同一版本的冲突修改，以及与其他身份冲突的凭据。

管理接口和计量测试入口都使用引擎私有目录内权限 0600 的 Unix 域套接字。为新用户开通前，Agent 在只允许发往 blackhole 的计量入口用临时身份完成一次无载荷握手，并读取两个实际创建的方向计数器。统计接口不可读时暂停开户。撤销生效后，旧凭据发起的新认证会被拒绝，已经通过认证的连接可以继续传输。同一个引擎代次内，旧版本连接产生的字节继续归原授权和原版本。

Agent 原子保存每份授权的最新意图和撤销版本，并把有效用户合并进当前已发布的 Xray 配置。普通引擎任务结果只返回授权 ID、版本和状态。共享配置的原生文件含多人的 UUID，因此节点拒绝原生配置读取；恢复核对仅提供入口基础配置。上线、轮换、撤销和失败恢复都不需要为某个用户重启共享引擎。

每台 Xray 的本地授权账本最多保存 4096 条记录，撤销版本也占用一条，以拒绝迟到任务。每轮保留一份有界的授权计数快照，每页最多 96 条累计双向读数，约每两秒交给当前传输队列。续页保留该轮的采样时间和计数代次，完整主机遥测继续按自己的周期采样。引擎重启后，节点分批预热缺失的真实计数器，预热有进展时提前采集下一次。若账号的有限额度依赖的数据超过面板新鲜度阈值，对应授权暂停。运行中进程的统计、用户状态和持久文件需要分别核实后才可发布订阅。Linux 上的私有通道和冷启动计量测试可在隔离环境通过 `VIORKA_TEST_SHARED_XRAY` 指向经发布清单校验的原生二进制运行 `go test ./internal/runtime -run TestSharedUserPrivateMeter -v`。

面板从快照恢复时，通过 `engine.user.list` 按授权标识分页枚举节点的最新授权和撤销记录，每页最多 64 条。分页代次覆盖完整账本。并发更新使旧代次失效，面板须重新枚举。节点只返回内部标识、版本、实际存在状态和持久配置是否待核对。管理员可据此清理快照时间之后才创建的授权，无须知道其 UUID。

## Realm 独享线路的额度准入

支持 Linux nftables 的受管 Agent 通告 `engine.relay.admission.v1`。额度任务使用仅包含准入变化的 `engine.apply`。节点逐项比对已发布配置，并通过独立 inet 表的 input 链按监听地址、传输和目标端口过滤新连接。管理员配置的监听和引擎进程持续运行。TCP 只匹配新连接的初始 SYN；双向通信的 UDP 流沿用已有 conntrack 记录。尚未收到回包、已超时或重新创建五元组的 UDP 流会按新流处理。

只有规则已原子提交且回读一致才确认准入生效。内核或监督器不可核实时任务显式失败。系统启动时，systemd 和 OpenRC 在启动 Realm 前调用同目录的私有辅助程序恢复规则；这一步无需 Panel 或 Agent 主进程在线。过滤规则保留在 Agent 自己的 nftables 表中。
