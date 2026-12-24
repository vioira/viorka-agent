# 入门指南

本文说明 `viorka-agent` 的安装方式、CLI 子命令参考、源码运行步骤以及从 `main` 分支运行服务器测试节点的流程。

## 1. 生产安装

从 Panel 注册弹层复制[通用安装命令](../packaging/README.md#panel-通用命令)，无需选择操作系统。较长的命令会自动分行，请保留换行，一次粘贴全部内容后按回车。Linux、FreeBSD 和 macOS 使用 root 的 `sh`、`bash` 或 `zsh`，Windows 使用管理员权限的 64 位 Windows PowerShell 5.1 或 PowerShell 7。FreeBSD、macOS 和 Windows 自动安装[原生纯探针](../packaging/README.md#原生纯探针)。

Panel 根据注册入口自动传入参数。命令中的令牌可能留在剪贴板和终端历史中，请勿分享。

- **单节点首次安装**使用 Panel 预建节点的 64 字符一次性令牌。
- **批量自动注册**可在有效期与配额内将同一条命令用于多台不同系统的新节点。
- **原节点换钥重注册**使用重置令牌和原节点 ID，保留原节点历史。

手动运行 Linux 安装脚本时，可通过 `--token-stdin` 从标准输入读取令牌。批量注册追加 `--registration`，换钥重注册追加 `--reenroll-node=ID`。

- 新装时可用 `--probe-only` **仅运行探针**。ARM32、MIPS、群晖 DSM 以及使用 procd 的 OpenWrt 路由器在前台与后台安装时都会自动开启。无 root 权限或没有受支持的服务管理器及容器环境时，使用 `--foreground` 交给外部监管进程，安装器会自动选择纯探针。
- 在无 init 的 Docker 容器内以 root 运行同一条安装命令，退出 `docker exec` 后 Agent 和已启动的引擎会继续运行。无 root 或需要交给外部 supervisor 时附加 `--foreground`。

完整安装参数、GitHub 下载代理、私有 CA、systemd/OpenRC/procd/DSM 管理命令和卸载规则见 [安装与发布说明](../packaging/README.md)。

## 2. 源码构建与运行

需要 Go 1.26 或以上版本（见 `go.mod`）：

```bash
go build -o /tmp/viorka-agent ./cmd/viorka-agent
```

在原生纯探针平台手工运行时，须设置 `"probe_only": true`，使用本机可写的私有状态目录。Windows 可运行 `go build -o viorka-agent.exe ./cmd/viorka-agent`。

准备配置文件（参考 [examples/agent.example.json](../examples/agent.example.json)），所有路径需为绝对路径，不自动展开 `~`：

```json
{
  "panel_url": "https://panel.example.com",
  "node_name": "nat-tokyo-01",
  "state_dir": "/root/.viorka-agent/state",
  "log_level": "warn",
  "telemetry_v3": true
}
```

依次校验配置、通过标准输入注册并启动：

```bash
/tmp/viorka-agent config-check --config /absolute/path/agent.json
printf '%s\n' '<64位注册令牌>' | /tmp/viorka-agent register --config /absolute/path/agent.json --token-stdin
/tmp/viorka-agent run --config /absolute/path/agent.json
```

省略 `--config` 时，`config-check`、`register`、`run` 默认读取 `~/.viorka-agent/agent.json`。

## 3. CLI 命令与退出码

### 子命令一览

| 命令 | 参数 | 说明 |
| --- | --- | --- |
| `version` | 无 | 输出 `viorka-agent <Version> (<GOOS>/<GOARCH>)` |
| `doctor` | `--public-ip`、`--panel`、`--config PATH` | 输出本机基础信息 JSON；默认不读配置、不联网 |
| `config-check` | `--config PATH`、`--registration-status`、`--require-probe-only` | 校验本地 JSON 格式（不连接 Panel）。加 `--require-probe-only` 要求本地配置开启纯探针模式，加 `--registration-status` 检查本地状态目录返回 `registered` 或 `needs-registration` |
| `register` | `--config PATH`、`--token-stdin`（必选）、`--name NAME`、`--replace-node ID`、`--panel-origin URL` | 单节点注册、批量注册或显式换钥重注册；`--name` 与 `--replace-node` 互斥，`--panel-origin` 须配合 `--replace-node` |
| `run` | `--config PATH` | 使用已注册身份连接 Panel，维持管理 WSS、任务执行与 Telemetry v3 |
| `update-check` | `--prerelease`、`--config PATH` | 只读查询官方 GitHub Releases 并输出 JSON 升级建议；仅显式传 `--config` 时读取其中的 `dns_fallback_servers` |
| `update-supervisor` | 无参数、`--supported`、`--delivery` 或 `--container` | 官方后台服务的自更新监管进程。`--supported` 检查签名构建，`--delivery` 检查代理下载支持，`--container` 在支持监管的签名容器环境输出 `container.update.v1` |

### 退出码

| 退出码 | 含义 |
| --- | --- |
| `0` | 命令成功执行，或 `run` 收到 `SIGINT`/`SIGTERM` 正常退出 |
| `1` | 运行期错误、状态目录打开失败、网络/诊断检查失败、未找到可用更新资产，以及 `run` 或 `register` 读取或解析 CA 文件失败 |
| `2` | 未知子命令、非法参数组合、配置文件读取或校验失败，以及 `doctor --panel` 读取或解析 CA 文件失败 |
| `77` | `run` 遇到 Panel 返回 HTTP 401 身份拒绝（`ErrIdentityRejected`），供测试脚本或外部封装识别 |

### `doctor` 网络诊断

`doctor` 整体超时 30 秒，支持 `SIGINT`/`SIGTERM` 取消：

```bash
viorka-agent doctor
viorka-agent doctor --public-ip
viorka-agent doctor --panel --config ~/.viorka-agent/agent.json
viorka-agent doctor --public-ip --panel --config ~/.viorka-agent/agent.json
```

- 默认仅输出 `product`、`version`、`os`、`arch`、`runtime` 与 `connection: "not-checked"`。
- `--panel` 读取配置并在 10 秒预算内按序执行 `dns` → `tcp`（单次拨号 3 秒）→ `tls`（TLS 1.2+、支持 `ca_file`、严格校验主机名），不读取节点身份、不发 HTTP/WSS 请求，将 `connection` 标记为 `"transport-checked"`。
- `--public-ip` 遍历全部固定 IPv4/IPv6 探测源（每源最长 4 秒、每族最长 10 秒），报告各源耗时、地址或失败阶段（`dns`、`connection`、`tls`、`http`、`format`、`budget`）。
- 任一请求的检查项失败或因预算跳过时退出 `1`（例如无 IPv6 网络环境下运行 `--public-ip`）。

### `run` 生命周期输出

`run` 的关键生命周期日志输出到服务日志（前台为 `stderr`，新版 OpenRC 和 DSM 模板为本地 syslog），不受本地或远程 `log_level` 抑制：

- `Agent starting; connecting to Panel`：进程已启动，准备建立会话。
- `Panel connected; session established`：身份挑战与管理 WSS 握手已完成（不代表监控协商完成或代理引擎已部署）。
- 断线重连日志包含 `phase`、`reason`、`attempt_seconds`、`retry_seconds` 及适用的 `close_code` / `http_status`，不输出凭证、原始 URL 或远端关闭文本。
- 正常收到 `SIGINT`/`SIGTERM` 时，若管理 WSS 在线会先发送关闭码 `4001`（`agent stopping`），在最多 10 秒内等待采集器结束并执行月/日流量账本最终保存，不停止任何托管或第三方代理进程。

## 从 main 分支运行服务器测试节点

在装有 Bash、Git 和 Go 1.26+ 的服务器上克隆仓库并保持在 `main` 分支，每次在仓库根目录执行：

```sh
bash scripts/run-test-node.sh
```

脚本行为：

1. 自动执行 `git pull --ff-only origin main` 并重新构建二进制，在前台运行 Agent（`Ctrl+C` 停止）。
2. 默认目录为 `~/.viorka-agent-test`；可通过 `VIORKA_TEST_PANEL_URL` 指定 Panel 地址（不同 Panel 地址自动按哈希隔离测试目录）、`VIORKA_TEST_NODE_NAME` 指定本地节点标签，或 `--test-dir PATH` 指定已有目录。
3. 首次运行无有效身份时隐藏提示输入 64 位令牌并完成 `register`；若检测到一个或多个历史 `~/viorka-agent-test.*` 目录，会引导复用或新建。
4. 运行期若 Agent 因 HTTP 401 以退出码 `77` 退出，终端交互模式会提供选项：重试连接、使用新令牌重新注册原节点、在独立目录注册新节点或退出；非交互模式直接原样返回 `77`。

> 注意：测试脚本独立隔离 Agent 身份与状态目录，但本机 `/var/lib/viorka-engines` 中的托管引擎属于同一宿主机。若原引擎仍归属 Panel 上另一节点，使用新节点令牌注册会被 Panel 拒绝恢复；需延续原节点时应使用该节点的换钥重注册令牌。
