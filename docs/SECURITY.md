# 安全模型与运行权限

Agent 常运行于具备较高权限的 VPS/NAT 节点。所有来自 Panel 或网络的输入均视为不可信，任何涉及系统状态、服务、文件与二进制的操作必须经过身份验证、能力协商、严格结构校验与本地安全边界核验。

## 1. 威胁模型与控制措施

| 威胁 | 已实现的控制措施 |
| --- | --- |
| 伪造 Panel / 中间人攻击 | 强制 TLS 1.2+ 校验系统 CA（或显式 `ca_file`）与主机名，禁用 HTTP 重定向，Challenge 绑定精确 Origin、Node ID、Nonce 与 2 分钟有效期；禁止生产跳过证书校验 |
| 窃取或冒用节点身份 | 每节点独立 Ed25519 私钥，仅存本机 `0600` 文件；注册令牌仅经标准输入传入；短期会话凭证仅驻留内存；永久拒绝（401/403）直接阻断退出，不自动重新注册 |
| 任务重放与中断重复副作用 | 绑定 `(node_id, idempotency_key)` 持久化 `tasks.json` / `engine-tasks.json`；引擎任务先落盘执行意图与阶段检查点，异常中断后重投直接报 `engine_result_unknown` 拒绝重放 |
| 远程命令注入 / 任意 Shell | 无通用 Shell/SSH 任务；操作严格限定白名单类型；外部进程全部使用固定路径与定长 `argv` 调用 `exec.CommandContext` 并配置最小环境变量与超时 |
| 路径穿越与符号链接逃逸 | 状态目录与引擎目录固定或受白名单约束，拒绝符号链接；关键文件使用 `O_NOFOLLOW|O_NONBLOCK|O_CLOEXEC` + `fstat` 核验 `0600`、所有者 UID 与单硬链接；写盘采用临时文件 + `fsync` + 原子 `rename` + 目录 `fsync` |
| 误接管或破坏第三方服务 | Agent 服务安装/升级/卸载与托管引擎均严格校验专属服务模板标记、文件权限及无 systemd drop-in / OpenRC `conf.d` 覆盖；检测到第三方同类二进制/进程/服务时直接报 `engine_external` 拒绝 |
| 供应链与恶意二进制替换 | 引擎二进制仅从固定 `engine-releases.json` HTTPS 来源下载并校验 SHA-256、ELF 头与 `version`；Agent 自更新额外验证构建期嵌入的 Ed25519 公钥签名 `.sig` |
| 敏感凭据泄露 | 日志、诊断回执与错误消息自动脱敏，不输出注册令牌、Bearer Token、私钥、代理配置正文、下载签名 URL 或校验器原始输出 |

## 2. 运行权限边界

- **无托管引擎场景**：Agent 自身采集主机监控（Linux `/proc`、`/sys`）、执行 `node.inspect` / `traffic.calibrate` 和前台运行（`install.sh install --foreground`）均不要求 root 权限。
- **后台服务与托管引擎场景**：
  - 官方 `install.sh` 默认后台安装要求 root、`HOME=/root` 及受支持的 systemd/OpenRC，拒绝安装路径包含符号链接或可由非 root 写入。
  - 托管代理引擎（`engine.manage.v8`）与签名自更新（`agent.update.v1`）均要求 Linux `amd64`/`arm64` + root + 官方未篡改的 systemd/OpenRC 服务。
  - 托管引擎的 systemd unit 启用 `NoNewPrivileges=true`、`UMask=0077`，OpenRC 脚本启用 `umask=0077`，并将业务 stdout/stderr 导向 `/dev/null`。

## 3. 签名自更新安全（`agent.update.v1`）

Panel 触发的托管自更新仅在同时满足以下前提时宣告并执行：

1. 运行在 Linux `amd64`/`arm64` 且 `euid == 0`，安装目录固定为 `/root/.viorka-agent`。
2. 二进制在正式 Release 构建时通过 `-ldflags` 嵌入了 Ed25519 更新公钥（`internal/updater.releasePublicKey`）。
3. 由父进程 `/root/.viorka-agent/viorka-agent-supervisor`（`VIORKA_SUPERVISED=1`）监管启动，且系统服务文件 SHA-256 与 `.agent-service-sha256` 一致（无 systemd drop-in 或 OpenRC `conf.d`）。

更新流程：

- 仅接受严格大于当前版本的正式 SemVer（`vX.Y.Z`，拒绝预发布标签）与 64 位十六进制 SHA-256。
- 从官方 GitHub Release 下载 64 字节 `.sig` 文件，验证 Ed25519 签名覆盖 `<version>\n<asset>\n<sha256>\n`。
- 下载二进制（上限 128 MiB）核验 SHA-256、执行 `version` 与 `config-check` 通过后，由 `viorka-agent-supervisor` 备份 `viorka-agent.previous`、写入 `phase: "trial"` 至 `.agent-update.json` 并切换二进制。
- 新进程须在 25 秒内就绪并在 `.agent-ready` 上持续稳定运行 **3 秒**，否则自动回滚旧二进制并再次验证；若宿主机在试运行期间异常重启，监管进程启动时会立即执行恢复回滚。

## 4. 安全卸载边界

`sh install.sh uninstall`（前台安装追加 `--foreground`）严格遵循以下边界：

- 仅处理与安装器模板字节匹配且权限安全的 `viorka-agent` 系统服务；拒绝接管自定义服务或存在覆盖配置的服务。
- 停止并禁用 Agent 服务（OpenRC 逐 runlevel 清理）后，通过 `/proc/[0-9]*/exe` 核对无本路径残留进程，再删除服务文件、Agent 二进制与自更新元数据。
- **默认保留** `agent.json`、`state/` 目录（含身份、设置、流量账本与任务日志）、所有托管或第三方代理引擎进程与配置、云商 NAT 端口映射及 Panel 侧节点记录；不提供隐式清库选项。
