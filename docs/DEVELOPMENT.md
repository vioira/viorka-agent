# 开发、测试与发布指南

## 1. 环境与常用命令

开发需要 **Go 1.26+**（以 `go.mod` 为准）、**Python 3.9+**（标准库即可运行校验与发布脚本）以及 POSIX `sh`。

### Makefile 与快捷命令

```bash
make doctor      # 默认目标：运行本机基础信息检查
make test        # go test ./...
make fmt-check   # 检查所有 .go 文件是否符合 gofmt
make build       # CGO_ENABLED=0 静态构建 bin/viorka-agent
make release       # 快速预检后交互确认发布
make release-full  # 本地全量验证后交互确认发布
```

### 完整本地验证脚本

```bash
./scripts/validate.sh
```

`scripts/validate.sh` 顺序执行 16 项检查。

1. `gofmt` 格式检查
2. `sh -n install.sh` 语法检查
3. `python3 scripts/test_install.py`（安装器离线回归：真实 shell、PTY、权限与 SHA-256）
4. `python3 scripts/test_services.py`（systemd、OpenRC、procd 和 DSM 服务模板保护与错误处理回归，含 BusyBox 参数兼容）
5. `python3 scripts/test_uninstall.py`（卸载保护、数据保留与锁回归）
6. `python3 scripts/test_release.py`（含 Make 入口、取消、失败与 SIGINT 的临时仓库回归）
7. `go test ./...`
8. `python3 scripts/build_linux.py --tests` 逐个编译八种 Linux 发行架构的全包测试二进制
9. `python3 scripts/build_linux.py` 静态构建同一组 Linux 目标并用 `go version -m` 验证构建参数
10. `python3 scripts/test_native_install.py` 检查两种 Unix 安装入口和服务模板
11. `python3 scripts/build_linux.py --probes --tests` 编译六个原生探针目标的全包测试
12. `python3 scripts/build_linux.py --probes` 构建并核对这六个目标的系统、架构和 ABI
13. `go vet ./...`
14. `python3 scripts/generate_protocol.py --schema protocol/v1/envelope.schema.json --check`
15. 在独立临时目录中构建 `./cmd/viorka-agent`
16. `python3 -m json.tool examples/agent.example.json`

并发、连接或状态机改动另需运行：

```bash
go test -race ./...
```

跨平台静态发布编译：

```bash
python3 scripts/build_linux.py --output dist
python3 scripts/build_linux.py --probes --output dist
```

`scripts/build_linux.py` 的 `TARGETS` 和 `PROBES` 列出所有[发布产物](../packaging/README.md)。`armv6` 与 `armv7` 对应 `GOARCH=arm`、`GOARM=6,softfloat` 与 `GOARM=7,softfloat`。大端和小端的 MIPS32 使用 `GOMIPS=softfloat`，MIPS64 使用 `GOMIPS64=softfloat`。这六种仅探针构建去除调试符号，保留构建信息。增加架构时需同步安装器、`internal/platform` 和只读更新测试，不能仅凭架构名开放托管能力。

低资源回归可运行 `go test ./internal/collector ./internal/state -run '^$' -bench 'Benchmark(ProbeFastSelectedInterface|TrafficObservationWithBacklog)$' -benchmem`，分别检查精确网卡选择和积压日记录对每次采集分配量的影响。常驻内存需另行测量。

### 可选专项测试

- **原生 `sing-box` 配置与本地转发夹具测试**：
  ```bash
  VIORKA_TEST_SINGBOX=/path/to/sing-box go test ./internal/runtime -run TestSingboxNative -v
  ```
- **在临时 Linux 网络命名空间验收托管端口计量及 TCP 对端识别**（需允许 user/network namespaces、提供 `ip` 命令）：
  ```bash
  meter_test_dir=$(mktemp -d)
  mkdir "$meter_test_dir/realm"
  go test -c -o "$meter_test_dir/realm/realm" ./internal/runtime
  VIORKA_PARENT_NET_NS="$(readlink /proc/self/ns/net)" VIORKA_TEST_NETFILTER_NS=1 unshare -Urn sh -c 'ip link set lo up && exec "$1" -test.v -test.run TestServiceCountersInPrivateNetwork' sh "$meter_test_dir/realm/realm"
  ```
- **与 Panel 仓库联动真实进程测试**（先构建本仓库二进制，再在相邻 `../viorka` 仓库执行）：
  ```bash
  go build -o /tmp/viorka-agent ./cmd/viorka-agent
  (cd ../viorka && VIORKA_TEST_AGENT_BINARY=/tmp/viorka-agent go test ./internal/httpapi -run '^TestTelemetryAgentProcess' -count=1 -v)
  ```
  其中 `TestTelemetryAgentProcessProbeOnly` 以显式纯探针配置注册并连接，覆盖引擎与 REALITY 能力关闭、主机监控、实时切换、`node.inspect` 和优雅退出。
- **一次性可丢弃 Linux root 服务测试**（仅限 CI 或可丢弃测试机，禁止用于生产主机）：
  - `VIORKA_DISPOSABLE_SERVICE_TEST=yes sh scripts/test_services_linux.sh` 使用本地 Agent 夹具。除 systemd/OpenRC 外，可在 PID 1 为 procd 且 ubus 可用的临时 OpenWrt 环境验证启停、自启链接、更新、重复安装、卸载与状态保留。procd 不做崩溃自动重启测试。
  - `VIORKA_DISPOSABLE_SERVICE_TEST=yes sh scripts/test_update_recovery_linux.sh /path/to/signed-agent` 使用带更新公钥的 Linux amd64 或 arm64 构建，要求安装目录不存在。支持 systemd、OpenRC 和 procd。测试损坏的试运行程序、启动后恢复旧版和过期任务。procd 还核验纯探针限制、服务 PID 与运行中的 Agent 一致，且空闲时没有额外监管进程。
  - 无 init 容器可运行 Linux runtime 测试二进制的 `-test.run '^TestContainerEngineLifecycle$'`。设置 `VIORKA_DISPOSABLE_CONTAINER_TEST=yes`，用 `VIORKA_TEST_INSTALLER` 和 `VIORKA_TEST_AGENT_BINARY` 指向安装脚本和同版本的 Linux Agent。测试通过本地 TLS 注册夹具安装 Agent，检查身份保留、服务启停和卸载。带临时更新公钥的构建设置 `VIORKA_TEST_SIGNED_CONTAINER=yes`，要求安装器启用监管，验证服务摘要、残留安装锁、主程序损坏后的试运行与恢复中断、过期更新。可选的 `VIORKA_TEST_REALM`、`VIORKA_TEST_XRAY`、`VIORKA_TEST_SINGBOX` 指向已校验的对应架构引擎，用于验证引擎转发。
  - 在相邻 Panel 仓库运行 `./scripts/test_container_update.sh`，用隔离的本地发行包和真实 WSS 会话验证签名、摘要、版本切换及回滚结果。

### Hysteria2 跳跃专项验收

仅在可丢弃的 Linux 网络命名空间设置 `VIORKA_TEST_HOPPING=1` 并授予该空间 `NET_ADMIN`，执行 `go test ./internal/runtime -run '^TestHopping' -count=1`。这会检查实际 UDP 占用、nftables 写入与漂移、恢复和启动失败回滚。常规测试不改主机规则。

跨端口传输使用两个隔离的容器，不发布任何主机端口。把 Linux runtime 测试二进制和受支持的引擎二进制只读挂载，设置 `VIORKA_TEST_SINGBOX` 和 `VIORKA_TEST_XRAY` 为容器内的可执行文件路径。服务端具备 `NET_ADMIN`，分别设置 `VIORKA_TEST_HOPPING_SERVER=sing-box` 或 `xray`，执行 `-test.run '^TestNativeHoppingServer$'`。客户端将 `VIORKA_TEST_HOPPING_PEER` 设为同一隔离网络中服务端的私网 IPv4，执行 `-test.run '^TestNativeHoppingClient$'`。检查主端口、范围边界和独立端口握手，连续传输 13 秒并核对主监听计量。

## 2. 协议同步与代码生成

- **权威来源**：Panel 仓库 `viorka/api/agent/v1/envelope.schema.json` 与 `viorka/api/agent/v1/engine-releases.json` 为唯一协议与引擎清单权威源；任何协议字段变更必须先在 Panel 仓库定稿，再同步到本仓库 `protocol/v1/`。
- **生成与漂移检查**：`protocol/v1/models.gen.go` 由确定性 Python 脚本生成（头部标注 `Schema SHA256`），**禁止手工修改**：
  ```bash
  python3 scripts/generate_protocol.py --schema protocol/v1/envelope.schema.json --output protocol/v1/models.gen.go
  python3 scripts/generate_protocol.py --schema protocol/v1/envelope.schema.json --check
  ```
- **跨仓库同步**：可在 Panel 仓库使用 `scripts/sync_engine_protocol.py`（配合 `--check` 或 `--agent <路径>`）核对引擎目录、Schema 与辅助代码同步。
- **当前夹具差异提示**：`protocol/v1/envelope.schema.json` 与 `engine-releases.json` 已与 Panel 保持字节一致，但 `protocol/v1/testdata/` 中的部分历史示例文件落后于 Panel 的 `api/agent/v1/examples/`；修改协议示例时应同步双仓测试夹具。

## 3. CI 工作流覆盖范围

| 工作流 | 触发条件 | 覆盖范围 |
| --- | --- | --- |
| `.github/workflows/ci.yml` | 推送 `main` 或 `codex/viorka-handoff-20261212`、PR、标签工作流调用 | `gofmt`、安装/服务/卸载/发布 Python 回归、`go test -race ./...`、`go vet`、协议生成检查、14 个目标的测试编译、服务和原生工作流。分支与 PR 还用临时公钥构建并对 Linux 产物做 QEMU 冒烟，构建六个原生探针。标签运行另跑普通 Go 测试，产物构建与冒烟在签名前完成 |
| `.github/workflows/native-probes.yml` | 被 `ci.yml` 调用 | macOS、Windows 和 FreeBSD 14 虚拟机的计数器、回环、临时状态和服务夹具。Windows 另跑 `scripts/test_native_install.ps1` 离线校验版本、摘要及令牌入口。不会安装系统服务 |
| `.github/workflows/service-tests.yml` | 被 `ci.yml` 调用 | Ubuntu 24.04 真实 systemd 服务与更新回滚测试、Alpine 3.22 真实 OpenRC 服务与更新回滚测试、Alpine 3.21 `amd64`/`arm64`（QEMU）真实 OpenRC 引擎生命周期夹具测试，并通过 `scripts/test_dsm_linux.sh` 在隔离容器中用模拟 DSM 标记验证真实 Agent 启停、升级后重启和卸载 |
| `.github/workflows/release.yml` | 推送 `v*` 标签 | 直接调用该提交的 `ci.yml`，核对标签与 `internal/version/version.go` 一致，使用 `release` Environment 的 `AGENT_UPDATE_SIGNING_KEY` / `AGENT_UPDATE_PUBLIC_KEY` 完成 14 个目标的构建、签名验签和发布，每种含程序、`.sha256` 与 `.sig`。只有 Linux amd64 和 arm64 嵌入公钥 |

## 4. 交互式发布流程

版本以 `internal/version/version.go` 中的 `Version` 为准。两个入口都会在最终确认后提交、打标签并推送。日常验证请单独执行 `scripts/validate.sh`。

1. 在干净的 `main` 上运行 `make release`（`python3 scripts/release.py`）。脚本核对推送和抓取地址、远端分支和标签，拒绝落后、分叉、重复标签和版本倒退。可选择补丁、次版本、主版本、自定义、当前版本、预发布递增或转正式版。
2. 默认检查候选版本与标签、全部受跟踪 Go 文件的格式和语法、`sh -n install.sh`，只编译 `./internal/version`。选择 `make release-full`（`python3 scripts/release.py --full`）会在确认前执行上文的 16 项完整验证，包括所有平台的构建和测试编译。
3. 检查失败、取消或在提交前按 Ctrl-C 时，脚本只还原自己写入且未被其他进程改动的版本预览。确认后再次核对远端、分支、HEAD、标签和工作区。版本有变化才提交，附注标签和 `main` 通过 `git push --atomic` 一同推送。推送失败会保留本地提交和标签，重试前请先核实远端状态。
4. 两种模式都必须通过标签工作流的全量检查。服务和原生工作流各自校验所有任务结果，CI 汇总时同时核对成功状态和提交 SHA。任何依赖失败、取消、跳过或返回其他 SHA，发布任务均不能进入 `release` 环境。
5. 发布任务核对源码和二进制版本，用正式公钥构建并冒烟验证 8 个 Linux 目标，另构建 6 个原生探针。签名和上传前分别重新核对远端标签指向。只有签名步骤读取私钥，逐件验签后才自动公开发布或更新同一标签的资产。预发布使用 `--prerelease --latest=false`。建议在 GitHub 为 `v*` 配置禁止更新和删除的标签规则，防止最终核对与上传之间发生变更。

`python3 scripts/test_release_workflow.py` 可离线验证工作流依赖和标签复核逻辑。该项由 CI 单独安装 `PyYAML==6.0.2` 后执行，常规本地发布脚本不依赖 PyYAML。

## 5. 验收与测试边界

- 原生探针可在对应系统运行 `go test -v ./internal/collector ./internal/probeinstall ./internal/state ./internal/app -run '^Test(Native|ProbeInstall|OwnedServiceTemplates|WindowsPrivateState|SCM|ICMPEchoLoopback)'`。安装事务测试使用临时 TLS 服务和模拟服务管理器。原生服务的开机启动、真实启停、系统日志、升级失败恢复和保留身份卸载仍需另行安排隔离环境验收。不要在开发宿主机安装服务。
- 交叉编译通过与 `go test -c` 通过不代表目标发行版已完成真实运行验收。
- 本地单元测试使用临时目录、procfs/sysfs 夹具与模拟 supervisor；真实 Debian/Ubuntu/Alpine 宿主机上的长稳监控、低内存 cgroup 压测、NAT 网关保活及外部代理客户端穿透连通性须单独开展实机验证并如实记录。

### 低配 NAT VPS 长稳采样

在测试节点的网络命名空间内运行采样器。用实际的 Agent 和代理进程 PID 替换示例值。`--cgroup` 可选，应指向同时覆盖被测进程的 cgroup v2 目录。

```sh
python3 scripts/nat-resource-sample.py \
  --process agent=1234 --process proxy=1235 \
  --duration 86400 --interval 10 > nat-resources.jsonl
```

从另一台机器经供应商公网映射发送实际代理请求。记录 TCP/UDP 并发、吞吐、失败数，以及跨空闲超时的长连接和静默会话结果。另安排一次只切断 Agent 到 Panel 的管理连接，保留代理流量，重连后核对普通指标回填及原始采样时段。

JSONL 最后一行给出采样峰值和 `complete`。进程数据含 RSS、RSS 高水位、可读取时的 PSS、CPU、线程和 FD；网络数据按网络命名空间统计 TCP、UDP、TIME_WAIT 和可见的 conntrack 条目，包含同命名空间其他进程。供应商 NAT 槽位需从外部连通性或供应商指标核对。RSS 高水位和 cgroup 内存峰值从进程或组创建时累积，10 秒一次的采样可能错过瞬态 FD 和连接峰值。
