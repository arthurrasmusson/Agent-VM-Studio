#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# vmfe + noca-studio host setup: standard libvirt/KVM/OVMF/TPM/virtiofsd deps,
# GTK3/WebKit2/SpiceClientGtk runtime for noca-studio, Looking Glass client,
# noca-studio/vmfe/noca binaries, and optional (--with-vgsp) Open-IOV vgsp-dkms.
set -euo pipefail
export PATH="/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
export DEBIAN_FRONTEND=noninteractive
ORIG_ARGS=("$@")
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"

WITH_VGSP=0
LOAD_VGSP=0
HOST_DRIVER="${VMFE_HOST_DRIVER:-nvidia}"
VGSP_VERSION="${VMFE_VGSP_VERSION:-}"
SKIP_PACKAGES=0
NO_HOST_VIDEO=0
DRY_RUN=0
GPU_BDF="${VMFE_GPU_BDF:-}"
NV_DRIVER="${VMFE_HOST_NVIDIA_DRIVER:-}"

while [ $# -gt 0 ]; do
  case "$1" in
    --with-vgsp) WITH_VGSP=1 ;;
    --load-vgsp) WITH_VGSP=1; LOAD_VGSP=1 ;;
    --host-driver) HOST_DRIVER="$2"; shift ;;
    --vgsp-version) VGSP_VERSION="$2"; WITH_VGSP=1; shift ;;
    --bdf) GPU_BDF="$2"; shift ;;
    --skip-packages) SKIP_PACKAGES=1 ;;
    --no-host-video) NO_HOST_VIDEO=1 ;;
    --dry-run) DRY_RUN=1 ;;
    -h|--help)
      echo "usage: vmfe-host-setup.sh [--with-vgsp] [--load-vgsp] [--host-driver nvidia|nvdriver|nouveau|none] [--vgsp-version X] [--bdf PCI] [--skip-packages] [--no-host-video] [--dry-run]"
      exit 0 ;;
    *) echo "unknown option: $1" >&2; exit 2 ;;
  esac
  shift
done
case "$HOST_DRIVER" in nvidia|nvdriver|nouveau|none) ;; *) echo "invalid --host-driver '$HOST_DRIVER'" >&2; exit 2 ;; esac
log() { echo "[vmfe-host-setup] $*"; }
run() { if [ "$DRY_RUN" = "1" ]; then echo "[dry-run] $*"; else "$@"; fi; }

HOST_VIDEO=1
{ [ "$NO_HOST_VIDEO" = "1" ] || [ "$HOST_DRIVER" = "none" ]; } && HOST_VIDEO=0

if [ "$DRY_RUN" = "1" ]; then
  cat <<EOF
[vmfe-host-setup] DRY RUN - no changes will be made
Host packages:       qemu-kvm libvirt-daemon-system libvirt-clients virtinst ovmf swtpm swtpm-tools virtiofsd xorriso genisoimage cloud-image-utils qemu-utils dnsmasq-base curl ca-certificates
Studio GUI runtime:  python3-gi gir1.2-gtk-3.0 gir1.2-webkit2-4.1 gir1.2-spiceclientgtk-3.0 xdotool x11-utils
Looking Glass:       use installed/prebuilt looking-glass-client or distro package (never build from source)
Binaries and assets: install noca-studio, vmfe, and noca into /usr/local/bin, desktop entry into /usr/local/share/applications, and guest/scripts/examples into /usr/local/lib/vmfe
Host directories:    /var/lib/libvirt/images/vmfe/{images,isos,templates,seeds,shares,vms,logs} and /run/vmfe
Host config:         /etc/vmfe/host.conf
Optional vGSP setup: $([ "$WITH_VGSP" = "1" ] && echo "ENABLED (vgsp-dkms ${VGSP_VERSION:-latest}, host_driver=${HOST_DRIVER}, host_video=${HOST_VIDEO}, vmfe-vgsp.service, load_now=${LOAD_VGSP})" || echo "not requested (pass --with-vgsp to install optional Open-IOV vgsp-dkms)")
EOF
  exit 0
fi

[ "$(id -u)" -eq 0 ] || exec sudo -- "$0" "${ORIG_ARGS[@]}"
TARGET_USER="${SUDO_USER:-root}"
TARGET_GROUP="$(id -gn "$TARGET_USER" 2>/dev/null || echo root)"
if command -v apt-get >/dev/null 2>&1; then
  PKG_MGR=apt
elif command -v dnf >/dev/null 2>&1; then
  PKG_MGR=dnf
else
  echo "need apt-get or dnf" >&2
  exit 1
fi

if [ "$SKIP_PACKAGES" != "1" ]; then
  log "installing host virtualization & NOCA Studio GUI dependencies ($PKG_MGR)"
  if [ "$PKG_MGR" = "apt" ]; then
    apt-get update -qq
    apt-get install -y -qq --no-install-recommends make qemu-kvm libvirt-daemon-system libvirt-clients virtinst ovmf swtpm swtpm-tools virtiofsd xorriso genisoimage cloud-image-utils qemu-utils dnsmasq-base curl ca-certificates || true
    apt-get install -y -qq --no-install-recommends python3-gi gir1.2-gtk-3.0 gir1.2-spiceclientgtk-3.0 xdotool x11-utils || true
    apt-get install -y -qq --no-install-recommends gir1.2-webkit2-4.1 || apt-get install -y -qq --no-install-recommends gir1.2-webkit2-4.0 || true
    apt-get install -y -qq "linux-headers-$(uname -r)" || true
    command -v looking-glass-client >/dev/null 2>&1 || apt-get install -y -qq looking-glass-client || log "warning: looking-glass-client package unavailable"
    apt-get install -y -qq virt-viewer || true
  else
    dnf install -y -q epel-release || true
    dnf install -y -q make libvirt libvirt-client virt-install qemu-kvm edk2-ovmf swtpm swtpm-tools virtiofsd xorriso genisoimage cloud-utils curl ca-certificates kernel-headers "kernel-devel-$(uname -r)" || true
    dnf install -y -q python3-gobject gtk3 webkit2gtk4.1 spice-gtk3 xdotool xorg-x11-utils virt-viewer || true
  fi
fi

log "enabling libvirt and default network"
run systemctl enable --now libvirtd >/dev/null 2>&1 || run systemctl enable --now virtqemud >/dev/null 2>&1 || true
run virsh net-start default >/dev/null 2>&1 || true
run virsh net-autostart default >/dev/null 2>&1 || true
for grp in libvirt kvm vfio docker; do
  if getent group "$grp" >/dev/null 2>&1 && id "$TARGET_USER" >/dev/null 2>&1; then
    run usermod -aG "$grp" "$TARGET_USER" || true
  fi
done

LG_CHANNEL="rc"
if command -v looking-glass-client >/dev/null 2>&1; then
  if [ "$TARGET_USER" != "root" ]; then
    LG_VER=$((su -s /bin/sh "$TARGET_USER" -c 'timeout 3 looking-glass-client -h' 2>&1 || true) | sed -n 's/.*Looking Glass (\([^)]*\)).*/\1/p' | head -1)
  else
    LG_VER=$((timeout 3 looking-glass-client -h 2>&1 || true) | sed -n 's/.*Looking Glass (\([^)]*\)).*/\1/p' | head -1)
  fi
  case "$LG_VER" in
    B8*rc*) LG_CHANNEL="rc" ;;
    B7-*-*) LG_CHANNEL="bleeding" ;;
    B7*) LG_CHANNEL="stable" ;;
    B6*) LG_CHANNEL="B6" ;;
    "") LG_CHANNEL="rc" ;;
    *) LG_CHANNEL="$LG_VER" ;;
  esac
  log "detected Looking Glass client build '${LG_VER:-unknown}' -> host artifact channel '${LG_CHANNEL}'"
fi

if [ "$WITH_VGSP" = "1" ]; then
  case "$HOST_DRIVER" in
    nvidia)
      if ! command -v nvidia-smi >/dev/null 2>&1 && ! modinfo nvidia >/dev/null 2>&1; then
        log "installing stock NVIDIA host driver"
        if command -v ubuntu-drivers >/dev/null 2>&1; then run ubuntu-drivers install || true
        elif [ "$PKG_MGR" = "apt" ]; then run apt-get install -y -qq "nvidia-driver-${NV_DRIVER:-570}-open" || run apt-get install -y -qq nvidia-driver-550-open || true
        elif [ "$PKG_MGR" = "dnf" ]; then run dnf install -y -q akmod-nvidia || true; fi
      else log "NVIDIA host driver already installed"; fi ;;
    nvdriver)
      if ! modinfo nvidia_rs >/dev/null 2>&1; then
        log "installing nvdriver (Rust clean-room NVIDIA host driver)"
        if [ "$PKG_MGR" = "apt" ]; then run apt-get install -y -qq build-essential git "linux-headers-$(uname -r)" || true
        else run dnf install -y -q gcc make git "kernel-devel-$(uname -r)" || true; fi
        command -v cargo >/dev/null 2>&1 || run bash -c 'curl -fsSL https://sh.rustup.rs | sh -s -- -y --profile minimal' || true
        rm -rf /opt/nvdriver
        run git clone --depth 1 https://github.com/nvdriver/nvdriver /opt/nvdriver || true
        [ -x /opt/nvdriver/install.sh ] && run bash -c 'cd /opt/nvdriver && AUTOLOAD=0 AUTO_TUNE=0 ./install.sh' || log "warning: nvdriver install did not complete"
      else log "nvdriver already installed"; fi ;;
    nouveau) log "using in-kernel nouveau" ;;
    none) log "host driver none selected: vgsp physical backend only" ;;
  esac

  log "resolving optional open-iov vgsp-dkms release ${VGSP_VERSION:-latest}"
  EXT=$([ "$PKG_MGR" = "apt" ] && echo ".deb" || echo ".noarch.rpm")
  API="https://api.github.com/repos/arthurrasmusson/open-iov/releases/${VGSP_VERSION:+tags/${VGSP_VERSION}}"
  [ -n "$VGSP_VERSION" ] || API="https://api.github.com/repos/arthurrasmusson/open-iov/releases/latest"
  REL_JSON=$(curl -fsSL -H "User-Agent: vmfe" "$API")
  PKG_URL=$(printf '%s\n' "$REL_JSON" | grep -oE "https://[^\"]+dkms[^\"]*\\${EXT}\"" | tr -d '"' | head -1)
  SHA_URL="${PKG_URL}.sha256"
  [ -n "$PKG_URL" ] || { echo "no vgsp DKMS package (${EXT}) found in open-iov release" >&2; exit 1; }
  PKG_NAME=$(basename "$PKG_URL")
  CACHE_DIR="${VMFE_CACHE:-/var/cache/vmfe}"
  mkdir -p "$CACHE_DIR"
  VGSP_PKG="${CACHE_DIR}/${PKG_NAME}"
  curl -fsSL -H "User-Agent: vmfe" "$PKG_URL" -o "$VGSP_PKG"
  WANT_SHA=$(curl -fsSL -H "User-Agent: vmfe" "$SHA_URL" | grep -oE '[0-9a-fA-F]{64}' | head -1 | tr 'A-F' 'a-f')
  GOT_SHA=$(sha256sum "$VGSP_PKG" | awk '{print $1}')
  [ "$WANT_SHA" = "$GOT_SHA" ] || { echo "sha256 mismatch for ${PKG_NAME}: got ${GOT_SHA}, want ${WANT_SHA}" >&2; exit 1; }
  log "installing verified vgsp-dkms (${PKG_NAME})"
  if [ "$PKG_MGR" = "apt" ]; then run apt-get install -y -qq "$VGSP_PKG"; else run dnf install -y -q "$VGSP_PKG"; fi
  (dkms status vgsp 2>/dev/null || true) | grep -qE 'installed|built' || log "warning: dkms status vgsp not installed; check kernel headers"
fi

log "installing vmfe & noca-studio assets and Go binaries"
VMFE_LIB=/usr/local/lib/vmfe
run install -d -m 0755 "$VMFE_LIB"
run rm -rf "$VMFE_LIB/guest" "$VMFE_LIB/scripts" "$VMFE_LIB/examples"
run cp -a "$REPO_ROOT/guest" "$REPO_ROOT/scripts" "$VMFE_LIB/"
run rm -rf "$VMFE_LIB/guest/vmfe-guest/target"
if [ -d "$REPO_ROOT/examples/vmfe" ]; then
  run install -d -m 0755 "$VMFE_LIB/examples"
  run cp -a "$REPO_ROOT/examples/vmfe" "$VMFE_LIB/examples/vmfe"
fi
run install -m 0755 "$SCRIPT_DIR/vmfe-vgsp-boot.sh" "$VMFE_LIB/vmfe-vgsp-boot.sh"
for bin_name in noca-studio vmfe noca; do
  if [ -x "$REPO_ROOT/bin/$bin_name" ]; then
    run install -m 0755 "$REPO_ROOT/bin/$bin_name" "/usr/local/bin/$bin_name"
  fi
done
if [ -f "$REPO_ROOT/desktop/noca-studio.desktop" ] && [ -f "$REPO_ROOT/desktop/noca-studio.svg" ]; then
  run install -d -m 0755 /usr/local/share/applications /usr/local/share/icons/hicolor/scalable/apps
  run install -m 0644 "$REPO_ROOT/desktop/noca-studio.svg" /usr/local/share/icons/hicolor/scalable/apps/noca-studio.svg
  run install -m 0644 "$REPO_ROOT/desktop/noca-studio.desktop" /usr/local/share/applications/noca-studio.desktop
fi

log "creating host data directories and /etc/vmfe/host.conf"
run install -d -m 0755 -o "$TARGET_USER" -g "$TARGET_GROUP" /var/lib/libvirt/images/vmfe /var/lib/libvirt/images/vmfe/{images,isos,templates,seeds,shares,vms,logs}
run install -d -m 0777 /run/vmfe
run install -d -m 0755 /etc/vmfe
if [ "$WITH_VGSP" = "1" ] || [ ! -f /etc/vmfe/host.conf ]; then
  {
    echo "VMFE_LG_CHANNEL='${LG_CHANNEL}'"
    if [ "$WITH_VGSP" = "1" ]; then
      echo "VMFE_HOST_DRIVER='${HOST_DRIVER}'"
      echo "VMFE_HOST_VIDEO='${HOST_VIDEO}'"
      echo "VMFE_HOST_VRAM_MB='2048'"
      [ -z "$GPU_BDF" ] || echo "VMFE_GPU_BDF='${GPU_BDF}'"
    fi
  } > /etc/vmfe/host.conf
else
  if grep -q '^VMFE_LG_CHANNEL=' /etc/vmfe/host.conf 2>/dev/null; then
    sed -i "s|^VMFE_LG_CHANNEL=.*|VMFE_LG_CHANNEL='${LG_CHANNEL}'|" /etc/vmfe/host.conf
  else
    echo "VMFE_LG_CHANNEL='${LG_CHANNEL}'" >> /etc/vmfe/host.conf
  fi
fi

if [ "$WITH_VGSP" = "1" ]; then
  log "installing and enabling optional vmfe-vgsp.service"
  run install -m 0644 "$SCRIPT_DIR/vmfe-vgsp.service" /etc/systemd/system/vmfe-vgsp.service
  run systemctl daemon-reload
  run systemctl enable vmfe-vgsp.service >/dev/null 2>&1 || true
  if [ "$LOAD_VGSP" = "1" ]; then
    log "activating Open-IOV vgsp.ko immediately via vmfe-vgsp-boot.sh"
    BOOT_ARGS=(--host-driver "$HOST_DRIVER")
    [ -z "$GPU_BDF" ] || BOOT_ARGS+=(--bdf "$GPU_BDF")
    [ "$NO_HOST_VIDEO" != "1" ] || BOOT_ARGS+=(--no-host-video)
    run "$VMFE_LIB/vmfe-vgsp-boot.sh" "${BOOT_ARGS[@]}"
  fi
fi

log "host setup complete (Looking Glass channel ${LG_CHANNEL}, vgsp=${WITH_VGSP})"
cat <<EOF
Next steps:
  1. Re-login (or run 'newgrp libvirt') so libvirt/kvm group membership takes effect.
  2. vmfe doctor && vmfe info
  3. Build a VM:
       vmfe build -f examples/vmfe/VMfile.linux-microvm --start          # fast CPU microVM
       vmfe build -f examples/vmfe/VMfile.linux-desktop --start          # Ubuntu XFCE4 desktop (add --gpu vgsp:2g for vGSP)
       vmfe build -f examples/vmfe/VMfile.windows-desktop --iso /path/to/win10.iso --install
  4. Launch NOCA Studio:
       noca-studio
EOF
