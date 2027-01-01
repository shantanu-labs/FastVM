#!/usr/bin/env bash
# ==============================================================================
# OpenHands Podcast Highlight Clipping Pipeline Benchmark (FastVM vs Docker)
# ==============================================================================
# Executes the 5-stage workflow defined in:
#   /Users/shantanuroy/Projects/openhands/podcast_work/AGENTS.md
# across:
#   1. OpenHands DockerRuntime (Container boundary, sequential 5-clip ffmpeg)
#   2. OpenHands + FastVMRuntime (Single warm Firecracker MicroVM)
#   3. OpenHands + FastVMRuntime.branch() (5 parallel Firecracker MicroVM branches)
#
# Usage:
#   ./scripts/benchmark-podcast-openhands.sh --provision-gcp
# ==============================================================================

set -euo pipefail

PROVISION_GCP=false
GCP_ZONE="${GCP_ZONE:-us-central1-a}"
GCP_MACHINE_TYPE="${GCP_MACHINE_TYPE:-n2-standard-4}"
GCP_INSTANCE_NAME="${GCP_INSTANCE_NAME:-airbox-podcast-bench-$(date +%s)}"
PODCAST_WORK_DIR="/Users/shantanuroy/Projects/openhands/podcast_work"

while [[ $# -gt 0 ]]; do
  case "$1" in
    --provision-gcp)
      PROVISION_GCP=true
      shift
      ;;
    --zone)
      GCP_ZONE="$2"
      shift 2
      ;;
    --output-dir)
      PODCAST_WORK_DIR="$2"
      shift 2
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

  TARBALL="$(mktemp /tmp/airbox-podcast-XXXXXX.tar.gz)"
  COPYFILE_DISABLE=1 tar --exclude='.git' --exclude='assets' --exclude='bin' --exclude='hidden' -czf "${TARBALL}" -C "${REPO_ROOT}" .

  gcloud compute scp "${TARBALL}" "${GCP_INSTANCE_NAME}:/tmp/airbox-podcast.tar.gz" --zone="${GCP_ZONE}" --quiet
  rm -f "${TARBALL}"

  gcloud compute ssh "${GCP_INSTANCE_NAME}" --zone="${GCP_ZONE}" --quiet --command="
    set -euo pipefail
    export DEBIAN_FRONTEND=noninteractive LC_ALL=C.UTF-8 LANG=C.UTF-8
    mkdir -p ~/airbox /tmp/podcast_out && tar -xzf /tmp/airbox-podcast.tar.gz -C ~/airbox 2>/dev/null
    cd ~/airbox
    chmod +x scripts/*.sh
    ./scripts/benchmark-podcast-openhands.sh --output-dir /tmp/podcast_out
  "

  if [[ -d "${PODCAST_WORK_DIR}" ]]; then
    echo "==> Copying generated podcast transcripts & highlight summary back to ${PODCAST_WORK_DIR}..."
    gcloud compute scp "${GCP_INSTANCE_NAME}:/tmp/podcast_out/transcript.json" "${PODCAST_WORK_DIR}/transcript.json" --zone="${GCP_ZONE}" --quiet || true
    gcloud compute scp "${GCP_INSTANCE_NAME}:/tmp/podcast_out/selected_clips.json" "${PODCAST_WORK_DIR}/selected_clips.json" --zone="${GCP_ZONE}" --quiet || true
    gcloud compute scp "${GCP_INSTANCE_NAME}:/tmp/podcast_out/highlights_summary.md" "${PODCAST_WORK_DIR}/highlights_summary.md" --zone="${GCP_ZONE}" --quiet || true
    mkdir -p "${PODCAST_WORK_DIR}/clips"
    gcloud compute scp --recurse "${GCP_INSTANCE_NAME}:/tmp/oh_docker_podcast_workspace/clips/*" "${PODCAST_WORK_DIR}/clips/" --zone="${GCP_ZONE}" --quiet || true
    echo "✓ Saved transcript.json, selected_clips.json, highlights_summary.md, and clips/clip_01..05.mp4 in ${PODCAST_WORK_DIR}"
  fi
  exit 0
fi

# ------------------------------------------------------------------------------
# Native Linux KVM Host Execution
# ------------------------------------------------------------------------------
export DEBIAN_FRONTEND=noninteractive LC_ALL=C.UTF-8 LANG=C.UTF-8

echo "==> [1/5] Installing host dependencies (Go, Firecracker, Docker)..."
sudo -E apt-get update -qq
sudo -E apt-get install -y -qq apt-transport-https ca-certificates curl gnupg make psmisc docker.io wget jq e2fsprogs python3 xz-utils >/dev/null
sudo chmod 666 /var/run/docker.sock 2>/dev/null || true
sudo mount -o remount,size=6G /dev/shm 2>/dev/null || true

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

if [[ ! -f /tmp/ffmpeg-static/ffmpeg ]]; then
  echo "==> Downloading static ffmpeg + ffprobe (amd64)..."
  mkdir -p /tmp/ffmpeg-static
  wget -q https://johnvansickle.com/ffmpeg/releases/ffmpeg-release-amd64-static.tar.xz -O /tmp/ffmpeg.tar.xz
  tar -xJf /tmp/ffmpeg.tar.xz --strip-components=1 -C /tmp/ffmpeg-static
  sudo cp /tmp/ffmpeg-static/ffmpeg /usr/local/bin/ffmpeg
  sudo cp /tmp/ffmpeg-static/ffprobe /usr/local/bin/ffprobe
  sudo chmod +x /usr/local/bin/ffmpeg /usr/local/bin/ffprobe
fi

echo "==> [2/5] Generating 500-second H.264/AAC source podcast video (/tmp/episode.mp4)..."
/usr/local/bin/ffmpeg -y -hide_banner -loglevel error \
  -f lavfi -i "testsrc=duration=500:size=320x180:rate=15" \
  -f lavfi -i "sine=frequency=440:duration=500" \
  -c:v libx264 -preset ultrafast -pix_fmt yuv420p \
  -c:a aac -b:a 64k \
  /tmp/episode.mp4

echo "==> [3/5] Building Airbox and injecting /sbin/agent-init into rootfs..."
make build >/dev/null

echo "==> [4/5] Installing static ffmpeg + ffprobe and /workspace/episode.mp4 into Firecracker rootfs & Docker image..."

# Expand rootfs.ext4 to 650M so static ffmpeg + ffprobe + episode.mp4 fit comfortably
truncate -s 650M assets/rootfs.ext4
e2fsck -fy assets/rootfs.ext4 >/dev/null 2>&1 || true
resize2fs assets/rootfs.ext4 >/dev/null 2>&1 || true

MNT_DIR=$(mktemp -d /tmp/airbox-podcast-mnt.XXXXXX)
sudo mount -o loop assets/rootfs.ext4 "${MNT_DIR}"
sudo cp /tmp/ffmpeg-static/ffmpeg "${MNT_DIR}/usr/local/bin/ffmpeg"
sudo cp /tmp/ffmpeg-static/ffprobe "${MNT_DIR}/usr/local/bin/ffprobe"
sudo chmod +x "${MNT_DIR}/usr/local/bin/ffmpeg" "${MNT_DIR}/usr/local/bin/ffprobe"
sudo ln -sf /usr/local/bin/ffmpeg "${MNT_DIR}/usr/bin/ffmpeg"
sudo ln -sf /usr/local/bin/ffprobe "${MNT_DIR}/usr/bin/ffprobe"
sudo mkdir -p "${MNT_DIR}/workspace/clips"
sudo cp /tmp/episode.mp4 "${MNT_DIR}/workspace/episode.mp4"
sudo sync

# Import the exact same rootfs into Docker so DockerRuntime and Firecracker share identical userland & ffmpeg binaries
sudo tar -C "${MNT_DIR}" -c . | docker import - airbox-podcast-ffmpeg:latest >/dev/null

sudo umount "${MNT_DIR}"
rmdir "${MNT_DIR}"

echo "==> Pre-warming 8 Firecracker MicroVMs..."

cleanup_linux() {
  sudo killall -9 -q airboxd firecracker 2>/dev/null || true
}
trap cleanup_linux EXIT

sudo ./bin/airboxd --port 8080 --kernel assets/vmlinux --rootfs assets/rootfs.ext4 --warm-pool-size 8 >/tmp/airbox-podcast.log 2>&1 &
for _ in {1..30}; do
  if curl -sf http://localhost:8080/healthz >/dev/null 2>&1; then
    break
  fi
  sleep 1
done

echo "==> [5/5] Executing OpenHands Podcast Clipping Pipeline Benchmark..."
python3 integrations/openhands/examples/podcast_pipeline_benchmark.py \
  --url http://localhost:8080 \
  --docker-image airbox-podcast-ffmpeg:latest \
  --host-media /tmp/episode.mp4 \
  --output-dir "${PODCAST_WORK_DIR}"
