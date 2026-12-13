#!/usr/bin/env bash
# test.sh — 在 Linux / WSL 里跑测试（含 envtest）。
#
# 为什么需要它：envtest 依赖 controller-runtime 的 pkg/internal/testing/process，
# 而这个包在 Windows 构建下编译不过（signalProcess 重复声明，上游问题）。
# 所以测试统一在 WSL 或 Linux CI 里跑，Windows 上由 hack/ps1/test.ps1 转发过来。
#
# envtest 二进制的来源（按优先级）：
#   1. 环境变量 KUBEBUILDER_ASSETS
#   2. 仓库里的 bin/k8s/v<ver>/（etcd + kube-apiserver + kubectl 三个都在）
#   3. 用 setup-envtest 现下（国内大概率很慢，见 README）
#
# 用法：
#   ./hack/bash/test.sh                  # 全部包，含 envtest
#   ./hack/bash/test.sh --skip-envtest   # 只跑纯函数单测
set -euo pipefail

export PATH="/usr/local/go/bin:${HOME}/go/bin:${PATH}"
export GOTOOLCHAIN="${GOTOOLCHAIN:-local}"

SKIP_ENVTEST=0
for arg in "$@"; do
  case "$arg" in
    --skip-envtest) SKIP_ENVTEST=1 ;;
    *) echo "unknown arg: $arg" >&2; exit 2 ;;
  esac
done

cd "$(dirname "$0")/../.."
ROOT="$(pwd)"

if [ "${SKIP_ENVTEST}" = "1" ]; then
  echo "=== go test -race (no envtest) ==="
  # 只有 internal/controller 依赖 envtest，Windows 上编译不过，其余包都能跑。
  PKGS=$(go list ./... | grep -v '/internal/controller$')
  # shellcheck disable=SC2086
  exec go test -race ${PKGS} -count=1
fi

# 1) 环境变量优先
if [ -n "${KUBEBUILDER_ASSETS:-}" ] && [ -x "${KUBEBUILDER_ASSETS}/etcd" ]; then
  echo "=== KUBEBUILDER_ASSETS from env: ${KUBEBUILDER_ASSETS}"
else
  # 2) 仓库里的 bin/k8s/<ver>，要求三个二进制齐全
  FOUND=""
  for d in "${ROOT}"/bin/k8s/*/; do
    [ -d "$d" ] || continue
    if [ -f "${d}etcd" ] && [ -f "${d}kube-apiserver" ] && [ -f "${d}kubectl" ]; then
      FOUND="${d%/}"
      break
    fi
  done
  # 3) 退回 setup-envtest
  if [ -z "${FOUND}" ]; then
    SETUP_ENVTEST="${SETUP_ENVTEST:-$(command -v setup-envtest || echo "${HOME}/go/bin/setup-envtest")}"
    if [ -x "${SETUP_ENVTEST}" ]; then
      echo "=== no local envtest binaries, falling back to setup-envtest"
      FOUND="$("${SETUP_ENVTEST}" use 1.34.x --bin-dir ./bin/k8s -p path | head -1)"
    fi
  fi
  if [ -z "${FOUND}" ]; then
    echo "[FAIL] envtest binaries not found." >&2
    echo "  put etcd/kube-apiserver/kubectl under bin/k8s/v<ver>/ or set KUBEBUILDER_ASSETS" >&2
    exit 1
  fi
  export KUBEBUILDER_ASSETS="${FOUND}"
  echo "=== KUBEBUILDER_ASSETS=${KUBEBUILDER_ASSETS}"
fi

PKGS=$(go list ./...)
# shellcheck disable=SC2086
exec go test -race ${PKGS} -count=1
