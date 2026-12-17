#!/usr/bin/env bash
# 仅供原生 CP936 Windows 验收。go test 把 SKIP 或未命中用例视为成功,
# 这里要求三个指定的顶层用例逐一 PASS,不能用非中文 CI 的绿灯代替实测。
set -euo pipefail
cd "$(dirname "$0")"

check() {
    local pkg=$1 name=$2 output
    if ! output=$(go test -count=1 -v -run "^${name}$" "./internal/$pkg" 2>&1); then
        printf '%s\n' "$output" >&2
        return 1
    fi
    printf '%s\n' "$output"
    if ! grep -q "^--- PASS: ${name} (" <<<"$output"; then
        printf '未完成 CP936 验收：%s 未通过或被跳过，请检查上方环境信息。\n' "$name" >&2
        return 1
    fi
}

check winprobe TestDecodeProbeOutput
check shell TestBuildSearchPathFindsChineseGitViaWhereOnCP936
check builtins TestMSYSMountsFindChineseGitViaWhereOnCP936
