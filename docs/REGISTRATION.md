# 节点注册与身份生命周期

Agent 使用每节点独立的 Ed25519 密钥对与短期 Challenge-Response 会话向 Panel 认证。私钥仅保存在节点本地 `0600` 文件中，绝不上传至 Panel 或写入日志。

## 注册模式

注册时**必须通过 `--token-stdin` 从标准输入提供 64 字符令牌**，禁止在 CLI 参数、URL query 或日志中暴露令牌。`register` 与原生探针安装命令 `probe-install` 最多等待读取令牌 30 秒，收到 `SIGINT` 或 `SIGTERM` 时取消等待。单次注册 HTTP 请求另有 30 秒超时。

### 面板强制校验 User-Agent 时

优先使用新版 Panel 生成的安装命令。普通 64 位十六进制注册令牌继续有效。强制模式下命令用标准输入传入一行 `<64 位令牌>.<UA 的 ASCII 字节小写十六进制编码>`，单节点、批量和显式重新注册共用此格式。只把原始令牌放入注册请求体，解码后的 UA 只作为 Panel 请求头。编码可逆，整条命令、脚本历史和剪贴板都应当作敏感信息处理。手动部署也可在首次连接前使用 [本地启动配置](CONFIGURATION.md#全局节点-user-agent) 指定 UA 并继续使用普通令牌。

旧 Panel 不下发该能力。存量节点先升级 Agent，在面板观察模式下完成一次 WSS 同步并确认回连，再开启强制模式。收到 HTTP 412 时核对 UA 策略。离线期间旧值已停用时，应先调整 Cloudflare 规则并切回观察模式，让节点重新连接和同步，无须删除身份。代理返回 403 后若 Agent 已停止，请修正规则再启动。

### 单节点与批量自动注册

```bash
# 单节点首次注册（绑定 Panel 预建节点）
printf '%s\n' '<64位令牌>' | viorka-agent register --config /root/.viorka-agent/agent.json --token-stdin

# 批量自动注册（可选 --name 指定 Panel 显示名，最多 128 UTF-8 字节）
viorka-agent register --config /root/.viorka-agent/agent.json --token-stdin --name hk-01 \
  < /run/secrets/viorka-registration-token
```

执行流程：

1. `register` 读完令牌后才打开并锁定 `state_dir`，然后核对当前的 `identity.json`。若已有非空 `node_id`，直接拒绝并保留现有身份。
2. 若缺少 `identity.json`，先检查目录。除 `agent.lock` 外还有其他内容时，Agent 保留原文件并停止注册，不生成密钥，也不联系 Panel。目录检查通过后，Agent 生成 Ed25519 密钥对并在请求前写入 `identity.json`（此时 `node_id` 为空）。
3. 收集宿主机 `hostname` 以及 `/var/lib/viorka-engines` 中通过完整性核验的 Viorka 托管引擎快照（见「托管引擎复用与已发布入口备份」）。
4. 向 `POST <panel_url>/api/v1/agents/register` 提交 `token`、`public_key`（Base64）、`protocol_version: "1.0"`、可选 `name`、`hostname` 与可选 `engines`。Panel 自动识别单节点令牌或批量令牌。
5. 校验响应的 `node_id` 与 `protocol_version == "1.0"` 后，原子写入最终 `identity.json`。

### 首次注册失败后的恢复

由于私钥在请求前已落盘，若网络中断或遇到 HTTP 502 等故障，可能留下 `node_id` 为空的 `identity.json`：

- 在原令牌有效期内重试 `register`（或重跑安装器），Agent 会复用已保存的同一私钥，Panel 识别同一公钥后不会重复创建节点或扣减批量配额。
- 若后台服务因旧配置反复报 `enrollment incomplete`，先停止 `viorka-agent` 服务以释放 `agent.lock`（不影响代理进程），再使用有效令牌执行 `register --token-stdin`，成功后启动服务。
- 若原令牌已过期或被消费，应先在 Panel 核对节点是否已创建，再决定使用换钥重注册或新建节点，不要直接删除状态目录盲目重试。

## 显式换钥重新注册（保留节点历史）

当管理员在 Panel 重置离线或禁用节点身份时，Panel 保留原 `node_id` 并签发新的 64 字符重置令牌。换钥必须由人工显式触发，Agent 不会因网络错误或吊销自动重新注册：

```bash
# 安装器方式（保留原配置，自动停启自管服务）
printf '%s\n' '<重置令牌>' | sh install.sh install --url='https://panel.example.com' --reenroll-node='<node_id>' --token-stdin

# CLI 方式（需先停止占锁的 Agent 进程）
printf '%s\n' '<重置令牌>' | viorka-agent register \
  --config /root/.viorka-agent/agent.json \
  --replace-node '<node_id>' \
  --token-stdin
```

若重置同时切换了 Panel 地址，可追加 `--panel-origin https://new-panel.example.com`。

CLI 换钥成功后，按原运行方式启动 Agent。OpenRC 使用 `rc-service viorka-agent start`，systemd 使用 `systemctl start viorka-agent.service`，前台模式重新执行 `viorka-agent run --config PATH`。

执行语义：

- 校验本地 `identity.json` 的 `node_id` 与 `--replace-node` 一致（跨节点拒绝）。
- 生成新 Ed25519 密钥并存入 `0600` 的 `reenrollment.json`（仅记录令牌 SHA-256 哈希，不存明文令牌）；若响应丢失，用同一令牌重试会复用该待切换密钥。
- 在新设备上显式重新注册时，若尚未生成 `identity.json`，只允许使用原节点 ID、同一 Panel Origin 和原令牌继续未完成的换钥。除锁和待注册记录外若还有其他状态文件，Agent 会保留它们并停止。请先核对身份与备份，避免覆盖原节点数据。
- 向 `POST <origin>/api/v1/agents/enroll` 提交新公钥；仅在响应 `node_id` 与协议版本匹配后才原子替换 `identity.json`。失败时保留原文件，不触碰代理服务或任务 Journal。

## 共享短期会话（Challenge-Response）

正式运行期使用 `internal/connection/session.go` 的 `sessionCoordinator` 统一管理短期凭证。注册令牌只用于注册。

1. 请求 `POST <trusted>/api/v1/agents/challenge`，附带 `Viorka-Agent-Origin` 请求头，并严格校验返回的签名正文。
   `viorka-agent-session-v1\n<origin>\n<node_id>\n<challenge_id>\n<expires_at>`
   且 `expires_at` 在当前时间之后、不超过 2 分钟。
2. 用本地 Ed25519 私钥签名并向 `POST /api/v1/agents/session` 换取 64 位小写十六进制短期 Bearer Token（要求服务端签发有效期大于 30 秒且不超过 16 分钟）。
3. 管理连接单独工作或承载全部 Telemetry v3 时，支持续期的 Panel 会在同一条 WSS 上发送 `system.session.challenge`。Agent 对绑定旧令牌、节点、Origin 和有效期的一次性挑战签名。Panel 校验后替换旧令牌，连接及遥测会话代际继续沿用。
4. 未完成原地续期的会话在到期前 30 秒轮换连接。若签名回执丢失，重连时重新走 HTTPS 挑战。
5. Agent 将会话凭证存于内存，重启后重新签名获取。遇到永久身份拒绝（`ErrIdentityRejected`）或 TLS 证书校验失败时停止重试并退出。恢复被撤销的身份需要显式注册。

管理连接在 HTTPS 认证或 WSS 握手收到 HTTP 429 时按临时限流处理。重连等待时间取本地指数退避与 `Retry-After` 秒数（最多采用 60 秒）中的较大值，并加入随机抖动。普通 WSS 握手限流保留仍有效的会话，无需重新注册。反向代理应透传唯一的 `Authorization` 请求头，不要注入 `Cookie`、`Origin` 或查询参数。

## 删除旧节点后注册新节点

在管理 WSS 在线时，Agent 收到 `SIGTERM` 或 `SIGINT` 会发送关闭码 `4001` 通知 Panel 立即下线。

若管理员已在 Panel 删除该节点，旧身份无法再获取会话，Agent 会以退出码 `77` 退出并输出身份被拒错误。此时：

- **交互式安装器方式**：使用新节点的普通单节点安装命令（含新令牌）执行 `install.sh`，检测到已有非空 `node_id` 时，安装器会经 `/dev/tty` 提示选择「覆盖重新安装」或「退出并查看恢复说明」（默认退出，非交互环境直接退出）。确认覆盖后，安装器通过 `flock` 排斥并发，停止自管 Agent 服务，将旧 `agent.json` 与整个 `state` 目录备份至 `0700` 的 `retired-node-*` 目录，再以新令牌重新注册。不会停止代理服务。
- **手动备份迁移方式**（以默认 root 路径 `/root/.viorka-agent` 与 OpenRC 为例；systemd 将 `rc-service` 换为 `systemctl`）：

```sh
rc-service viorka-agent stop
rc-service viorka-agent status
```

确认 Agent 已停止且无其他前台进程后，完整隔离旧状态目录（不要仅删除 `identity.json`，旧 Journal、遥测设置与流量账本均绑定旧节点）：

```sh
(
    set -eu
    umask 077
    cd /root/.viorka-agent
    test -d state
    test ! -L state
    backup=$(mktemp -d ./retired-node-XXXXXX)
    mv state "$backup/state"
    printf '旧节点状态已保留在 %s\n' "$backup"
)
```

使用 Panel 为新节点生成的安装命令时，后台安装器在注册成功后启动 Agent 服务。若使用 CLI 手动迁移，跨 Panel 时先在 `agent.json` 更新 `panel_url` 并按需更新 `ca_file`，然后执行 `viorka-agent register --config /root/.viorka-agent/agent.json --token-stdin`。注册成功后，OpenRC 执行 `rc-service viorka-agent start`，systemd 执行 `systemctl start viorka-agent.service`，前台模式重新执行 `viorka-agent run --config PATH`。

启动后检查日志 `Panel connected; session established` 和 Panel 节点在线状态。

## 托管引擎复用与已发布入口备份

Agent 与 Panel 协作支持在节点重建或重新注册时保留宿主机上已有的 Viorka 托管引擎：

- **新节点注册时自动提交只读快照**。Agent 检查 `/var/lib/viorka-engines/{sing-box,xray,realm}` 的目录权限、服务模板、二进制可执行性与生效配置一致性，随请求携带有效托管引擎快照。快照包含原 `engine_id`、当前配置及可选的已发布入口备份。已安装且无活动配置的引擎标记为 `unconfigured`。若引擎仍归属 Panel 上另一节点，Panel 返回 `409` 并回滚注册与配额。
- **在线核对恢复（`engine.recovery.v1`）**：节点上线后，管理员可在 Panel 通过 `engine.recover` 按指定引擎逐个核对托管配置并恢复记录。Panel 备份恢复流程也可派发 `engine.inspect`（`recovery_check=true`）核对单个引擎。两条路径均为只读。
- **已发布公网入口备份（`engine.endpoints.v1`）**：管理连接在线期间，Panel 可经 `engine.endpoints` 下发已发布且已确认的服务公网入口，Agent 校验配置摘要后原子保存为 `/var/lib/viorka-engines/<name>/published-endpoints.json`（`0600`），供后续重建或迁移节点时随引擎快照一并恢复。
- **第三方服务隔离**：第三方安装的同类进程、二进制或系统服务不会被纳入恢复快照，也不会被自动接管。

## 不允许的实践

- 禁止多台节点共享同一 `state_dir` 或复制 `identity.json` 到镜像模板中。
- 禁止在命令行参数、URL query 或日志中传递注册令牌、Bearer Token 或私钥。
- 禁止为绕过证书错误关闭 TLS 校验，或因认证失败自动重跑注册流程。
