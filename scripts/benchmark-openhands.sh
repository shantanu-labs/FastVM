#!/usr/bin/env bash
# ==============================================================================
# OpenHands Runtime Benchmark: FastVMRuntime vs. OpenHands Default Options
# ==============================================================================
# Compares OpenHands agent execution across:
#   1. OpenHands + FastVMRuntime (Hardware KVM Firecracker Warm Pool + AF_VSOCK)
#   2. OpenHands + CLIRuntime / LocalSubprocess
#   3. OpenHands + DockerRuntime (Container boundary)
#   4. 5-Branch MCTS Speculative Rollout (FastVMRuntime.branch() vs Sequential)
#
# Usage:
#   # Option A: Run locally (or on a Linux KVM host)
#   ./scripts/benchmark-openhands.sh --runs 25
#
#   # Option B: Auto-provision an ephemeral GCP Spot KVM VM (auto-deleted on exit)
#   ./scripts/benchmark-openhands.sh --provision-gcp --runs 25
# ==============================================================================

set -euo pipefail

RUNS=25
PROVISION_GCP=false
GCP_ZONE="${GCP_ZONE:-us-central1-a}"
GCP_MACHINE_TYPE="${GCP_MACHINE_TYPE:-n2-standard-2}"
GCP_INSTANCE_NAME="${GCP_INSTANCE_NAME:-airbox-oh-bench-$(date +%s)}"

while [[ $# -gt 0 ]]; do
  case "$1" in
    --runs)
      RUNS="$2"
      shift 2
      ;;
    --provision-gcp)
      PROVISION_GCP=true
      shift
      ;;
    --zone)
      GCP_ZONE="$2"
      shift 2
      ;;
    -h|--help)
      sed -n '2,18p' "$0"
      exit 0
      ;;
    *)
      echo "Unknown option: $1"
      exit 1
      ;;
  esac
done

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "${REPO_ROOT}"

# ------------------------------------------------------------------------------
# Mode B: Ephemeral GCP Spot KVM Node Orchestration
# ------------------------------------------------------------------------------
if [[ "${PROVISION_GCP}" == "true" ]]; then
  if ! command -v gcloud >/dev/null 2>&1; then
    echo "ERROR: 'gcloud' CLI is not installed or not in PATH."
    exit 1
  fi

  ACTIVE_PROJECT="${GCP_PROJECT:-$(gcloud config get-value project 2>/dev/null || true)}"
  if [[ -z "${ACTIVE_PROJECT}" || "${ACTIVE_PROJECT}" == "(unset)" ]]; then
    echo "ERROR: No active GCP project configured. Run: gcloud config set project <PROJECT_ID>"
    exit 1
  fi

  echo "==> Provisioning ephemeral Spot KVM instance '${GCP_INSTANCE_NAME}' (${GCP_MACHINE_TYPE}) in ${GCP_ZONE}..."
  cleanup_gcp() {
    echo ""
    echo "==> Cleaning up ephemeral GCP instance '${GCP_INSTANCE_NAME}'..."
    gcloud compute instances delete "${GCP_INSTANCE_NAME}" \
      --zone="${GCP_ZONE}" \
      --quiet >/dev/null 2>&1 || true
    echo "✓ Ephemeral GCP instance deleted."
  }
  trap cleanup_gcp EXIT INT TERM

  gcloud compute instances create "${GCP_INSTANCE_NAME}" \
    --zone="${GCP_ZONE}" \
    --machine-type="${GCP_MACHINE_TYPE}" \
    --provisioning-model=SPOT \
    --instance-termination-action=DELETE \
    --enable-nested-virtualization \
    --image-family=ubuntu-2204-lts \
    --image-project=ubuntu-os-cloud \
    --boot-disk-size=30GB \
    --boot-disk-type=pd-ssd \
    --quiet

  echo "==> Waiting for SSH readiness on '${GCP_INSTANCE_NAME}'..."
  for _ in {1..30}; do
    if gcloud compute ssh "${GCP_INSTANCE_NAME}" --zone="${GCP_ZONE}" --command="echo ready" --quiet >/dev/null 2>&1; then
      break
    fi
    sleep 3
  done

  TARBALL="$(mktemp /tmp/airbox-oh-XXXXXX.tar.gz)"
  COPYFILE_DISABLE=1 tar --exclude='.git' --exclude='assets' --exclude='bin' --exclude='hidden' -czf "${TARBALL}" -C "${REPO_ROOT}" .

  gcloud compute scp "${TARBALL}" "${GCP_INSTANCE_NAME}:/tmp/airbox-oh.tar.gz" --zone="${GCP_ZONE}" --quiet
  rm -f "${TARBALL}"

  gcloud compute ssh "${GCP_INSTANCE_NAME}" --zone="${GCP_ZONE}" --quiet --command="
    set -euo pipefail
    export DEBIAN_FRONTEND=noninteractive LC_ALL=C.UTF-8 LANG=C.UTF-8
    mkdir -p ~/airbox && tar -xzf /tmp/airbox-oh.tar.gz -C ~/airbox 2>/dev/null
    cd ~/airbox
    chmod +x scripts/*.sh
    ./scripts/benchmark-openhands.sh --runs ${RUNS}
  "
  exit 0
fi

# ------------------------------------------------------------------------------
# Mode A: Local or Native Linux KVM Execution
# ------------------------------------------------------------------------------
if [[ "$(uname -s)" == "Linux" ]]; then
  export DEBIAN_FRONTEND=noninteractive LC_ALL=C.UTF-8 LANG=C.UTF-8
  if ! command -v docker >/dev/null 2>&1 || ! command -v make >/dev/null 2>&1 || ! command -v killall >/dev/null 2>&1; then
    sudo -E apt-get update -qq
    sudo -E apt-get install -y -qq apt-transport-https ca-certificates curl gnupg make psmisc docker.io wget jq e2fsprogs python3 python3-pip >/dev/null
  fi
  python3 -m pip install -q openhands-sdk 2>/dev/null || true
  if ! command -v go >/dev/null 2>&1; then
    wget -q https://go.dev/dl/go1.24.0.linux-amd64.tar.gz -O /tmp/go.tar.gz
    sudo rm -rf /usr/local/go && sudo tar -C /usr/local -xzf /tmp/go.tar.gz
  fi
  export PATH="/usr/local/go/bin:${PATH}"

  if [[ ! -f /usr/local/bin/firecracker ]]; then
    ./scripts/setup-host.sh
  fi
  if [[ ! -f assets/vmlinux || ! -f assets/rootfs.ext4 ]]; then
    ./scripts/download-assets.sh
  fi

  make build >/dev/null
  sudo chmod 666 /var/run/docker.sock 2>/dev/null || true
  sudo mount -o remount,size=6G /dev/shm 2>/dev/null || true

  cleanup_linux() {
    sudo killall -9 -q airboxd firecracker 2>/dev/null || true
  }
  trap cleanup_linux EXIT

  sudo ./bin/airboxd --port 8080 --kernel assets/vmlinux --rootfs assets/rootfs.ext4 --warm-pool-size 10 >/tmp/airbox-oh.log 2>&1 &
else
  go build -o bin/airboxd ./cmd/airboxd
  cleanup_local() {
    if [[ -n "${AIRBOX_PID:-}" ]]; then
      kill -9 "${AIRBOX_PID}" 2>/dev/null || true
    fi
  }
  trap cleanup_local EXIT
  ./bin/airboxd --port 18080 >/tmp/airbox-oh.log 2>&1 &
  AIRBOX_PID=$!
  export SANDBOX_API_URL="http://localhost:18080"
fi

TARGET_URL="${SANDBOX_API_URL:-http://localhost:8080}"
for _ in {1..30}; do
  if curl -sf "${TARGET_URL}/healthz" >/dev/null 2>&1; then
    break
  fi
  sleep 1
done

PYTHON_BIN="python3"
if [[ -x "/tmp/openhands-venv/bin/python" ]]; then
  PYTHON_BIN="/tmp/openhands-venv/bin/python"
fi

if [[ ! -d "/tmp/OpenHands/openhands" ]] && command -v git >/dev/null 2>&1; then
  git clone -q --depth 1 --filter=blob:none --sparse https://github.com/All-Hands-AI/OpenHands.git /tmp/OpenHands 2>/dev/null || true
  if [[ -d "/tmp/OpenHands" ]]; then
    (cd /tmp/OpenHands && git sparse-checkout set openhands/events openhands/core openhands/runtime 2>/dev/null || true)
  fi
fi
export PYTHONPATH="/tmp/OpenHands:${PYTHONPATH:-}"

"${PYTHON_BIN}" integrations/openhands/examples/benchmark_openhands.py --url "${TARGET_URL}" --runs "${RUNS}"
