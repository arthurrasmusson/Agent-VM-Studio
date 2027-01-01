#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# vmfe Linux guest provisioning (first boot via cloud-init).
set -euo pipefail

LOG=/var/log/vmfe-provision.log
STATUS=/run/vmfe-provision.status
exec > >(tee -a "$LOG") 2>&1
mkdir -p /run /var/log /etc/vmfe

# shellcheck disable=SC1091
[ -f /etc/vmfe/provision.env ] && . /etc/vmfe/provision.env

finish() {
  local rc=$?
  if [ "$rc" -eq 0 ]; then
    echo ok > "$STATUS"
  else
    echo "failed:${rc}" > "$STATUS"
  fi
}
trap finish EXIT

log() { echo "[vmfe-provision] $*"; }
have() { command -v "$1" >/dev/null 2>&1; }

VMFE_DRIVER="${VMFE_DRIVER:-none}"
VMFE_DRIVER_VERSION="${VMFE_DRIVER_VERSION:-}"
VMFE_DESKTOP="${VMFE_DESKTOP:-}"
VMFE_KERNEL="${VMFE_KERNEL:-}"
VMFE_DOCKER="${VMFE_DOCKER:-0}"
VMFE_DOCKER_IMAGES="${VMFE_DOCKER_IMAGES:-}"
VMFE_MICROVM="${VMFE_MICROVM:-0}"
VMFE_SHARE_TAG="${VMFE_SHARE_TAG:-vmfe}"
VMFE_SHARE_TARGET="${VMFE_SHARE_TARGET:-/mnt/vmfe}"
VMFE_USER="${VMFE_USER:-ubuntu}"
export DEBIAN_FRONTEND=noninteractive

pkg_install() {
  if have apt-get; then
    apt-get -o Acquire::Check-Date=false install -y -qq --no-install-recommends "$@"
  elif have dnf; then
    dnf install -y -q "$@"
  else
    log "warning: unknown package manager; skipping install of $*"
  fi
}

if have apt-get; then
  apt-get -o Acquire::Check-Date=false update -qq
fi

BASE_PKGS=(qemu-guest-agent curl ca-certificates tar)
if [ "$VMFE_MICROVM" != "1" ]; then
  BASE_PKGS+=(spice-vdagent)
fi
pkg_install "${BASE_PKGS[@]}"
if have systemctl; then
  systemctl enable --now qemu-guest-agent >/dev/null 2>&1 || true
fi

if [ -n "$VMFE_SHARE_TAG" ] && [ -n "$VMFE_SHARE_TARGET" ]; then
  log "configuring virtio-fs share tag '$VMFE_SHARE_TAG' at $VMFE_SHARE_TARGET"
  mkdir -p "$VMFE_SHARE_TARGET"
  modprobe virtiofs 2>/dev/null || true
  if ! grep -qs " $VMFE_SHARE_TARGET virtiofs " /etc/fstab; then
    echo "$VMFE_SHARE_TAG $VMFE_SHARE_TARGET virtiofs defaults,nofail,x-systemd.device-timeout=3 0 0" >> /etc/fstab
  fi
  mountpoint -q "$VMFE_SHARE_TARGET" || mount -t virtiofs "$VMFE_SHARE_TAG" "$VMFE_SHARE_TARGET" || log "warning: virtiofs mount failed"
fi

if [ -n "$VMFE_KERNEL" ] && [ "$VMFE_KERNEL" != "$(uname -r)" ]; then
  log "installing requested guest kernel $VMFE_KERNEL"
  if have apt-get; then
    pkg_install "linux-image-${VMFE_KERNEL}" "linux-headers-${VMFE_KERNEL}"
    if have update-grub && [ -f /etc/default/grub ]; then
      sed -i "s|^GRUB_DEFAULT=.*|GRUB_DEFAULT=\"Advanced options for Ubuntu>Ubuntu, with Linux ${VMFE_KERNEL}\"|" /etc/default/grub
      update-grub
    fi
  elif have dnf; then
    pkg_install "kernel-${VMFE_KERNEL}" "kernel-devel-${VMFE_KERNEL}" "kernel-headers-${VMFE_KERNEL}"
    have grubby && grubby --set-default "/boot/vmlinuz-${VMFE_KERNEL}"
  fi
fi

if [ "$VMFE_DOCKER" = "1" ]; then
  log "installing Docker"
  if have apt-get; then
    pkg_install docker.io
  elif have dnf; then
    pkg_install docker
  fi
  have systemctl && { systemctl enable --now docker >/dev/null 2>&1 || true; }
  id "$VMFE_USER" >/dev/null 2>&1 && usermod -aG docker "$VMFE_USER" || true
  for _ in $(seq 1 30); do
    docker info >/dev/null 2>&1 && break
    sleep 1
  done
  for img in $VMFE_DOCKER_IMAGES; do
    log "pulling docker image $img"
    docker image inspect "$img" >/dev/null 2>&1 || docker pull "$img" || log "warning: pull failed for $img"
  done
fi

log "configuring guest GPU driver: $VMFE_DRIVER ${VMFE_DRIVER_VERSION}"
case "$VMFE_DRIVER" in
  none|"")
    log "driver none: skipping"
    ;;
  nouveau)
    for m in nvidia_drm nvidia_modeset nvidia_uvm nvidia; do
      modprobe -r "$m" 2>/dev/null || true
    done
    mkdir -p /etc/modprobe.d
    printf 'blacklist nvidia\nblacklist nvidia_drm\nblacklist nvidia_modeset\nblacklist nvidia_uvm\n' > /etc/modprobe.d/99-vmfe-nouveau.conf
    modprobe nouveau || true
    ;;
  nvidia)
    mkdir -p /etc/modprobe.d
    if [ "${VMFE_GPU_BACKEND:-vgsp}" = "vgpu_rs" ]; then
      rm -f /etc/modprobe.d/nvidia-vgsp.conf
    else
      cat > /etc/modprobe.d/nvidia-vgsp.conf <<'NVEOF'
options nvidia NVreg_RegistryDwords="RMInstLoc=0xAAAAAAAA;RMInstLoc2=0xAAAAAAAA;RMInstLoc3=0xAAAAAAAA"
options nvidia_uvm uvm_disable_hmm=1
NVEOF
    fi
    if have nvidia-smi && nvidia-smi >/dev/null 2>&1; then
      log "NVIDIA guest driver already active"
    else
      ver="${VMFE_DRIVER_VERSION:-570.144}"
      major="${ver%%.*}"
      arch="$(uname -m)"
      installed=0
      if [ "$arch" = "x86_64" ] && [ -n "$ver" ]; then
        if have apt-get; then
          pkg_install build-essential "linux-headers-$(uname -r)" pkg-config libglvnd-dev || true
        elif have dnf; then
          pkg_install gcc make "kernel-devel-$(uname -r)" || true
        fi
        runfile="/tmp/NVIDIA-Linux-x86_64-${ver}.run"
        url="https://us.download.nvidia.com/XFree86/Linux-x86_64/${ver}/NVIDIA-Linux-x86_64-${ver}.run"
        log "downloading NVIDIA OpenRM ${ver} from ${url}"
        if curl -fsSL --retry 3 --connect-timeout 20 -o "$runfile" "$url"; then
          chmod +x "$runfile"
          if "$runfile" --silent --no-questions --ui=none -m=kernel-open --no-nouveau-check --no-x-check --no-kernel-module-source; then
            installed=1
            log "NVIDIA OpenRM ${ver} installed"
          else
            log "warning: NVIDIA runfile ${ver} failed; falling back to distro packages"
          fi
          rm -f "$runfile"
        fi
      fi
      if [ "$installed" != "1" ]; then
        if have apt-get; then
          if [ -n "$major" ]; then
            pkg_install "nvidia-driver-${major}-open" 2>/dev/null || { have ubuntu-drivers && ubuntu-drivers autoinstall || true; }
          elif have ubuntu-drivers; then
            ubuntu-drivers autoinstall || true
          else
            pkg_install nvidia-driver-570-open || pkg_install nvidia-driver-550-open || true
          fi
        elif have dnf; then
          pkg_install akmod-nvidia || true
        fi
      fi
      have update-initramfs && update-initramfs -u >/dev/null 2>&1 || true
    fi
    ;;
  nvdriver)
    log "installing nvdriver (Rust clean-room Linux kernel driver)"
    if have apt-get; then
      pkg_install build-essential "linux-headers-$(uname -r)" git
    elif have dnf; then
      pkg_install gcc make "kernel-devel-$(uname -r)" git
    fi
    if ! have cargo; then
      curl -fsSL https://sh.rustup.rs | sh -s -- -y --profile minimal
      export PATH="$HOME/.cargo/bin:$PATH"
    fi
    URL=$(curl -fsSL https://api.github.com/repos/nvdriver/nvdriver/releases/latest | grep -o 'https://[^"]*nvdriver-dkms-[^"]*\.tar\.gz' | head -1 || true)
    rm -rf /opt/nvdriver-src
    mkdir -p /opt/nvdriver-src
    if [ -n "$URL" ]; then
      curl -fsSL "$URL" -o /tmp/nvdriver.tar.gz && tar -xzf /tmp/nvdriver.tar.gz -C /opt/nvdriver-src --strip-components=1
    else
      git clone --depth 1 https://github.com/nvdriver/nvdriver /opt/nvdriver-src
    fi
    (cd /opt/nvdriver-src && AUTOLOAD=0 AUTO_TUNE=0 ./install.sh) || log "warning: nvdriver install failed"
    ;;
  *)
    log "warning: unsupported Linux guest driver '$VMFE_DRIVER'"
    ;;
esac

if [ -n "$VMFE_DESKTOP" ] && [ "$VMFE_DESKTOP" != "none" ] && [ "$VMFE_DESKTOP" != "0" ]; then
  log "installing Linux graphical desktop ($VMFE_DESKTOP)"
  if have apt-get; then
    pkg_install xorg xfce4 xfce4-terminal lightdm lightdm-gtk-greeter dbus-x11 spice-vdagent mesa-utils
    mkdir -p /etc/lightdm/lightdm.conf.d /etc/X11/xorg.conf.d /etc/xdg/xfce4/xfconf/xfce-perchannel-xml
    cat > /etc/X11/xorg.conf.d/10-vmfe-nodpms.conf <<'XEOF'
Section "ServerFlags"
    Option "BlankTime" "0"
    Option "StandbyTime" "0"
    Option "SuspendTime" "0"
    Option "OffTime" "0"
EndSection
XEOF
    cat > /etc/xdg/xfce4/xfconf/xfce-perchannel-xml/xfce4-power-manager.xml <<'PEOF'
<?xml version="1.0" encoding="UTF-8"?>
<channel name="xfce4-power-manager" version="1.0">
  <property name="xfce4-power-manager" type="empty">
    <property name="dpms-enabled" type="bool" value="false"/>
    <property name="blank-on-ac" type="int" value="0"/>
  </property>
</channel>
PEOF
    cat > /etc/lightdm/lightdm.conf.d/50-vmfe-autologin.conf <<EOF
[Seat:*]
autologin-user=${VMFE_USER}
autologin-user-timeout=0
user-session=xfce
EOF
    if have systemctl; then
      systemctl set-default graphical.target >/dev/null 2>&1 || true
      systemctl enable lightdm >/dev/null 2>&1 || true
    fi
  elif have dnf; then
    pkg_install @xfce-desktop-environment lightdm lightdm-gtk spice-vdagent mesa-demos || true
    have systemctl && systemctl set-default graphical.target && systemctl enable lightdm || true
  fi
fi

log "provisioning complete"
echo ok > "$STATUS"
trap - EXIT
