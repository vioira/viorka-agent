# Agent 发布与安装

`.github/workflows/release.yml` 在推送 `v*` tag 后运行测试并构建八种 Linux 静态二进制和六种原生探针程序，所有检查和构建成功后自动公开发布 Release：

| 运行平台 | `viorka-agent-linux-` 后缀 | 使用范围 |
| --- | --- | --- |
| x86_64、aarch64 / arm64 | `amd64`、`arm64` | 纯探针。符合服务与权限条件时还支持托管引擎和签名自更新 |
| armv6l | `armv6` | 小端，软浮点，仅纯探针 |
| armv7l、armv8l | `armv7` | 小端，软浮点，仅纯探针 |
| MIPS32 或 MIPS64 内核运行 o32 用户空间 | `mips` 大端、`mipsle` 小端 | 软浮点，仅纯探针 |
| MIPS64 内核运行 64 位用户空间 | `mips64` 大端、`mips64le` 小端 | 软浮点，仅纯探针 |

每个程序同时发布单行十六进制摘要 `.sha256` 和 Ed25519 签名 `.sig`。安装器先校验摘要，再限时运行候选程序的 `version`，要求版本和架构都与目标一致。仅 Linux amd64 和 arm64 发行程序内置更新公钥，Panel 远程更新还需符合监管条件。

ARM32 和 MIPS 会自动开启纯探针，包括前台安装。ARMv5、大端 ARM、无法确认代际的 `arm` 和 MIPS n32 不受支持。MIPS 安装需要 `od` 或 `hexdump`，参考 [cfsm-agent 的架构检测](https://github.com/huilang-me/cfsm-agent/blob/main/install.sh#L71-L115)，从当前 shell 的 `/proc/$$/exe` 读取 ELF 位数、机器类型、字节序以及 32 位 ABI 标志。检测失败或与内核架构矛盾时停止，不猜测字节序。可在设备执行 `uname -m` 和 `od -An -v -t u1 -N 40 /proc/$$/exe` 核对。

请核对 [Go 的内核与 CPU 要求](https://go.dev/wiki/MinimumRequirements)。尤其注意旧版 MIPS64 小端内核的兼容问题。软浮点构建免除了硬件浮点依赖，仍须用目标设备验证内核与指令集。

正式版本自动发布后，Panel 安装脚本可通过 GitHub `releases/latest` 发现它。含预发布标识的标签会自动公开发布为 prerelease，不替换 Latest，安装时需指定 `--version=实际标签`。工作流已配置不代表已有版本发布；需推送包含此工作流的 `v*` 标签并完成真实发布验收。标签必须与代码版本一致；已有草稿不会因修改工作流自动发布。

## Panel 通用命令

在 Panel 添加节点、批量注册或换钥重注册时，复制安装命令到目标节点。无需选择操作系统，命令在本机选择入口脚本，由脚本检测系统和 CPU 架构。

| 目标节点 | 执行终端 | 入口脚本 |
| --- | --- | --- |
| Linux、FreeBSD、macOS | root 的 `sh`、`bash` 或 `zsh`，Linux 后台安装要求 `HOME=/root` | `install.sh` |
| Windows | 管理员权限的 64 位 Windows PowerShell 5.1 或 PowerShell 7 | `install.ps1` |

若当前终端是 `cmd.exe`、`fish` 或 `csh`，请先进入表中的终端。安装默认使用「自动适配」，FreeBSD、macOS、Windows 以及 Linux 的 ARM32、MIPS、DSM 和 procd 环境只运行探针。支持托管引擎的 Linux 节点新装时也可在「高级选项 → 运行模式」选择「仅运行探针」。已有配置不会自动改写。

较长的命令会自动分行，以免终端截断。请保留换行，一次粘贴全部内容后按回车。如果 OpenWrt 或 NWRT 的 BusyBox `ash` 在回车后仍显示 `>`，按 `Ctrl+C` 取消输入，再从 Panel 重新复制完整命令。

需要指定私有 CA、固定版本或在 Linux 上以前台模式运行时，请按下文手动调用对应脚本，不要把参数拼接在通用命令末尾。

单节点命令只绑定预建节点。批量命令可在令牌有效且有剩余配额时跨系统复用，每台新节点独立注册。换钥命令只用于指定的原节点。令牌通过标准输入传给安装器，但完整命令可能留在剪贴板和终端历史中，请勿分享。

管理员在「节点详情 → 设置 → Agent 与运行」复制卸载命令，在目标节点执行。命令无需令牌，在 Unix 上调用 `sh install.sh uninstall --agent-only`，在 Windows 上调用 `.\install.ps1 uninstall`。只移除受管 Agent 服务和程序，保留配置、身份、账本和已有代理服务，不删除 Panel 节点。Linux 前台安装请按下文的手动卸载步骤操作。

通用命令通过 HTTPS 从 `raw.githubusercontent.com/vioira/viorka-agent/main/` 下载对应脚本。安装和卸载均可在「高级选项」选择可信的 GitHub 下载代理。入口脚本及安装时所需的发行程序和校验文件都会经该代理下载，Agent 仍直连 Panel。二进制的 SHA-256 校验不覆盖入口脚本。使用前请确认 `main` 已包含配套脚本（包括 `--agent-only` 支持），安装所需的正式 Release 资产已发布。也可从审核过的提交或标签下载脚本，按下文手动执行。

## 原生纯探针

运行命令前确认所选 Release 已包含下列文件。三个平台均只提供 amd64 和 arm64，均可注册、维持管理 WSS、上报 Telemetry v3、进行 TCP 和 ICMP 探测并保存流量账本。只读 `update-check` 可检查版本。升级使用本地安装脚本，不接受引擎操作、远程更新或通用命令。

| 系统 | 发行文件，ARCH 取 amd64 或 arm64 | 开机启动 | 安装目录 |
| --- | --- | --- | --- |
| FreeBSD | `viorka-agent-freebsd-ARCH` | rc.d 的 `viorka_agent` | `/var/db/viorka-agent` |
| macOS | `viorka-agent-darwin-ARCH` | 系统级 launchd 的 `com.vioira.viorka-agent` | `/var/db/viorka-agent` |
| Windows | `viorka-agent-windows-ARCH.exe` | SCM 的 `ViorkaAgent`，自动启动，LocalSystem | `%ProgramFiles%\ViorkaAgent` |

### 首次安装和升级

下面的命令假定已从可信版本下载并检查仓库根目录的安装脚本。首次安装输入 Panel 签发的注册令牌。自动化时将令牌通过管道传给 `--token-stdin` 或 `-TokenStdin`。Panel 生成的整条命令包含令牌，请留意剪贴板和终端历史。批量注册分别追加 `--registration` 或 `-Registration`。只在明确换钥时使用 Panel 生成的 `--reenroll-node=ID` 或 `-ReenrollNode ID` 和新令牌。

FreeBSD 和 macOS 使用 root 终端、POSIX sh、curl 和基础系统工具。FreeBSD 还需 sha256、timeout，macOS 还需 shasum、Perl。首次安装可用 `--ca-file=/绝对路径/ca.pem` 指定 Panel 私有 CA。

```sh
# 首次安装，隐藏输入令牌
sh install.sh install --url=https://panel.example.com --probe-only
# 后续重复安装、恢复或升级，复用现有身份
sh install.sh install
```

Windows 使用管理员权限的 64 位 PowerShell、系统 curl.exe 和支持访问控制的本地文件系统。脚本必须符合本机执行策略。私有 CA 用 `-CaFile` 指定绝对路径。

```powershell
# 首次安装
.\install.ps1 install -Url https://panel.example.com
# 恢复或升级
.\install.ps1 install
```

默认取最新正式版。可选 `--version=vX.Y.Z` 或 `-Version vX.Y.Z` 固定版本。只有在信任下载代理时才使用 `--github-proxy=https://proxy.example.com` 或 `-GitHubProxy https://proxy.example.com`。入口脚本和摘要的信任依赖 HTTPS 下载来源。安装器验证二进制 SHA-256、版本、系统和 CPU。原生探针不内置自动更新公钥。

### 服务和日志

FreeBSD 的 `/usr/local/etc/rc.d/viorka_agent` 默认启用。若已有 `viorka_agent_enable=NO`，请先核实本机策略。macOS 的 LaunchDaemon 在加载时启动。停机使用服务管理器正常发送停止请求，让 Agent 保存账本并关闭管理连接。

```sh
# FreeBSD
service viorka_agent status
service viorka_agent stop
service viorka_agent start
service viorka_agent restart

# macOS，已加载但进程退出时使用 kickstart，卸载任务后使用 bootstrap
launchctl print system/com.vioira.viorka-agent
launchctl kickstart system/com.vioira.viorka-agent
launchctl bootout system /Library/LaunchDaemons/com.vioira.viorka-agent.plist
launchctl bootstrap system /Library/LaunchDaemons/com.vioira.viorka-agent.plist

# FreeBSD 和 macOS，本地日志达到 256 KiB 后截断重写
tail -n 100 /var/db/viorka-agent/agent.log
```

```powershell
Get-Service ViorkaAgent
Stop-Service ViorkaAgent
Start-Service ViorkaAgent
Restart-Service ViorkaAgent
Get-WinEvent -FilterHashtable @{LogName='Application'; ProviderName='ViorkaAgent'} -MaxEvents 100
```

### 恢复与卸载

安装目录内的 `agent.json` 固定使用 `probe_only=true` 和同目录下的 `state`。安装器独占安装锁，核对服务定义和已装程序摘要，先同步候选程序、旧版本副本与 `probe-install.json` 中的试运行记录，再停止旧服务。启动检查失败时尝试恢复旧程序及原运行状态。安装进程意外终止后，重新运行安装器会先核对待恢复记录和文件摘要。遇到未知服务、修改过的程序、锁冲突或损坏的记录时，先检查报错，保留原文件。

普通注册中断后，使用原安装命令和有效令牌重试。安装器会识别尚未绑定节点的密钥并提示输入令牌。已注册的设备升级时请省略令牌，重复传入普通注册令牌会在停止服务前被拒绝。新设备上重新注册既有节点时，如果上次请求中断，请使用同一节点、同一 Panel 地址和原令牌重试，详见[身份恢复](../docs/REGISTRATION.md#显式换钥重新注册保留节点历史)。

Windows 安装器先在私有安装记录中保存事件日志源的归属标识。若创建服务时中断，下次安装会检查该记录并清理本次安装遗留的日志源。旧版无归属标识且没有对应服务的日志源会被保留，需先核实归属。

服务启动检查只确认本地运行情况。还需在 Panel 检查节点在线、主机指标和探测结果。身份拒绝和 TLS 校验失败会使 Agent 退出，请核对证书、配置和凭证。已完成的注册或换钥不会随程序回滚。首次注册已成功但启动失败时，直接运行无令牌的恢复命令。

在 FreeBSD 或 macOS 上执行 `sh install.sh uninstall`，在 Windows 上执行 `.\install.ps1 uninstall`。卸载仅移除受管服务、程序和安装标记，保留配置、身份、账本及其他本地状态。再次安装无需换钥。原生安装器不支持 `--full`、`--foreground` 或引擎参数。

## 自定义节点 User-Agent

面板启用强制校验时，请复制最新安装命令，并用支持 `panel.user_agent.v1` 的安装器和 Agent。命令通过标准输入传递令牌和编码后的 UA，需作为整体保密。下方只有注册令牌的手动示例适用于关闭或观察模式。已有节点应在观察模式下升级并确认回连，无需重新注册。详见[注册与恢复说明](../docs/REGISTRATION.md#面板强制校验-user-agent-时)。

## Linux 安装

仓库根目录的 `install.sh` 提供 POSIX sh 安装入口。以下是手动安装示例。

```sh
(installer=$(mktemp) && trap 'rm -f "$installer"' 0 && curl -fsSL --proto '=https' --proto-redir '=https' 'https://raw.githubusercontent.com/vioira/viorka-agent/main/install.sh' > "$installer" && printf '%s\n' '面板生成的一次性令牌' | sh "$installer" install --url='https://panel.example.com' --token-stdin)
```

命令将安装脚本下载到临时文件，通过标准输入传入令牌，退出时清理脚本。单节点令牌绑定预建节点，有效期为 15 分钟。原节点重新注册时另带 `--reenroll-node=ID`。批量注册时另带 `--registration`，同一令牌可在有效期和剩余配额内注册多台新服务器。复制的完整命令包含令牌，可能留在剪贴板或 shell 历史中。手动安装时省略令牌及其输入选项，可按终端提示隐藏输入。单节点的 ID、名称和类型由 Panel 令牌绑定，无需传入 `-id` 或名称。`--url`（兼容 `-url`）仅接受 HTTPS Origin，不是 `/wss` 地址。未实现的 `-secret`、`-auto_update` 等参数明确拒绝。

需要上述 Linux 平台、POSIX sh、curl、sha256sum，以及 stat、readlink、cmp、mktemp、timeout、df、awk、wc 等基础工具。默认后台安装要求 root、HOME=/root。安装器先识别 DSM 和 procd，其余环境优先使用运行中的 systemd 或 OpenRC（需 supervise-daemon 和支持内置 syslog 的 Agent）。在 amd64 和 arm64 上，无 init 容器支持直接后台启动，需要内核允许 pidfd 及 POSIX 文件锁。后台模式拒绝可由非 root 写入或含符号链接的安装路径。无 root 或需要外部 supervisor 时，请手动运行安装脚本，添加 `--foreground` 以前台运行。仅隐藏输入模式额外需要 stty 和交互终端。可选 `--version=vX.Y.Z` 固定安装版本；省略时查询最新正式 Release。首次安装、重新注册和更新都会检查安装目录内可执行的 Agent。若其报告的版本和平台与目标完全一致，直接复用本地程序，跳过安装包和 SHA-256 文件下载。配置校验、所选注册和服务启动流程照常执行。私有 CA 可追加 `--ca-file=/absolute/path/ca.pem`，仍验证主机名。

**独享中转的连接跟踪**。在 systemd 或 OpenRC 宿主机上新建默认托管配置或指定 `--engine=realm` 时，后台安装器在注册成功后、启动服务前检查 `/proc/sys/net/netfilter/nf_conntrack_count`。缺失时尝试 `modprobe -b nf_conntrack` 并重新检查，遵守模块黑名单。服务启动成功后为可加载模块配置 `/etc/modules-load.d/viorka-conntrack.conf`。内核内置时无需写入。已有同名文件不会覆盖，卸载时也不会卸载共享模块或删除宿主机配置。

可用 `--skip-conntrack` 跳过。纯探针、只托管 sing-box 或 Xray、前台安装、容器以及沿用已有配置的升级和转后台均不自动修改宿主机。无法加载或持久化时安装器会警告，Agent 仍可启动。旧节点请由宿主机管理员核对连接跟踪、nftables 和 `CAP_NET_ADMIN`，修复后重启 Agent，在面板「Agent 健康 → 能力信息」确认「中转逐线路准入」。模块已加载本身不能保证准入能力可用。

下载前和替换前均通过 `df -Pk` 检查安装目录。至少留出 1 MiB 用于状态、校验文件与元数据，另需容纳下载的程序及适用的监管程序副本。升级优先用同一文件系统内的硬链接备份旧程序，无法创建硬链接时按旧程序实际大小另留一份空间并先复制。空间不足时先检查 `df -Pk "$HOME"`，避免清理身份和账本所在的 `state/`。

手动升级已有的 systemd 或 OpenRC 后台服务时，若涉及监管程序或服务模板切换，安装器会备份原服务模板、监管程序和模板摘要。升级重启失败时，安装器尝试恢复原程序及这些文件，按需重载 systemd，再重启并检查 Agent 服务。已完成的注册或换钥不会回滚。若提示服务文件恢复失败，请保留提示中的 `.service-rollback-*` 目录供排查。

GitHub 下载默认直连。已下载脚本可用 `sh install.sh install --url=https://panel.example.com --github-proxy=https://ghfast.top`，通过代理查询最新正式版本并下载二进制和 SHA-256 文件。面板的安装弹层也可以生成代理命令，并将入口脚本的下载一并切换到代理。自定义地址须为 HTTPS 前缀，格式为 `https://代理地址/完整GitHub链接`，前缀可带端口和路径。代理若不支持最新版本查询，可用 `--version=vX.Y.Z` 指定版本。请使用信任的代理，因为代理同时提供安装文件和校验文件。注册令牌仍经标准输入传给安装器，Agent 仍直接连接面板。

旧版 `$HOME/.local/share/viorka-agent` 不会自动迁移。迁移前先停止 Agent 管理进程并备份原目录，将完整目录（包括 `state` 身份）迁到 `$HOME/.viorka-agent`，更新 `agent.json` 的 `state_dir` 为新目录的绝对路径。原 systemd/OpenRC 服务仍引用旧路径；确认归本安装器所有后移除旧 Agent 服务文件，再用 `sh install.sh service` 创建新服务。保留备份，不要重新注册或停止代理引擎。

安装到当前用户 `$HOME/.viorka-agent`，新目录 0700，配置 0600。可重复执行同一条安装命令：

- 通过 Linux `/proc/PID/exe` 检查本安装路径的 Agent 进程；空目录或下载残留不再视为安装成功，下载 404 后修正 `--version` 即可重试，无需删除目录。
- 已存在 `state/identity.json` 时保留身份和配置，跳过注册，无需提供 `--url` 和 `--token`；本次 URL、CA 不会改动已有节点；若普通单节点安装同时提供新令牌，安装器通过 `/dev/tty` 提供「覆盖重新安装 / 退出并查看恢复说明」选择，默认退出；无终端时退出，不自动覆盖。覆盖需要 `flock`，停止本安装器管理的 Agent 后备份旧配置和整个 `state`，按本次 URL、CA 和令牌创建新配置及身份；前台或外部 supervisor 进程需先手动停止。删除旧节点后新建节点的恢复步骤见 [身份生命周期](../docs/REGISTRATION.md#删除旧节点后注册新节点)。已注册但停止的 Agent 同样复用身份。身份存在但配置缺失时拒绝重新注册，需恢复原配置。
- 二进制和校验文件下载到独立临时目录，SHA-256、版本和 `config-check` 验证通过后才替换二进制。首次安装生成的配置也在临时目录校验通过后才写入正式路径。退出时清理本次临时文件。
- 现有服务必须与安装器模板完全匹配且权限安全（systemd 不允许 drop-in），才能复用并重启。自定义或第三方服务拒绝接管。替换二进制前将旧程序备份为 `viorka-agent.previous`；服务重启失败返回非零并尝试恢复旧二进制和服务，恢复失败明确提示人工处理。
- 已运行的前台 Agent 不重复启动；只更新磁盘二进制，提示通过原 supervisor 或终端重启。未运行时启动前台 Agent。进程状态和服务状态不代表 Panel 握手成功。

已安装的服务器可直接升级并重启后台 Agent：

```bash
curl -fsSL --proto '=https' --proto-redir '=https' 'https://raw.githubusercontent.com/vioira/viorka-agent/main/install.sh' | sh -s -- install --version=v0.1.0-bate.9
```

`--version` 按完整标签匹配目标版本。`v0.1.0-beta2` 与 `v0.1.0-beta.2` 是两个不同标签，不自动纠正版本。404 提示检查标签及对应架构资产是否已发布。

安装器使用 `.install-lock` 目录排斥并发安装。常规退出会释放；SIGKILL/断电可能残留锁，确认无安装进程后可用 `rmdir "$HOME/.viorka-agent/.install-lock"` 解除。旧二进制备份和身份会保留，但断电后的自动事务恢复尚未实现。隐藏输入模式会恢复终端回显，安装器通过标准输入将令牌传给 Agent。

在 systemd 和 OpenRC 上，默认安装注册完成后创建并启动 `viorka-agent` 服务、设置开机自启，然后返回命令行。systemd 服务文件为 `/etc/systemd/system/viorka-agent.service`，OpenRC 为 `/etc/init.d/viorka-agent`，使用 supervise-daemon。后台进程启动不等于 Panel 已在线；成功完成协议握手后记录 `Panel connected; session established`，重连成功也会记录。Agent 断开后自行重连；进程异常退出由服务管理器进行有界频率重启。

## OpenWrt 与 procd

适用于上表中由 procd 作为 PID 1 的 Linux 环境，包括采用这一启动方式的 NWRT。新装时使用 Panel 生成的原命令即可，安装器会写入 `"probe_only": true` 并拒绝 `--engine`。在其他支持的系统上，新装时也可以显式附加 `--probe-only`。前台安装使用 `--foreground` 即可，自动启用同样的纯探针限制。详见 [纯探针模式](../docs/CONFIGURATION.md#纯探针模式)。

安装前确认设备时间已同步、系统 CA 可用，`/root` 持久可写，空间足够容纳程序、更新临时文件、上一版本和账本。除了通用依赖，后台模式需要系统提供 `/etc/rc.common`、`/lib/functions/procd.sh`、`ubus`、`jsonfilter` 和 `flock`。部分精简固件缺少 `curl`、`stat` 或 `timeout`，需从对应固件的软件源补齐。`stat` 和 `timeout` 可分别由 `coreutils-stat` 和 `coreutils-timeout` 提供。BusyBox 的 `timeout` 需支持 `-k` 或 `-s KILL`。不支持的 CPU 架构无法使用当前 Release。

```sh
/etc/init.d/viorka-agent status
/etc/init.d/viorka-agent enabled
/etc/init.d/viorka-agent stop
/etc/init.d/viorka-agent start
/etc/init.d/viorka-agent restart
logread -e viorka-agent
```

服务文件为 `/etc/init.d/viorka-agent`。安装器用 `ubus` 验证实例的命令与运行状态，并核对 `/etc/rc.d` 下的启动和停止链接。日志交给系统日志服务。普通断网由 Agent 退避重连。procd 模板不启用自动拉起，避免在永久身份拒绝或 TLS 校验失败后反复重启。进程退出后需检查日志，排除故障后再启动。

开机前 120 秒内启动 Agent 时，若内核显示尚未校时或系统时间早于程序文件的修改时间，Agent 会每秒检查一次，最迟等到系统启动满 120 秒。时间正常但内核无法报告同步状态时直接继续。等待期间可停止服务。超时后仍按当前时间严格验证 TLS，若验证失败，请先校时再启动服务。

从已有前台安装转后台时，先停止前台 Agent，保留现有身份，确认二进制支持 `config-check --require-probe-only`。新版前台安装可直接执行 `sh install.sh service`。旧配置缺少纯探针标志时，先在 `/root/.viorka-agent/agent.json` 设定 `"probe_only": true` 并移除 `engine` 和 `engine_session_limits`。普通卸载用 `sh install.sh uninstall`，默认保留配置、身份和状态。

ARM64 和 AMD64 的旧版直启服务（包括 v0.5.1 和 v0.6.0）可直接迁移到支持 procd 签名更新的发行版。下载并核验配套的新版官方安装器后，在节点上以 root 执行一次 `sh install.sh install`。下载需要代理时附加 `--github-proxy=<HTTPS 前缀>`，无需注册令牌。安装器只迁移匹配官方模板的服务，先留存原程序和服务文件，再检查新服务的进程号、可执行文件和本地就绪记录。若启动失败，安装器尝试恢复旧程序、监管文件和服务模板。

节点重新连接后，在「Agent 健康」确认支持签名升级。管理员可在「设置 → Agent 与运行」开启自动更新，有更新时也可手动升级。两种方式都保留纯探针限制。监管程序与主程序分开存放，平时只有 Agent 常驻。更新时请为监管程序、当前版本、上一版和下载文件预留空间，缺少硬链接支持的文件系统还需要恢复副本的空间。开机校时在监管程序开始试运行或回滚前完成，校时超时仍执行正常的 TLS 验证。ARM32、MIPS、未带签名更新公钥的构建及前台安装继续使用安装器更新。

在 Panel 的流量设置中选择实际出口网卡，例如 PPPoE 的 `pppoe-wan`，避免同时统计桥、物理接口和拨号接口。具体名称以设备为准。本地 `network_filter.include` 只补回默认排除的接口。

## 群晖 Synology DSM

在有持久可写 `/root`、支持 `/usr/local/etc/rc.d/` 开机脚本的 DSM 主机上，以 root 执行 Panel 的安装命令。安装器在 `/etc.defaults` 或 `/etc` 中同时找到 `synoinfo.conf` 与 `VERSION` 后优先使用 DSM 模式，即使 systemd 也在运行。前台与后台均要求 `"probe_only": true`，拒绝 `--engine`。已有配置请先按[纯探针模式](../docs/CONFIGURATION.md#纯探针模式)调整。DSM 不支持远程自更新。

后台依赖 `mkfifo`、`nohup`、`flock`、可读的 `/proc` 和支持 `-c %u/%a/%h` 的 stat。安装器创建 root 管理的可执行脚本 `/usr/local/etc/rc.d/viorka-agent.sh`，采用 [DSM 开发指南中的 rc.d 机制](https://global.download.synology.com/download/Document/Software/DeveloperGuide/Firmware/DSM/6.0/enu/DSM_Developer_Guide_6_0.pdf#page=95)。安装后先检查状态和 Panel 是否在线，再在维护窗口重启 NAS 验证自启。不同机型和 DSM 版本是否执行 rc.d 需实测。缺少依赖或系统不执行此目录时，可改用 `install --foreground --probe-only` 并由外部服务管理器启动。

```sh
/usr/local/etc/rc.d/viorka-agent.sh status
/usr/local/etc/rc.d/viorka-agent.sh stop
/usr/local/etc/rc.d/viorka-agent.sh start
/usr/local/etc/rc.d/viorka-agent.sh restart
```

服务会核对程序路径、完整启动参数和私有停止管道 `.dsm-stop`，通过管道请求正常退出，最多等待 20 秒。同名第三方服务、模板被改动或进程归属不明时拒绝操作。日志交给本地 syslog，无法写入时回退到 `/root/.viorka-agent/openrc-fallback.log`。服务异常退出后请排查日志再启动，脚本不会自动重复拉起。

已有身份时运行 `sh install.sh install` 原地升级，启动失败会尝试还原旧程序和服务。首次注册后启动失败，先检查日志、配置和身份，修复后可运行 `sh install.sh service`，无需重新注册。默认 `sh install.sh uninstall` 移除服务和程序，保留身份、配置和账本。

## 无 init 容器和其他后台管理方式

以 root 在无 init 容器内执行 Panel 安装命令即可后台运行。安装脚本和 Agent 都会检查 `/.dockerenv` 和 `/run/.containerenv`。如果两个标记都不存在，则要求 `readlink /proc/1/ns/pid` 和 `readlink /proc/self/ns/pid` 显示同一个独立的 PID 命名空间。Linux 初始命名空间 `pid:[4026531836]` 不满足此条件。无标记且无法确认独立命名空间时，可用 `install --foreground` 运行探针，或交给外部 supervisor 管理。

无标记容器需要同时更新安装脚本和 Agent。仅更新脚本时，旧版 Agent 可能无法通过 `container-service --supported` 检查。

Linux amd64 和 arm64 的签名发行版支持无 init 容器和符合上述条件的 PRoot 环境通过面板更新。安装器使用 `update-supervisor --container` 核对支持情况。支持时，独立的 `viorka-agent-supervisor` 常驻并持有容器进程锁，负责启动 Agent、验证签名、切换版本和回滚。未带更新公钥或尚不支持容器监管的版本沿用直启模式，需要在节点上更新。

已有直启安装（包括 v0.6.4 和 v0.6.5）需使用 v0.6.6 或更高版本的签名版 Agent 和配套安装器，执行一次 `sh install.sh install`。保留原配置和身份，无需注册令牌。重新连接后，在「Agent 健康」核对签名更新能力，在「设置 → Agent 与运行」选择手动或自动更新。仅更换下载代理不会启用监管。

两种模式均检查服务标记、进程身份、独立会话、`NoNewPrivs` 和进程锁。服务在写入第一条日志前退出时，启动命令会尝试将退出状态写入 `/root/.viorka-agent/container.log`。若没有日志，请保留终端上的启动错误。

若安装已经显示 `identity registered and saved`，无需再次提交令牌。若另有手动启动的前台或临时进程，请先停止该进程。用新版 `sh install.sh install` 原地更新，安装器会复用现有配置和身份，并自动重启已核实的后台服务。

在 PRoot 中重新登录后，`/proc/<pid>/exe` 可能指向临时加载器。v0.6.2 和 v0.6.3 的 `container-service status` 此时可能报告 `container process executable mismatch`，旧 Agent 仍可能在运行。请保留服务标记和锁文件，使用新版安装脚本和包含修复的 Agent 版本原地更新。安装器会在替换程序前用已校验的目标版本核对持锁进程、启动参数和可执行映射。若仍无法确认归属，安装器会停止更新，保留原程序。

Agent、sing-box、Xray 和 Realm 各自脱离安装终端。Agent 管理命令和日志如下：

```sh
/root/.viorka-agent/viorka-agent container-service status
/root/.viorka-agent/viorka-agent container-service stop
/root/.viorka-agent/viorka-agent container-service start
/root/.viorka-agent/viorka-agent container-service restart
tail -f /root/.viorka-agent/container.log
```

日志上限 256 KiB，写满后从头记录。进程退出或容器重启后需要显式启动。若更新中断且主程序无法运行，请直接执行 `/root/.viorka-agent/viorka-agent-supervisor container-service start`。监管程序会识别自身的更新锁，优先从 `viorka-agent.previous` 恢复中断的试运行。请保留安装锁、服务标记和更新记录。

Agent 更新不会重启已运行的引擎。容器整体重启后，可从 Panel 启动所需的托管引擎。重建容器时如需沿用身份和引擎配置，请持久化 `/root/.viorka-agent` 和 `/var/lib/viorka-engines`。

已有前台安装可复用身份转为后台：先 Ctrl+C 停止前台 Agent，下载并审阅新版安装脚本，然后执行 `sh install.sh service`。此子命令不下载二进制、不注册、不覆盖已有服务；如果已有服务，直接用服务管理器启动或检查。旧二进制需更新到包含成功日志的版本才会输出该日志。

systemd：

```sh
systemctl start viorka-agent
systemctl stop viorka-agent
systemctl restart viorka-agent
systemctl status viorka-agent
journalctl -u viorka-agent -n 100 --no-pager
journalctl -u viorka-agent -f
```

OpenRC：

```sh
rc-service viorka-agent start
rc-service viorka-agent stop
rc-service viorka-agent restart
rc-service viorka-agent status
```

OpenRC 服务由 Agent 直接写本地 syslog。套接字不可用时，诊断暂写入 `/root/.viorka-agent/openrc-fallback.log`（0600，256 KiB 写满后从头记录），syslog 恢复后重新连接。安装器接受能直接写 syslog 的版本，并可原地更新仍采用动态日志检查的上一个 OpenRC 服务模板。更早的外部日志模板需要手动处理。当 `/dev/log` 是套接字时，安装器分别检查默认日志文件和内存缓冲区。两者都可读时会列出两组命令。切换日志配置后，旧文件可能仍可读，新日志去向以当前 syslog 配置为准。

查看默认日志文件：

```sh
grep 'viorka-agent' /var/log/messages | tail -n 100
tail -f /var/log/messages | grep 'viorka-agent'
```

使用 BusyBox syslog 内存缓冲区时执行以下命令。

```sh
logread | grep 'viorka-agent' | tail -n 100
logread -f | grep 'viorka-agent'
```

若套接字存在且两个来源都不可读，请查看 syslog 配置中的实际日志去向。若 `/dev/log` 被普通文件、指向非套接字的符号链接或悬空链接等占用，请先检查文件类型、链接目标和 syslog 配置。此时直接启动 syslogd 可能替换现有文件。

仅当 `/dev/log` 路径完全缺失时，安装器才提示启用 syslog 的方式。Agent 可以先启动，启用 syslog 后即可收集新日志。已有 OpenRC `syslog` 服务时，以 root 执行 `rc-service syslog start`。精简 Alpine 容器已有 BusyBox `syslogd`、但缺少 OpenRC `syslog` 服务时，可以以 root 临时启用日志收集。

```sh
busybox syslogd -O /var/log/messages
tail -F /var/log/messages | grep 'viorka-agent'
```

临时启动的 syslogd 随容器停止。启用前未写入的日志无法补回。安装器只检查日志来源，启用 syslog 由用户执行。

OpenRC 的停止命令校验监督进程身份，以容器中已退出的僵尸进程为退出状态，并等待监督进程清理 PID 文件。确认 Agent 与监督进程均已退出后输出 `[ ok ]`，最多等待约 30 秒。

安装器按本次操作显示计划、带编号的执行步骤和完成结果。计划列出当前磁盘版本（如有）、目标版本、安装目录、身份处理和安装前检测到的进程。本地程序的版本和架构均与目标一致时，跳过下载和程序替换，继续执行适用的配置校验、注册与服务操作。自动查询最新正式版时，会在计划前显示查询提示。

首次安装后显示完整的管理、日志、更新和卸载命令。日常更新和原节点换钥后仅显示状态与日志入口。后台服务启动或重启后会检查服务状态；请从面板或本次启动后的握手日志确认连接。已有前台进程由原终端或 supervisor 重启以加载新程序。终端可显示颜色，设置 `NO_COLOR` 或 `TERM=dumb` 可关闭。重定向的输出流使用纯文本。

如果 OpenRC 提示 `/sys/fs/cgroup/openrc.viorka-agent` 所在文件系统只读，或在依赖缓存阶段报告 `hwdrivers`、`machine-id` 缺少 `dev`，请结合 `rc-service viorka-agent status` 与 Agent 日志判断结果。状态为 `started` 表示 OpenRC 已启动服务，Panel 在线仍以握手日志或面板状态为准。安装器沿用宿主机的 OpenRC 与 cgroup 设置。[OpenRC 服务与 cgroup 文档](https://github.com/OpenRC/openrc/blob/master/user-guide.md#ulimit-and-cgroups)

输出中的更新命令不含注册令牌，复用现有配置和身份，默认选择最新正式版，也可追加 `--version=vX.Y.Z`。后台模式更新成功后自动重启 Agent；前台模式保留 `--foreground`，已有进程需自行重启。更新命令无需提供 `--url` 和 `--token`；首次安装、注册未完成或使用令牌重新安装时仍需提供 `--url`。请使用原安装用户执行这些命令；后台模式为 root。

日志轮转和保留上限由系统 journald/syslog 配置负责；安装器不创建无界追加日志文件。服务启动失败保留身份及服务文件并返回非零状态，排查后通过上述管理命令恢复，不要重新注册。支持手动重复安装更新，无定时自动更新功能。

前台模式（`install --foreground`）或已有安装手动运行：

```sh
"$HOME/.viorka-agent/viorka-agent" run --config "$HOME/.viorka-agent/agent.json"
```

Linux 后台安装可用以下命令仅卸载 Agent（以 root、`HOME=/root` 执行）。

```sh
curl -fsSL --proto '=https' --proto-redir '=https' \
  'https://raw.githubusercontent.com/vioira/viorka-agent/main/install.sh' \
  | sh -s -- uninstall --agent-only
```

也可下载、审阅脚本后执行 `sh install.sh uninstall --agent-only`，跳过所有清理选项，保留配置、状态和引擎。`--agent-only` 与 `--full` 互斥。手动执行 `sh install.sh uninstall` 可进入原有交互流程。默认卸载无需面板地址、Token 或额外下载。

- 自动识别 DSM、systemd、OpenRC、procd 或容器后台模式，只处理与本安装器模板完全匹配的 `viorka-agent` 服务；自定义服务、systemd drop-in、不安全路径或权限均拒绝操作。
- 先停止 Agent 并确认停止，再取消开机自启（OpenRC 逐个清理实际包含该服务的 runlevel，并确认没有残留链接）、移除 Agent 服务文件及 `viorka-agent` / `viorka-agent.previous`。systemd 同步执行 daemon-reload。
- 在终端运行 `sh install.sh uninstall` 时，脚本核实配置允许管理引擎后，依次询问是否卸载每个检测到的托管引擎，最后询问是否保留配置。例如只卸载 sing-box 时，对 sing-box 输入 `y`，对 Realm 回车。未选择的引擎继续运行，保留自启和配置。全部回车或无终端时沿用默认行为，只卸载 Agent。
- `sh install.sh uninstall --full` 跳过提问并清理 Agent 配置与状态。只有在支持引擎管理的主机上核实本地配置允许管理引擎后，才会同时卸载所有有 Agent 托管记录的引擎。纯探针、配置已删除或系统不支持托管引擎时，已有引擎和配置均保留。引擎卸载会停止服务、取消自启、移除 systemd unit 或 OpenRC 服务和程序。只有受支持的 root 安装可管理主机引擎。DSM、procd、ARM32 和 MIPS 上不会选择或卸载引擎。脚本优先使用本机支持 `uninstall-engine --mode` 的 Agent，清理前会再次核实权限。旧版本或已移除程序时，需要能访问包含卸载助手的官方 Release，脚本会下载并校验临时程序。
- 选择删除配置或使用 `--full` 会删除安装目录中的 `agent.json`、`state/`（含身份、Journal 和流量账本）以及所选引擎的私有目录。保留配置时，sing-box 的本地计量数据也保留。外部 CA、自定义状态路径、退役节点备份和 Panel 上的节点记录由运维单独处理。
- 与安装/更新共用 `.install-lock`，可重复执行。停止、状态检查或取消自启失败均返回非零并保留服务文件和程序；删除服务后刷新 systemd 失败时保留程序，修复后可重试。失败前已完成的停止或禁用操作不会自动撤销。
- 前台安装由原用户先停止 Agent / 外部 supervisor，然后执行 `sh install.sh uninstall --foreground --agent-only`。如需交互选择，可省略 `--agent-only`。脚本检查 `/proc` 中当前安装路径的进程；仍在运行时拒绝删除，不使用进程名批量杀进程。无法读取 `/proc/self/exe` 时拒绝卸载。
- 后台卸载要求 Linux、root、HOME=/root、受支持的后台模式及 stat/readlink/cmp/timeout 等基础工具。删除现有 Agent 状态目录需要 `flock`。若服务被手动改动、迁到其他目录或使用其他 supervisor，需按实际配置手动卸载。

安装器回归测试：`python3 scripts/test_install.py`；卸载回归测试：`python3 scripts/test_uninstall.py`。使用真实 shell、PTY、文件权限与 SHA-256，下载/平台/Agent 可执行文件使用本地 fixtures；卸载测试使用临时目录和服务管理器、`/proc` fixtures，覆盖保留数据、拒绝第三方服务、停止失败、残留进程、锁及重复卸载。不访问生产数据，不替代真实 Linux Release 安装验收。

SHA-256 用于完整性校验，发布来源依赖 GitHub HTTPS 与仓库发布权限；独立签名验证和真实 VPS Release 安装验收尚未完成。服务测试 `python3 scripts/test_services.py` 使用临时目录验证文件保护及错误处理；CI 中 `scripts/test_services_linux.sh` 使用真实 Ubuntu systemd 和 Alpine OpenRC 验证启动、崩溃恢复、停止、卸载、身份保留及无关进程存活（Agent 进程为本地 fixture）。同一脚本也可在可丢弃的 OpenWrt 中手动验证 procd，详见 [开发指南](../docs/DEVELOPMENT.md#可选专项测试)。该脚本仅允许在可丢弃的 root 测试环境运行，不用于生产主机。

## 更新检查与受控升级

```sh
"$HOME/.viorka-agent/viorka-agent" update-check
"$HOME/.viorka-agent/viorka-agent" update-check --prerelease --config "$HOME/.viorka-agent/agent.json"
```

检查只读取官方 `vioira/viorka-agent` GitHub Releases，输出 JSON：`current`、`candidate`、`platform`、`channel`、`status`，有更新时附 `installer` 下载地址及 `upgrade` 精确版本命令。默认按 SemVer 选最高正式版；`--prerelease` 同时考虑正式版和预发布，草稿和非法标签跳过，构建元数据不参与大小比较。当前为预发布也需显式选择预发布通道。不会自动降级。

`update-available`、`up-to-date`、`ahead` 返回 0；`no-release`、`unsupported-platform`、`asset-missing`、`checksum-missing` 及网络错误返回 1，参数或配置错误返回 2。候选版本缺少当前 Linux 架构对应的二进制或 `.sha256` 时拒绝给出升级入口，不静默退回较老版本。检查只确认校验文件存在，下载时才验证内容和二进制摘要。

请求共用 30 秒 deadline，支持 SIGINT/SIGTERM 取消；每页响应最多 4 MiB、最多 10 页，每页 100 条，超限报错。TLS 使用系统 CA 并验证主机名，拒绝 API 重定向。仅显式传入 `--config` 时读取其中的 `dns_fallback_servers`，复用系统 DNS 优先、DNS 失败才尝试备用服务器的策略，不读取身份或向 GitHub 发送 Panel 凭证。安装脚本 curl 下载仍使用主机网络配置。

取得检查结果后，从输出的 `installer` 地址下载并审阅 `install.sh`，用原安装用户执行输出的 `upgrade`，例如：

```sh
sh install.sh install --version=v1.2.3
# 原安装为前台或外部 supervisor 模式：
sh install.sh install --version=v1.2.3 --foreground
```

必须使用输出的精确版本；省略 `--version` 的旧入口仍跟随 GitHub Latest，可能与按 SemVer 排序的候选不同。指定预发布无需额外安装参数。安装器严格接受 v 开头的 SemVer；二进制下载上限 128 MiB，摘要文件上限 128 字节，缺失、格式错误或 SHA-256 不匹配均拒绝切换；校验通过后执行 `version`，其版本及平台必须与指定产物一致，再执行配置检查。后台安装升级会重启 Agent，失败时仅在本次替换过程序的情况下恢复旧二进制，再尝试恢复服务；身份、配置和代理服务保持原状。前台已有进程继续运行旧版本，需通过原终端或 supervisor 重启；未运行时进入前台运行。

实现参考了 [cfsm-agent 的版本筛选流程](https://github.com/huilang-me/cfsm-agent/blob/main/internal/cfprobe/update.go)，保留显式检查和用户执行安装的方式。`update-check` 只查询版本。安装器校验 SHA-256，受管的远程更新另行校验 Ed25519 签名。

安装时需要 `timeout`；下载后二进制的版本/平台检查限时 10 秒，超时后最多再等待 2 秒强制终止，失败时保留已有二进制、配置和身份。

### 面板自动更新和手动更新

支持 Linux amd64/arm64 上受管的 systemd、OpenRC、[procd 纯探针](#openwrt-与-procd)和[无 init 容器](#无-init-容器和其他后台管理方式)服务，排除 DSM。需从带更新公钥的发行版引导安装一次。官方安装器会配置私有的 `viorka-agent-supervisor`。服务入口启动时先核对更新记录与服务模板。无 init 容器保留独立监管进程，其他新安装平时直接运行 Agent，更新与中断恢复期间才另外启动受监管的 Agent 进程。仅经 Panel 更新主程序的旧节点仍由原有监管程序托管。前台运行和未配置签名的本地构建可继续使用原安装方式。自动更新开关在 Panel 按节点保存，默认关闭。

发行工作流使用 GitHub Actions 的 `release` Environment。请在该环境中配置 Secret `AGENT_UPDATE_SIGNING_KEY`（独立保管的 Ed25519 PKCS#8 PEM 私钥）和变量 `AGENT_UPDATE_PUBLIC_KEY`（对应公钥的 DER SubjectPublicKeyInfo，以标准 Base64 单行编码）。工作流仅在 amd64 和 arm64 构建中嵌入公钥，签名前核对公私钥是否匹配。每个二进制旁新增 64 字节原始签名 `.sig`，签名输入依次为版本标签、资产名和小写 SHA-256，每项以 LF 结束。保留已有的 `.sha256` 产物。发布负责人配置正式密钥后才可发布；更换信任根需先安排已安装节点的引导升级。

准备阶段验证签名、内容摘要、版本、架构及现有配置。监管进程保存 `viorka-agent.previous` 并持久写入试运行状态后切换二进制。新进程须读取注册身份、完成本地初始化并持续运行三秒。启动失败或试运行中断时恢复旧文件并再次检查旧进程。Panel 暂时失联时，本地健康判定继续进行；恢复管理连接后补报结果。管理连接会短暂中断，更新流程只操作 Agent。当前升级状态保存在安装目录的 `.agent-update.json`，旧任务回执与幂等键摘要保存在 `.agent-update-history.json`。

如报告回滚失败或超过结果核对期限，请在节点查看 Agent 管理服务日志、磁盘上的 `viorka-agent version` 和本地更新记录。确认无更新进程后，用官方安装器覆盖安装已知正常的明确版本，复用原有配置及身份。安装器占用的目录锁与更新器创建的符号链接锁均位于 `.install-lock`；试运行或恢复期间应先让监管进程完成核对。

面板托管更新也可为每个节点保存独立的 HTTPS 下载代理。在节点详情的「Agent 版本与更新」中配置。支持 `agent.update.delivery.v1` 的签名监管程序将签名与二进制从同一下载源读取，验证 Ed25519 签名与 SHA-256，并把失败阶段和原因回报面板。老安装可用官方安装器的 `--github-proxy` 原地更新主程序和监管程序。
