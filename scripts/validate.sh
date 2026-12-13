#!/usr/bin/env sh
set -eu
cd "$(dirname "$0")/.."
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
step=0
check() {
  step=$((step + 1))
  label=$1
  shift
  started=$(date +%s)
  printf '[validate] [%s/16] %s  检查中…\n' "$step" "$label"
  if "$@"; then
    printf '[validate] [%s/16] %s  通过  %s 秒\n' "$step" "$label" "$(($(date +%s) - started))"
  else
    result=$?
    printf '[validate] [%s/16] %s  失败  %s 秒\n' "$step" "$label" "$(($(date +%s) - started))"
    exit "$result"
  fi
}
check_format() {
  unformatted=$(gofmt -l .) || return 1
  if [ -n "$unformatted" ]; then
    echo 'Go files need formatting (gofmt).' >&2
    return 1
  fi
}
check_json() {
  python3 -m json.tool examples/agent.example.json >/dev/null
}
check 'Go 格式' check_format
check '安装脚本语法' sh -n install.sh
check '安装脚本测试' python3 scripts/test_install.py
check '服务管理测试' python3 scripts/test_services.py
check '卸载脚本测试' python3 scripts/test_uninstall.py
check '发布流程测试' python3 scripts/test_release.py
check 'Go 全量测试' go test ./...
# Host tests omit *_linux_test.go on macOS. Compile every test package for
# supported Linux targets as well; this does not execute Linux tests locally.
check 'Linux 全架构测试编译' python3 scripts/build_linux.py --tests
check 'Linux 全架构静态构建与平台校验' python3 scripts/build_linux.py
check '原生探针安装器夹具' python3 scripts/test_native_install.py
check 'FreeBSD、macOS、Windows 测试编译' python3 scripts/build_linux.py --probes --tests
check 'FreeBSD、macOS、Windows 构建与平台校验' python3 scripts/build_linux.py --probes
check 'Go 静态检查' go vet ./...
check '协议生成一致性' python3 scripts/generate_protocol.py --schema protocol/v1/envelope.schema.json --check
check '本机 Agent 构建' go build -o "$work/viorka-agent" ./cmd/viorka-agent
check '示例配置 JSON' check_json
echo 'Viorka Agent M0 check OK'
