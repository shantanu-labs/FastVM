#!/usr/bin/env bash
set -euo pipefail

DEST_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)/assets"
mkdir -p "${DEST_DIR}"

echo "==> Downloading test kernel (vmlinux) and rootfs into ${DEST_DIR}..."

ARCH="$(uname -m)"
if [ "${ARCH}" = "arm64" ]; then
    ARCH="aarch64"
elif [ "${ARCH}" != "x86_64" ] && [ "${ARCH}" != "aarch64" ]; then
    ARCH="x86_64"
fi

if [ "$(uname -s)" = "Darwin" ] && [ "${ARCH}" = "aarch64" ]; then
    # Apple Virtualization.framework requires virtio-pci + virtio-blk + virtio-vsock built-in.
    # Extract Kata Containers' official Linux 6.1.62 ARM64 microVM kernel.
    KATA_URL="https://github.com/kata-containers/kata-containers/releases/download/3.12.0/kata-static-3.12.0-arm64.tar.xz"
    echo "Fetching Apple Silicon VZ-compatible Linux 6.1.62 ARM64 kernel from Kata Containers..."
    TMP_KATA="$(mktemp -d)"
    curl -fsSL "${KATA_URL}" -o "${TMP_KATA}/kata.tar.xz"
    tar -xOf "${TMP_KATA}/kata.tar.xz" ./opt/kata/share/kata-containers/vmlinuz-6.1.62-140 > "${TMP_KATA}/vmlinuz"
    (gzip -dc "${TMP_KATA}/vmlinuz" > "${DEST_DIR}/vmlinux" 2>/dev/null || cp "${TMP_KATA}/vmlinuz" "${DEST_DIR}/vmlinux")
    rm -rf "${TMP_KATA}"
else
    # Download Firecracker CI pre-built vmlinux 5.10 kernel for Linux KVM
    KERNEL_URL="https://s3.amazonaws.com/spec.ccfc.min/firecracker-ci/v1.7/${ARCH}/vmlinux-5.10.209"
    echo "Fetching kernel: ${KERNEL_URL}..."
    curl -fsSL "${KERNEL_URL}" -o "${DEST_DIR}/vmlinux"
fi

# Download minimal Ubuntu/Alpine rootfs
ROOTFS_URL="https://s3.amazonaws.com/spec.ccfc.min/firecracker-ci/v1.7/${ARCH}/ubuntu-22.04.ext4"
echo "Fetching rootfs: ${ROOTFS_URL}..."
curl -fsSL "${ROOTFS_URL}" -o "${DEST_DIR}/rootfs.ext4"

echo "✓ Assets downloaded successfully to ${DEST_DIR}"
ls -lh "${DEST_DIR}"
