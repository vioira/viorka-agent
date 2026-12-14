# Viorka Agent

**Viorka** 的独立节点守护进程仓库。负责向 Panel 主动建立加密管理通道、采集主机与网络监控指标、维护月/日流量账本，以及在受支持的 Linux 主机上受控管理代理引擎生命周期。

## 设计边界

- **主动出站连接**：仅通过 HTTPS / WSS 向 Panel 发起出站连接，不监听入站管理端口，不要求公网 IP 或 UDP。
- **控制面与数据面分离**：代理业务流量由 `sing-box`、`Xray`、`Realm` 等独立进程承载，Agent 仅负责控制与观测。
- **离线与卸载保护**：Panel 失联、Agent 重启或卸载都不会停止已有代理服务，也不删除用户身份、配置或第三方服务。
- **无通用远程 Shell**：只接受经协议校验和能力协商的白名单类型化任务，不执行远端命令字符串或任意脚本。

## 当前实现能力

- **身份与管理通道**：Ed25519 本地密钥、单节点/批量注册、显式换钥重注册、Challenge-Response 短期会话复用、严格 TLS 校验、Panel 公开地址迁移（`panel.origin.v1`）、断线指数退避重连与优雅停机通知。
- **Telemetry v3 监控与流量账本**：Linux CPU、内存/Swap、套接字、网卡速率、负载、进程数、去重本地文件系统容量、底层整盘磁盘 I/O 汇总、公网 IPv4/IPv6、TCP 线路探测（`node.tcp_probe.v2`）、本地持久化月/日流量账本（`traffic.dat`）与 `traffic.calibrate` 校准；支持无订阅 HTTP POST 与实时订阅 WSS 自动切换及有界内存补传。
- **原生纯探针**支持 FreeBSD、macOS 和 Windows 的 amd64、arm64，分别由 rc.d、launchd 和 Windows 服务管理。采集口径和不可用指标见[监控说明](docs/MONITORING.md)。
- **托管代理引擎（`engine.manage.v9`）**：在 Linux `amd64`/`arm64` + root + systemd、OpenRC 或无 init 的 Docker 容器环境下管理 sing-box 1.x（最低 1.14.5）、Xray 26.x（最低 26.10.31）、Realm 2.x（最低 2.9.6）。支持官方稳定版本选择与同大版本升级。支持按节点架构下载、SHA-256 校验、结构化配置渲染、端口/目标预检、原子切换、健康检查、切换后服务操作失败的有界回滚、配置只读核对、托管引擎恢复与 Realm 线路探测。安装时检测并拒绝接管第三方实例。
- **更新与诊断**：只读版本检查（`update-check`）、官方后台安装的 Ed25519 签名自更新与试运行回滚（`agent.update.v1` + `viorka-agent-supervisor`），以及 `doctor` 本机/公网 IP/Panel 传输层诊断。

## 快速安装、更新与卸载

在 Panel 添加节点、批量注册或换钥重注册时，复制安装命令，无需选择操作系统。保留命令中的换行，完整粘贴后按回车。批量注册可在有效期和剩余配额内，把同一条命令粘贴到多台不同系统的新节点。命令含注册令牌，可能留在剪贴板和终端历史中，请勿分享。

Linux、FreeBSD、macOS 使用 root 的 `sh`、`bash` 或 `zsh`，Windows 使用管理员权限的 64 位 Windows PowerShell 5.1 或 PowerShell 7。脚本自动识别系统和架构，可在「高级选项」选择「仅运行探针」或设置 GitHub 下载代理。详见 [Panel 通用命令](packaging/README.md#panel-通用命令)和[原生纯探针](packaging/README.md#原生纯探针)。

以下是 Linux 手动安装示例，令牌通过标准输入传入。

```sh
(installer=$(mktemp) && trap 'rm -f "$installer"' 0 && curl -fsSL --proto '=https' --proto-redir '=https' 'https://raw.githubusercontent.com/vioira/viorka-agent/main/install.sh' > "$installer" && printf '%s\n' '面板生成的一次性令牌' | sh "$installer" install --url='https://panel.example.com' --token-stdin)
```

- 仅采集主机监控和网络探测时附加 `--probe-only`。ARMv6、ARMv7、MIPS 32/64 位两种字节序、群晖 DSM 和使用 procd 的 OpenWrt 系列（含 NWRT）在新装时自动使用纯探针。前台安装也会检查权限和引擎管理能力，条件不满足时自动使用纯探针并拒绝 `--engine`。参阅 [OpenWrt](packaging/README.md#openwrt-与-procd) 和 [群晖 DSM](packaging/README.md#群晖-synology-dsm) 安装说明。
- 原节点换钥重新注册附加 `--reenroll-node=ID`；批量注册附加 `--registration`。
- 需要通过代理访问 GitHub Release 时附加 `--github-proxy=https://代理前缀`；无 init 的 Docker 容器可直接后台安装；无 root 时附加 `--foreground`。

### 一键更新 Agent

已注册的 Linux 后台节点以 root 身份执行（`HOME=/root`）。安装器会更新到最新正式版，复用现有配置和身份，并重启 Agent 服务。

```sh
(installer=$(mktemp) && trap 'rm -f "$installer"' 0 && curl -fsSL --proto '=https' --proto-redir '=https' 'https://raw.githubusercontent.com/vioira/viorka-agent/main/install.sh' > "$installer" && sh "$installer" install)
```

前台安装由原安装用户执行，在右括号前追加 `--foreground`。已有前台进程需重启以加载新版。

### 一键卸载

管理员在 Panel「节点详情 → 设置 → Agent 与运行」复制通用卸载命令，在目标节点执行。命令无需令牌，只移除受管 Agent 服务和程序，保留配置、身份、账本和正在运行的代理服务。

Linux 后台安装也可手动执行以下命令，需确保 GitHub `main` 上的脚本已支持 `--agent-only`。

```sh
curl -fsSL --proto '=https' --proto-redir '=https' 'https://raw.githubusercontent.com/vioira/viorka-agent/main/install.sh' | sh -s -- uninstall --agent-only
```

完整安装参数、后台进程管理、日志查看、私有 CA、自更新和故障恢复见 [安装与发布说明](packaging/README.md)。

## 源码构建与常用命令

构建需要 **Go 1.26+**（以 `go.mod` 为准）：

```bash
go test ./...
make build
./bin/viorka-agent version
./bin/viorka-agent doctor
./bin/viorka-agent config-check --config ./examples/agent.example.json
./bin/viorka-agent update-check
```

- 首次注册：`./bin/viorka-agent register --config PATH --token-stdin`
- 运行节点：`./bin/viorka-agent run --config PATH`
- 从 `main` 分支拉取源码并运行测试节点：`bash scripts/run-test-node.sh`（详见 [入门指南](docs/GETTING_STARTED.md#从-main-分支运行服务器测试节点)）

## 目录结构

```text
viorka-agent/
├── cmd/viorka-agent/    # CLI 入口
├── internal/app/        # 子命令解析、doctor、update-check 与退出码
├── internal/config/     # 本地 bootstrap 配置校验、网卡过滤与 TCP 探测校验
├── internal/connection/ # 注册、重注册、会话协调、WSS 管理循环与 Telemetry v3 调度/传输
├── internal/collector/  # 资产、CPU/内存/网络/磁盘/文件系统/公网 IP 与 TCP 探测采集
├── internal/executor/   # 白名单任务执行与本地任务 Journal（tasks.json / engine-tasks.json）
├── internal/runtime/    # 托管引擎下载、校验、渲染、预检、systemd/OpenRC 生命周期与回滚
│   ├── singbox/         # 预留子包（仅 doc.go，实现位于 internal/runtime）
│   ├── xray/            # 预留子包（仅 doc.go，实现位于 internal/runtime）
│   └── realm/           # 预留子包（仅 doc.go，实现位于 internal/runtime）
├── internal/supervisor/ # 预留包（仅 doc.go，引擎监督位于 internal/runtime，自更新监管位于 internal/updater）
├── internal/state/      # 状态目录锁、身份、遥测设置持久化与月/日流量账本
├── internal/network/    # 系统优先 + DNS over TCP 备用解析器
├── internal/updater/    # GitHub Release 检查、Ed25519 签名验证与独立监管进程自更新
├── internal/version/    # 唯一版本常量（Version）
├── protocol/v1/         # 与 Panel 同步的协议 Schema、生成模型、解码器、引擎清单与测试夹具
├── packaging/           # 安装、服务管理与发布说明
├── scripts/             # 本地校验、协议生成、回归测试、测试节点与交互式发布脚本
├── examples/            # 本地配置示例
├── install.sh           # POSIX sh 安装/服务/卸载入口脚本
├── install.ps1          # Windows PowerShell 安装/卸载入口脚本
└── docs/                # 架构、配置、注册、监控、引擎、安全与开发文档
```

## 文档索引

| 文档 | 内容 |
| --- | --- |
| [入门指南](docs/GETTING_STARTED.md) | CLI 命令与退出码、源码运行、安装摘要与服务器测试节点脚本 |
| [架构说明](docs/AGENT_ARCHITECTURE.md) | 组件边界、模块职责、能力协商、WSS 并发循环与本地状态布局 |
| [配置与本地状态](docs/CONFIGURATION.md) | `agent.json` 全部字段约束、备用 DNS、过滤规则、状态文件与 Origin 迁移 |
| [注册与身份生命周期](docs/REGISTRATION.md) | 单节点/批量注册、换钥重注册、共享短期会话、删旧建新与引擎恢复 |
| [节点监控与流量账本](docs/MONITORING.md) | Telemetry v3 采集分组、C/R/W 调度、HTTP/WSS 双出口、补传缓冲、月/日流量与 TCP 探测 |
| [托管代理引擎](docs/RUNTIMES.md) | `sing-box` / `Xray` / `Realm` 生命周期、配置渲染、分流与出口、预检、回滚与第三方隔离 |
| [安全与运行权限](docs/SECURITY.md) | 威胁模型、权限分层、白名单执行、文件安全、签名自更新与卸载边界 |
| [开发、测试与发布](docs/DEVELOPMENT.md) | 构建验证、协议生成同步、测试矩阵、CI 流程与交互式发布 |
| [安装与发布说明](packaging/README.md) | `install.sh` 全量参数、systemd/OpenRC/procd/DSM 模板、syslog 与自更新运维 |

配套控制平面仓库位于 `github.com/vioira/viorka`，协议权威 Schema 定义于 Panel 仓库的 `api/agent/v1/`。

## 许可证

尚未确定；正式对外公开发布前补充项目许可证。
