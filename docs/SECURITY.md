# 安全模型与运行权限

Agent 常运行于具备较高权限的 VPS/NAT 节点。所有来自 Panel 或网络的输入均视为不可信，任何涉及系统状态、服务、文件与二进制的操作必须经过身份验证、能力协商、严格结构校验与本地安全边界核验。

## 1. 威胁模型与控制措施

| 威胁 | 已实现的控制措施 |
| --- | --- |
| 伪造 Panel / 中间人攻击 | 强制 TLS 1.2+ 校验系统 CA（或显式 `ca_file`）与主机名，禁用 HTTP 重定向，Challenge 绑定精确 Origin、Node ID、Nonce 与 2 分钟有效期；禁止生产跳过证书校验 |
| 窃取或冒用节点身份 | 每节点独立 Ed25519 私钥，仅存本机私有文件（Unix `0600` 或 Windows 私有 DACL）；注册令牌仅经标准输入传入；短期会话凭证仅驻留内存；永久拒绝（401/403）直接阻断退出，不自动重新注册 |
| 任务重放与中断重复副作用 | 绑定 `(node_id, idempotency_key)` 持久化 `tasks.json` / `engine-tasks.json`。有副作用的引擎任务先落盘执行意图，再记录阶段检查点。异常中断后重投返回 `engine_result_unknown` |
| 远程命令注入 / 任意 Shell | 无通用 Shell/SSH 任务；操作严格限定白名单类型；外部进程全部使用固定路径与定长 `argv` 调用 `exec.CommandContext` 并配置最小环境变量与超时 |
| 路径穿越与符号链接逃逸 | 本地 `state_dir` 的末级目录及常规引擎操作使用的托管目录拒绝符号链接。`node-telemetry-settings.json`、`node-telemetry-settings-concurrency.json` 与 `traffic.dat` 使用 `O_RDONLY\|O_NOFOLLOW\|O_NONBLOCK\|O_CLOEXEC` 打开，并用 `fstat` 核验普通文件、精确 `0600`、所有者 UID 和单硬链接。Unix 的身份、任务 Journal 和锁文件同样按文件描述符检查，使用 `flock` 排他锁、临时文件、`fsync`、原子 `rename` 和目录 `fsync`。Windows 在创建目录与敏感文件时指定私有 DACL，拒绝重解析点、多硬链接、非受信所有者和额外授权，使用 `LockFileEx` 排他锁及 `MoveFileEx` 写穿替换 |
| 误接管或破坏第三方服务 | Agent 安装器按模板、归属和权限核验自己的 `viorka-agent` 服务，拒绝 systemd drop-in 或 OpenRC `conf.d` 覆盖。托管引擎常规操作检查已有的 `engine_id` 与已读到的服务标记，安装前额外扫描常见第三方实例。注册快照和 `engine.recover` 校验完整服务模板，systemd 上另查 `FragmentPath` 与 `DropInPaths`。见 [引擎服务归属检查](RUNTIMES.md#第三方服务隔离) |
| 供应链与恶意二进制替换 | 引擎二进制仅从固定 `engine-releases.json` HTTPS 来源下载并校验 SHA-256、ELF 头与 `version`；Agent 自更新额外验证构建期嵌入的 Ed25519 公钥签名 `.sig` |
| 节点请求头泄露 | 全局 User-Agent 仅作请求过滤，不能替代签名与短期会话。限制状态目录、安装命令、WAF 规则与代理访问日志的读取权限。回执仅发送修订与结果，禁止回显 UA。 |
| 敏感凭据泄露 | 注册与会话错误只显示本地认可的错误码和固定说明，未知错误码按 HTTP 状态归类。日志、诊断回执与错误消息自动脱敏，不输出注册令牌、Bearer Token、私钥、代理配置正文、下载签名 URL 或校验器原始输出 |

## 2. 运行权限边界

- **无托管引擎场景**：Agent 自身采集主机监控（Linux `/proc`、`/sys`）、执行 `node.inspect` / `traffic.calibrate` 和前台运行（`install.sh install --foreground`）均不要求 root 权限。
- **后台服务与托管引擎场景**：
  - 官方 `install.sh` 默认后台安装要求 root、`HOME=/root` 及受支持的后台模式（systemd、OpenRC、仅探针的 procd 或 DSM、无 init 容器），拒绝安装路径包含符号链接或可由非 root 写入。
  - ARM32、MIPS 与 DSM 只允许纯探针配置，不启用引擎或远程更新。DSM 启停脚本逐字校验模板，停止时核对程序路径、参数和进程持有的私有 FIFO，通过管道请求正常退出。
  - 托管代理引擎（`engine.manage.v9`）要求 Linux `amd64`/`arm64`、root、未启用 `probe_only` 和受支持的引擎管理环境（systemd、OpenRC 或无 init 容器）。容器直接启动模式使用私有文件锁核实活进程，并通过 pidfd 发送停止信号。签名自更新（`agent.update.v1`）独立协商，procd 节点始终保持纯探针模式。
  - 托管引擎的 systemd unit 启用 `NoNewPrivileges=true`、`UMask=0077`，OpenRC 脚本启用 `umask=0077`，并将业务 stdout/stderr 导向 `/dev/null`。

## 3. 签名自更新安全（`agent.update.v1`）

Panel 触发的托管自更新仅在同时满足以下前提时宣告并执行：

1. 运行在 Linux `amd64`/`arm64` 且 `euid == 0`，安装目录固定为 `/root/.viorka-agent`。
2. 二进制在正式 Release 构建时通过 `-ldflags` 嵌入了 Ed25519 更新公钥（`internal/updater.releasePublicKey`）。
3. 由官方服务入口启动。各模式均检查服务文件 SHA-256 与 `.agent-service-sha256` 一致。使用 init 的按需模式通过 `exec` 把同一 PID 交给 Agent，Agent 核对自身路径、服务管理器父进程及继承的监管锁文件描述符。试运行及旧安装继续核对独立监管进程的路径。拒绝 systemd drop-in 或 OpenRC `conf.d`。
4. 使用 procd 时，PID 1 必须是 procd，`ubus` 必须返回唯一运行中的 `viorka-agent` 实例，登记的 PID 及监管程序启动参数须与本次服务匹配。交接前再次检查服务和监管程序。前台进程、旧版直启模板和 DSM 不宣告此能力。
5. 无 init 容器使用专用的 `.container-service` 模板。监管程序必须在独立会话中持有 `.container-process` 的 POSIX 写锁，启用 `NoNewPrivs`。Agent 核实父进程、会话、持锁 PID、可执行文件与完整参数。跨 PRoot 会话看到临时加载器时还需核对跟踪进程、设备号和可执行映射的 inode。工作进程通过 pidfd 通知监管程序读取落盘任务，信号不携带命令或更新目标。监管程序在下载前和激活前复核服务归属。

更新流程：

- 仅接受严格大于当前版本的正式 SemVer（`vX.Y.Z`，拒绝预发布标签）与 64 位十六进制 SHA-256。
- 从官方 GitHub Release 下载 64 字节 `.sig` 文件，验证 Ed25519 签名覆盖 `<version>\n<asset>\n<sha256>\n`。
- 下载二进制（上限 128 MiB）核验 SHA-256、执行 `version`、`update-supervisor --supported` 与 `config-check` 通过后，由 `viorka-agent-supervisor` 备份 `viorka-agent.previous`、写入 `phase: "trial"` 至 `.agent-update.json` 并切换二进制。
- procd 额外要求候选程序通过 `config-check --require-probe-only`。无 init 容器用 `update-supervisor --container` 校验候选程序支持容器监管。两种环境均按安装目录可用空间限制下载，至少预留 1 MiB 给状态文件。文件系统不支持硬链接时先确认足够保存和恢复副本，再复制、同步并原子替换。空间不足时不切换主程序。
- 开始激活和旧进程退出后分别核对截止时间。窗口结束时若尚未切换程序，保留原二进制并记录超时。恢复只接受常规、所有者可执行且组和其他用户不可写的备份。
- 新进程须在 25 秒内就绪并在 `.agent-ready` 上持续稳定运行 **3 秒**，否则自动回滚旧二进制并再次验证。若宿主机在试运行或恢复期间异常重启，监管程序启动后优先恢复旧版。procd 由独立监管程序检查配置并等待开机校时，损坏的候选主程序不会阻断恢复，校时等待也不占用试运行时间。
- 试运行与恢复进程在报告本地就绪后等待对应任务进入 `healthy` 或 `update_rolled_back`。等待期间若回执丢失、任务被替换或结果不匹配，进程退出，避免提前接收管理任务。
- Agent 将任务 ID、幂等键摘要、节点、目标、尝试次数、截止时间和下载方式一起核对。旧监管程序可能丢弃新增字段，独立的 `.agent-update-history.json` 保留绑定关系及被后续任务替换的回执。最多保留 128 条，满时先淘汰已过期记录。未记录幂等键的旧回执按原字段核对，首次匹配重投后绑定幂等键。查不到运行中任务的主回执时拒绝重新安装。
- 补报更新结果时，Agent 核对当前运行版本。若试运行成功后管理员已切换到其他版本，Agent 保留原安装记录，向 Panel 返回带原目标的 `update_failed`。协商了更新诊断时，回执同时注明 `check_version` 和 `version`。

## 4. 安全卸载边界

Panel 通用卸载命令在本机运行 `sh install.sh uninstall --agent-only` 或 `.\install.ps1 uninstall`，不需要令牌，不询问是否删除数据或卸载引擎。它保留本地配置、身份、账本和已有代理服务。

手动运行 Linux 的 `sh install.sh uninstall`（前台安装追加 `--foreground`）遵循以下边界。

- 仅处理与安装器模板字节匹配且权限安全的 `viorka-agent` 系统服务；拒绝接管自定义服务或存在覆盖配置的服务。
- 停止并禁用 Agent 服务（OpenRC 逐 runlevel 清理，procd 核对 ubus 实例命令和开机链接）后，通过 `/proc/[0-9]*/exe` 核对无本路径残留进程，再删除服务文件、Agent 二进制与自更新元数据。
- 默认保留 `agent.json`、`state/` 目录（含身份、设置、流量账本与任务日志）及代理引擎。终端中可选择是否保留配置。仅在支持托管引擎且已核实配置允许管理引擎的主机上，才可交互选择引擎或使用 `--full` 卸载有托管记录的引擎。纯探针或配置已删除时，`--full` 仅清理 Agent 自身的程序、服务和默认配置与状态，重复执行也不会删除引擎。
- 引擎卸载先锁定 Agent 状态，再核对托管记录和服务模板。第三方代理、云商 NAT 端口映射和 Panel 节点记录仍由各自的管理入口处理。
