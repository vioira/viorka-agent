# AGENTS.md — Viorka Agent 独立仓库协作规范

本文件约束 `viorka-agent` 仓库的开发、测试与交付。当前能力以真实源码、调用链和测试为准；占位包、接口定义或设计目标都不能代表功能已交付。

## 0. 工作原则与优先级

- **用户需求与真实状态优先**：动工前检查 `git status`、暂存及未暂存改动、`go.mod`、相关源码与测试，保留用户已有工作，不擅自重置工作区。
- **安全优先**：Agent 常运行于具备 root 权限的 VPS/NAT 节点。所有远端消息与网络输入均不可信；涉及服务、配置、权限、端口、二进制与系统文件的操作，必须经过身份认证、能力协商、类型化参数校验、前置验证与可追踪回执。
- **最小可交付**：按任务范围精准修改，不为假设需求预建空包、泛化抽象或无关重构。禁止以空实现返回 `nil`、吞错或伪造成功掩盖未支持或失败操作。
- **保护节点现状**：默认不停止已有代理进程、不删除第三方配置或身份；卸载 Agent 不附带删除用户数据或代理服务。不可逆操作、真实节点变更、密钥切换及发布动作须遵守明确授权。
- **如实验证交付**：交付时说明实际修改、协议影响、执行的命令、测试结果、未覆盖平台与剩余风险。代码存在、本地测试通过、跨架构编译、CI 夹具通过、实机验收与正式发布是不同状态。

### 按任务查阅资料

| 任务 | 优先阅读 |
| --- | --- |
| CLI、入口与测试节点 | `docs/GETTING_STARTED.md`、`internal/app/`、`scripts/run-test-node.sh` |
| 架构边界与模块职责 | `docs/AGENT_ARCHITECTURE.md`、`internal/connection/`、`internal/executor/` |
| 本地配置、DNS 与状态文件 | `docs/CONFIGURATION.md`、`internal/config/`、`internal/network/`、`internal/state/` |
| 注册、重注册与会话认证 | `docs/REGISTRATION.md`、`internal/connection/{register,reregister,session,origin}.go` |
| Telemetry v3、流量账本与探测 | `docs/MONITORING.md`、`internal/collector/`、`internal/connection/telemetry_*.go`、`internal/state/traffic*.go` |
| 托管引擎、渲染、回滚与恢复 | `docs/RUNTIMES.md`、`internal/runtime/`、`protocol/v1/engine*.go` |
| 安全边界与签名自更新 | `docs/SECURITY.md`、`internal/updater/`、`packaging/README.md` |
| 安装器、构建、校验与发布 | `docs/DEVELOPMENT.md`、`packaging/README.md`、`install.sh`、`scripts/validate.sh`、`scripts/release.py` |
| 公共 wire 协议与引擎清单 | **以 Panel 仓库 `viorka/api/agent/v1/` 为权威源**；本地 `protocol/v1/` 为同步与生成产物 |

## 1. 当前实现与代码定位

### 技术栈与模块

- Go 版本以 `go.mod` 为准（当前 `go 1.26.0`），标准库优先，唯一第三方依赖为 `github.com/coder/websocket`。
- 目标平台为 `linux/amd64` 与 `linux/arm64`，发布产物采用 `CGO_ENABLED=0` 静态构建；版本号唯一定义于 `internal/version/version.go` 的 `Version` 常量。

| 路径 | 当前真实职责 |
| --- | --- |
| `cmd/viorka-agent`、`internal/app` | CLI 入口、`version`、`doctor`、`config-check`、`register`、`run`、`update-check`、`update-supervisor` 与退出码（含 HTTP 401 返回 `77`） |
| `internal/config` | `agent.json` 严格 JSON 解码（拒绝未知字段与尾随内容）、`network_filter`、`tcp_probe`、`dns_fallback_servers`、`telemetry_buffer_bytes` 校验 |
| `internal/network` | 系统 DNS 优先、仅在 `net.DNSError` 时按序回退 DNS over TCP（不要求 UDP）的解析与拨号封装 |
| `internal/state` | `0700` 状态目录校验、`agent.lock` 排他 `flock`、`identity.json`、`node-telemetry-settings.json` 与 `traffic.dat` 月/日流量及校准账本 |
| `internal/connection` | 单节点/批量注册、显式换钥重注册、进程级 `sessionCoordinator`、`panel.origin.v1` 迁移、管理 WSS 单 writer 循环、退避重连及完整 Telemetry v3 调度/双出口/补传/熔断状态机 |
| `internal/collector` | OS/公网 IP 资产、Linux CPU 核数、fast/full/public_ip/uptime 采集、去重本地文件系统容量、底层整盘 I/O 汇总、`doctor` 诊断与 TCP 线路探测 |
| `internal/executor` | `node.inspect`、`traffic.calibrate`、`engine.*` 校验与本地任务 Journal（`tasks.json`、`engine-tasks.json`） |
| `internal/runtime` | `Managed` 托管引擎运行时：固定清单流式下载、SHA-256/ELF/版本校验、Alpine 3.21 `gcompat` 修复、`sing-box`/`Xray`/`Realm` 渲染与校验、预检、systemd/OpenRC 生命周期、健康检查、回滚、只读恢复与 Realm 线路探测 |
| `internal/updater` | GitHub Release 只读检查（`update-check`）、Ed25519 签名验证、独立监管进程 `viorka-agent-supervisor` 切换与 3 秒试运行回滚 |
| `protocol/v1` | 与 Panel `api/agent/v1` 同步的 `envelope.schema.json`、`engine-releases.json`、生成模型 `models.gen.go`、严格编解码器与语义校验 |
| `install.sh`、`packaging/`、`scripts/` | POSIX sh 安装/服务/卸载入口、安装运维文档、协议生成、离线/Linux 回归测试、测试节点脚本与交互式发布脚本 |

### 占位目录、已知未实现与代码注意点

- `internal/supervisor/doc.go` 与 `internal/runtime/{singbox,xray,realm}/doc.go` **当前仅为占位包**，无可执行代码；`internal/runtime/engine.go` 的 `Engine` 接口当前无实现体，实际逻辑分别在 `internal/runtime/*.go` 与 `internal/updater/` 中。不要将其描述为已拆分落地，也不要无故搬动现有代码只为匹配空目录。
- 当前不支持：引擎业务流量统计采集（`Engine.Stats` 未实现）、被动持续发现第三方代理实例、同引擎多实例托管、非 root/foreground 引擎监管、在线查看代理业务日志、同引擎多版本切换，以及跨引擎并行任务队列（引擎任务与 `agent.update` 共用节点级单并发 `engineBusy`）。
- 非 Linux 平台主机监控返回 `unsupported_platform`，不伪造零值；托管引擎（`engine.manage.v8`）与签名自更新（`agent.update.v1`）均仅支持 Linux `amd64`/`arm64` + root + 官方 systemd/OpenRC。
- `protocol/v1/testdata/` 中部分历史夹具落后于 Panel `api/agent/v1/examples/`；修改协议示例时应同步双仓夹具并核对 `contract_test.go`。

## 2. 仓库边界与代码组织

- 本仓库是独立节点执行平面，与 Panel 仓库（`github.com/vioira/viorka`）独立版本、独立 CI、独立 Release；不在 Agent 中实现 Panel 用户体系、RBAC、订阅 API 或跨节点编排。
- Agent **只主动出站**连接 Panel，不默认开放管理入站 HTTP/WSS 端口，不依赖公网 IP、Docker、TUN 或 UDP/QUIC。
- 代理业务流量由 `sing-box`、`Xray`、`Realm` 承担，Agent 不作为代理转发内核。管理断线、Panel 重启、Agent 停止或卸载时，**已运行的代理进程必须继续运行**。
- 按职责拆文件，不按行数机械拆分；优先在既有 package 内组织代码，不新建全局 `utils`/`common`/`manager` 包。领域、协议与执行器逻辑不耦合 CLI 参数解析或具体日志输出。

## 3. Go、并发、生命周期与资源预算

- 遵循 `go.mod` 与 `gofmt`；错误用 `%w` 包装并以 `errors.Is`/`errors.As` 分类，不靠错误字符串判断业务类别，不吞错，不用 `panic` 处理可恢复的系统/网络/权限失败。
- 所有阻塞 I/O、网络请求、外部进程与落盘流程传递 `context.Context` 并设明确有界 deadline；禁止泄漏难以回收的裸 goroutine、连接或文件描述符。
- 管理 WSS 维持单 reader goroutine（64 KiB 帧上限、入队缓冲 8 条、入站限速 120 条/分钟）与主循环单 writer（5 秒写超时）；控制回执与心跳优先于监控指标帧，不得用监控流量挤占任务确认或结果。
- 临时断线采用有界指数退避（1s → 30s）叠加 `[0, delay/2)` 随机抖动，健康持续 1 分钟后重置；认证永久拒绝（401/403）与 TLS 证书校验失败必须立即停止并退出，禁止通过静默重新注册绕过吊销。
- 保持有界资源预算：Telemetry 未确认补传缓冲受本地 `telemetry_buffer_bytes` 约束（默认 512 KiB / 512 条，可选 1 MiB / 1024 条，单批编码 56 KiB），远程设置不可提高本地预算；大文件下载（引擎包/自更新包，上限 128 MiB）须流式写入目标私有目录，避免占用 `/tmp`（tmpfs）内存。
- 优雅退出：收到 `SIGINT`/`SIGTERM` 时先向在线 WSS 发送关闭码 `4001`，停止接受新任务，在有界超时（10 秒）内收敛采集器并执行 `traffic.dat` 最终保存（5 秒）；退出不得停止任何托管或第三方代理进程。

## 4. 身份、连接与协议

- 注册令牌（64 字符）仅经 `--token-stdin` 传递；私钥（Ed25519）仅存本机 `0600` 的 `identity.json`（换钥待定密钥存于 `reenrollment.json`），绝不写入 CLI 参数、URL query、日志或崩溃输出。
- 正式会话经 `sessionCoordinator` 串行执行 Challenge-Response（验证精确 Origin、Node ID、Nonce 与 2 分钟有效期），在进程内供管理 WSS 与 Telemetry HTTP POST 共享，到期前 30 秒统一刷新并通过 `generation` 隔离迟到响应。
- 强制 TLS 1.2+ 与系统 CA（或显式 `ca_file`）+ 主机名校验，禁止 HTTP 重定向，禁止在生产提供或启用跳过证书校验选项。
- 保留 `panel.origin.v1` 安全迁移语义：仅在目标新 Origin 通过 TLS 与 Challenge 验证且握手返回 `origin_migration: true` 后，才将 `active_origin` 原子写入 `identity.json`。
- **协议以 Panel 仓库 `viorka/api/agent/v1` 为唯一权威源**：变更须先在 Panel 侧更新 Schema 与版本/能力定义，再同步到本仓库 `protocol/v1/`，执行 `python3 scripts/generate_protocol.py --schema protocol/v1/envelope.schema.json --output protocol/v1/models.gen.go` 并用 `--check` 确认无漂移；**禁止手改 `models.gen.go`**。
- **结构合法不等于授权执行**：除严格解码（拒未知字段、尾随内容、深度超限 16 层、Telemetry 重复键）外，执行前必须校验会话归属、节点 ID、已协商能力、资源归属、摘要、期限与运行权限。

## 5. 类型化任务与幂等执行

- **严禁通用 Shell/SSH**：不接受命令字符串、脚本、任意 URL 或任意文件路径作为任务输入；外部命令仅以固定路径和逐项验证的 `argv` 调用 `exec.CommandContext`，配置最小环境变量白名单与超时。
- 当前合法远程任务类型限定为：`node.inspect`、`traffic.calibrate`、`engine.{install,upgrade,start,stop,uninstall,apply,inspect,recover}` 及 `agent.update`。未知操作或未协商能力必须明确拒绝。
- 幂等与 Journal：
  - `tasks.json`（节点任务）与 `engine-tasks.json`（引擎任务，上限各 1000 条，截止后 24 小时可清理）必须在执行副作用前记录意图与幂等键。
  - `engine.recover` 为只读核对，不写入 `engine-tasks.json` 以避免凭据残留。
  - 同幂等键重投须核对任务 ID、资源、操作、摘要与期限，冲突报错；终态重投直接返回已保存结果并更新 `attempt`；引擎任务若本地仍为 `running`（上次异常中断），**禁止自动重放有副作用操作**，必须返回 `engine_result_unknown`（`interrupted: true`）与最后阶段诊断。
- **ACK 不等于成功**：`task.ack` 仅代表任务已被接收；执行成功必须以真实配置校验、服务状态和健康检查通过为准。

## 6. 托管引擎、配置落盘与本地文件安全

- 引擎能力仅在 Linux `amd64`/`arm64` + root + systemd/OpenRC 下宣告；二进制仅从 `protocol/v1/engine-releases.json` 固定 HTTPS 来源下载，限制重定向域名白名单，核验 SHA-256、ELF 魔数与 `version` 可执行性。
- Alpine 3.21 缺失 glibc 加载器时仅允许按固定仓库与固定版本（`gcompat=1.1.0-r4`）带 APK 签名校验修复，且只读检查不安装任何系统包；不得放宽为任意包名或第三方源。
- 托管配置由结构化 `EngineCommand` 渲染，存于 `/var/lib/viorka-engines/<name>`（`0700` 目录、`0600` 文件）；`sing-box` 使用受控相对符号链接 `conf.d -> .conf-*` 原子切换整组配置。校验器原始 stdout/stderr 不得输出到日志或远端诊断。
- 变更前执行端口、自循环与目标可达性预检；变更失败在 30 秒无取消窗口内回滚旧配置/二进制并恢复原启停状态；仅健康检查通过后更新 `state.json` 的 Observed Revision；回滚失败明确报告 `engine_rollback_failed`（`degraded`）。
- 第三方隔离：检测到非 Viorka 标记的同类二进制、进程或系统服务时返回 `engine_external` 拒绝操作，绝不停止或自动接管第三方服务。
- 状态目录与敏感文件安全：
  - `state_dir` 必须 `0700` 且非符号链接，经 `agent.lock` 排他加锁。
  - 关键状态文件写入统一采用同目录临时文件（`0600`）→ `fsync` → 原子 `rename` → 目录 `fsync`。
  - `node-telemetry-settings.json` 与 `traffic.dat` 读取必须保持 `O_NOFOLLOW|O_NONBLOCK|O_CLOEXEC` + `fstat`（验证普通文件、`0600`、所有者 UID 与 `Nlink == 1`）；损坏或被外部替换的 `traffic.dat` 须保留现场并降级，禁止自动覆盖清零。

## 7. 监控采集、流量账本与 NAT 适配

- 监控仅维护 Telemetry v3，不恢复已移除的旧 v1/v2 协议或回退字段（如 `metrics_seconds`）。无实时订阅走认证 HTTP POST，有效 90 秒单调时钟租约走管理 WSS，双方共享重试/退避/熔断状态机。
- 采集与传输严格分离：管理 WSS 断线不停止本地采样与月/日流量累计；不因高负载无界堆积缓存，不以补零伪造缺失或不支持指标。
- `tcp_probe` 须校验目标与解析出的全部 IP 均为公网地址（拒绝私网与保留段），不发送业务或 TLS 载荷；`dns_fallback_servers` 仅在系统解析发生 `net.DNSError` 时走 DNS over TCP，不影响 TLS 主机名校验。
- 公网 NAT 端口映射默认只读，不假定节点 root 权限可修改云商映射；不强制 UDP/QUIC。

## 8. 安装器、签名自更新与卸载边界

- `install.sh` 须保持 POSIX `sh` 兼容与 `umask 077`；后台模式校验 root、`HOME=/root`、路径安全及精确匹配安装器模板的 systemd/OpenRC 服务（拒绝 drop-in 或自定义服务）。
- `update-check` 为只读操作，仅读取官方 GitHub Releases，仅在显式传 `--config` 时读取备用 DNS，不发送 Panel 凭证。
- 面板托管自更新（`agent.update.v1`）须维持四重硬约束：签名 Release 构建、固定 `/root/.viorka-agent` 路径、`viorka-agent-supervisor` 独立父进程监管、以及 `.agent-service-sha256` 模板完整匹配。仅接受严格更新的正式 SemVer（拒绝预发布），下载校验 Ed25519 `.sig` + SHA-256 + `version` + `config-check`，切流后持续 3 秒就绪方算成功，失败或重启中断须由监管进程自动回滚。
- `install.sh uninstall` 只移除归属匹配的 Agent 服务与二进制/更新元数据，**必须保留 `agent.json`、`state/` 及所有代理服务与配置**。

## 9. 验证、测试与发布

### 按改动范围选择验证

| 改动范围 | 必要验证与重点 |
| --- | --- |
| 常规 Go 代码 / CLI / 配置 | 修改文件 `gofmt`；执行 `./scripts/validate.sh`（覆盖格式、脚本回归、全量 `go test`、Linux 双架构 `go test -c`、`go vet`、协议生成检查、构建与示例 JSON 检查） |
| 并发 / 连接 / Telemetry / 状态机 | 上述加 `go test -race ./...`；覆盖重连、会话轮换、迟到响应隔离、背压淘汰、重试熔断与优雅关闭 |
| Executor / Runtime / 回滚 | `go test -race ./internal/executor ./internal/runtime`；覆盖幂等重投、中断 `unknown`、端口冲突、预检失败、回滚成功/失败、第三方服务拒绝与权限边界；涉及 `sing-box` 渲染且本机有二进制时另跑 `VIORKA_TEST_SINGBOX=... go test ./internal/runtime -run TestSingboxNative -v` |
| 协议模型 / 引擎清单 | `python3 scripts/generate_protocol.py --schema protocol/v1/envelope.schema.json --check`、`go test -race ./protocol/v1`；核对与 Panel `viorka/api/agent/v1` 一致性（可用 Panel `scripts/sync_engine_protocol.py --check`） |
| 安装器 / 服务模板 / 发布脚本 | `sh -n install.sh` 及 `python3 scripts/test_{install,services,uninstall,release}.py`；涉及真实 systemd/OpenRC 服务或更新回滚时核对 `.github/workflows/service-tests.yml`（禁止在生产主机直接执行 `test_services_linux.sh` / `test_update_recovery_linux.sh`） |
| 跨平台构建 | `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o /tmp/viorka-agent-linux-amd64 ./cmd/viorka-agent` 与 `arm64` 同等命令 |
| 纯文档 | 检查 Markdown 结构、相对路径/锚点、命令与源码一致性，并运行 `git diff --check` |

- 跨仓库真实进程联调（涉及认证、Telemetry v3 或任务链路时）需在构建本仓库二进制后，于相邻 Panel 仓库设置 `VIORKA_TEST_AGENT_BINARY` 运行对应集成测试；未运行须如实说明。
- 新增测试应验证可观察行为与安全不变量，避免只断言 mock 调用的空测试。
- 发布使用 `make release`（`scripts/release.py`），仅在明确授权发布时执行；普通开发任务不得擅自提交发布版本、打标签或推送远端。
- 汇报验证结果时明确区分：本机单元测试、交叉编译通过、CI 夹具容器测试通过、以及真实 Debian/Ubuntu/Alpine/NAT 节点实机验收。

## 10. 提交与完成检查

仅在明确要求提交时使用 Conventional Commits：

```text
<type>[optional scope]: <description>

[optional body]

[optional footer(s)]
```

交付前检查：

- [ ] 改动严格限定在任务范围内，保留用户已有改动；已检查 `git status` 与 `git diff --check`。
- [ ] 无任意远程 Shell、未验证路径/二进制、TLS 绕过或覆盖第三方服务的风险。
- [ ] 断线、停止或卸载 Agent 不影响已运行的代理进程；重连与任务恢复保持幂等与真实状态。
- [ ] 权限边界、文件原子落盘、资源/队列上限、错误分类与日志脱敏符合规范。
- [ ] 协议、生成文件、配置示例、文档与测试同步一致，无手改 `protocol/v1/models.gen.go`。
- [ ] 如实报告实际执行的验证命令、结果、未覆盖平台及剩余风险。
