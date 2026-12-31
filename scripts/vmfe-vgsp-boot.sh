#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Optional boot-time helper for Open-IOV vgsp.ko (physical backend) + host accelerator driver.
set -euo pipefail
export PATH="/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
CONF=/etc/vmfe/host.conf
DRY_RUN=0
DRIVER="${VMFE_HOST_DRIVER:-}"
BDF_OVERRIDE="${VMFE_GPU_BDF:-}"
VRAM_MB="${VMFE_HOST_VRAM_MB:-2048}"
HOST_VIDEO="${VMFE_HOST_VIDEO:-}"
NO_HOST_VIDEO=0

while [ $# -gt 0 ]; do
  case "$1" in
    --dry-run) DRY_RUN=1 ;;
    --host-driver) DRIVER="$2"; shift ;;
    --bdf) BDF_OVERRIDE="$2"; shift ;;
    --host-vram-mb) VRAM_MB="$2"; shift ;;
    --no-host-video) NO_HOST_VIDEO=1 ;;
    -h|--help)
      echo "usage: vmfe-vgsp-boot.sh [--dry-run] [--host-driver nvidia|nvdriver|nouveau|none] [--bdf PCI] [--host-vram-mb N] [--no-host-video]"
      exit 0 ;;
    *) echo "unknown option: $1" >&2; exit 2 ;;
  esac
  shift
done

# shellcheck disable=SC1090
[ -f "$CONF" ] && . "$CONF"
DRIVER="${DRIVER:-${VMFE_HOST_DRIVER:-nvidia}}"
BDF_OVERRIDE="${BDF_OVERRIDE:-${VMFE_GPU_BDF:-}}"
VRAM_MB="${VRAM_MB:-2048}"
HOST_VIDEO="${HOST_VIDEO:-${VMFE_HOST_VIDEO:-}}"
log() { echo "[vmfe-vgsp] $*"; }
run() { if [ "$DRY_RUN" = "1" ]; then echo "[dry-run] $*"; else "$@"; fi; }
rmcall() {
  local n="$1"
  if [ "$DRY_RUN" = "1" ]; then echo "[dry-run] write ${n} to gsp-phys-rm-call"; return 0; fi
  if [ -w /sys/kernel/debug/vgsp/gsp-phys-rm-call ]; then
    echo "$n" > /sys/kernel/debug/vgsp/gsp-phys-rm-call
  else
    echo "$n" > /sys/module/vgsp/parameters/gsp_phys_rmcall_trigger
  fi
}

if [ "$DRY_RUN" != "1" ] && [ "$(id -u)" -ne 0 ]; then
  echo "vmfe-vgsp-boot: must run as root" >&2
  exit 1
fi
if [ -d /sys/module/vgsp ]; then
  log "vgsp already loaded"
  exit 0
fi
if [ -n "$BDF_OVERRIDE" ]; then
  BDF="$BDF_OVERRIDE"
else
  BDF=$(lspci -Dnn -d 10de: 2>/dev/null | grep -E 'VGA compatible controller|3D controller' | head -1 | awk '{print $1}' || true)
fi
if [ -z "$BDF" ]; then
  log "no NVIDIA GPU found (set VMFE_GPU_BDF)"
  exit 1
fi
DEVICE_HEX=$(lspci -Dn -s "$BDF" 2>/dev/null | awk '{print $3}' | cut -d: -f2)
log "physical GPU $BDF device 10de:$DEVICE_HEX"
DEV_INT=$((16#${DEVICE_HEX:-0}))
if [ "$DEV_INT" -ge $((0x1600)) ] && [ "$DEV_INT" -le $((0x1FFF)) ]; then ARCH=tu102
elif [ "$DEV_INT" -ge $((0x2000)) ] && [ "$DEV_INT" -le $((0x25FF)) ]; then ARCH=ga102
elif [ "$DEV_INT" -ge $((0x2B00)) ]; then ARCH=gb202
else ARCH=ad102; fi

FW="nvidia/${ARCH}/gsp/gsp-570.144.bin"
if [ ! -e "/lib/firmware/${FW}" ]; then
  FW=$(ls /lib/firmware/nvidia/${ARCH}*/gsp/gsp-*.bin 2>/dev/null | head -1 | sed 's|^/lib/firmware/||' || true)
fi
if [ -z "$FW" ]; then
  log "warning: no GSP firmware found for ${ARCH}"
  FW="nvidia/${ARCH}/gsp/gsp-570.144.bin"
fi
if [ -z "$HOST_VIDEO" ]; then
  if [ "$DRIVER" != "none" ]; then HOST_VIDEO=1; else HOST_VIDEO=0; fi
fi
if [ "$NO_HOST_VIDEO" = "1" ]; then HOST_VIDEO=0; fi

PARAMS=(gsp_phys_gpu=1 gsp_phys_hazard_ack=1 gsp_phys_boot=1 gsp_phys_nocat=1 "gsp_phys_fw=${FW}"
        gsp_phys_guest_mem=1 gsp_phys_gr_forward=1 cuda_bridge=0
        gsp_phys_rmcall_engine=1 gsp_phys_rmcall_golden=1 gsp_phys_rmcall_gr_promote=35
        gsp_phys_rmcall_fwclient_mask=0xE3F gsp_phys_rmcall_vas_shared=1 gsp_phys_rmcall_srv_ctxcommit=0
        gsp_phys_rmcall_gr_qmdwin=1 gsp_phys_rmcall_gr_shadow_win0=1 gsp_phys_rmcall_gr_lmem_en=1
        gsp_phys_rmcall_gr_skedrec=1 gsp_phys_rmcall_gr_inst_sys=1 gsp_phys_rmcall_gr_r1_first=1
        gsp_phys_gddr6_vram=1 gsp_phys_perf_boost=1
        gsp_phys_verbatim_gl=2 gsp_phys_verbatim_ce=1 gsp_phys_verbatim_cuda=1 gsp_phys_verbatim_grwd=3
        bar1_mmu=1 "gsp_phys_bdf=${BDF}")
if [ "$ARCH" = "tu102" ]; then
  PARAMS+=(vdisp_display_fuse=1 vdisp_pci_dev=0x1e81 vdisp_pci_subdev=0x13a0)
fi
if [ "$HOST_VIDEO" = "1" ]; then
  PARAMS+=(vgsp_host_video=1 "vgsp_host_vram_mb=${VRAM_MB}" vgsp_host_disp_passthrough=1)
else
  PARAMS+=(vgsp_host_video=0)
fi

if [ -e "/sys/bus/pci/devices/${BDF}/driver" ]; then
  CUR_DRV=$(basename "$(readlink -f "/sys/bus/pci/devices/${BDF}/driver")")
  if [ "$CUR_DRV" = "nvidia" ]; then
    run systemctl stop nvidia-persistenced 2>/dev/null || true
  fi
  log "unbinding physical GPU $BDF from $CUR_DRV"
  run sh -c "echo '${BDF}' > /sys/bus/pci/drivers/${CUR_DRV}/unbind"
fi
if [ "$DRY_RUN" != "1" ] && ! modinfo vgsp >/dev/null 2>&1; then
  log "vgsp.ko not installed; run \`vmfe host-setup --with-vgsp\`"
  exit 1
fi

log "loading vgsp.ko (arch=${ARCH}, host_driver=${DRIVER}, host_video=${HOST_VIDEO})"
run modprobe vfio || true
run modprobe vfio_iommu_type1 || true
run modprobe mdev || true
run modprobe vgsp "${PARAMS[@]}"

if [ "$DRY_RUN" != "1" ]; then
  log "waiting for physical GSP-RM init (rm_init_done=1)"
  STATE=/sys/kernel/debug/vgsp/gsp-phys-state
  ready=0
  for _ in $(seq 1 120); do
    if [ -r "$STATE" ] && grep -q 'rm_init_done=1' "$STATE" 2>/dev/null; then ready=1; break; fi
    sleep 1
  done
  if [ "$ready" != "1" ]; then
    log "ERROR: physical GSP-RM did not reach rm_init_done=1"
    dmesg | tail -40 >&2 || true
    exit 1
  fi
  if [ "$ARCH" != "gb202" ]; then
    log "arming host RM ladder 5 -> 3 -> 4"
    rmcall 5; sleep 3; rmcall 3; sleep 3; rmcall 4; sleep 3
  fi
  grep -E '^(stage|rm_call|faults):' "$STATE" 2>/dev/null || true
elif [ "$ARCH" != "gb202" ]; then
  rmcall 5; rmcall 3; rmcall 4
fi

VIRT_BDF="8000:00:00.0"
if [ "$HOST_VIDEO" = "1" ]; then
  if [ "$DRY_RUN" != "1" ]; then
    log "waiting for virtual host PCI function ${VIRT_BDF}"
    for _ in $(seq 1 30); do lspci -s "$VIRT_BDF" >/dev/null 2>&1 && break; sleep 1; done
  fi
  bind_driver() {
    local drv="$1"
    if [ "$DRY_RUN" = "1" ]; then echo "[dry-run] echo ${VIRT_BDF} > /sys/bus/pci/drivers/${drv}/bind"; return 0; fi
    if [ -d "/sys/bus/pci/drivers/${drv}" ] && [ ! -e "/sys/bus/pci/devices/${VIRT_BDF}/driver" ]; then
      echo "$VIRT_BDF" > "/sys/bus/pci/drivers/${drv}/bind" 2>/dev/null || echo "$VIRT_BDF" > /sys/bus/pci/drivers_probe 2>/dev/null || true
    fi
  }
  case "$DRIVER" in
    nvidia)
      log "loading stock nvidia.ko stack and binding to ${VIRT_BDF}"
      run modprobe nvidia || true
      bind_driver nvidia
      if [ "$DRY_RUN" = "1" ]; then
        echo "[dry-run] modprobe nvidia_uvm; systemctl start nvidia-persistenced; modprobe nvidia_modeset; modprobe nvidia_drm modeset=1 fbdev=0"
      else
        modprobe nvidia_uvm 2>/dev/null || true
        systemctl start nvidia-persistenced 2>/dev/null || true
        modprobe nvidia_modeset 2>/dev/null || true
        modprobe nvidia_drm modeset=1 fbdev=0 2>/dev/null || true
      fi ;;
    nvdriver)
      log "loading nvdriver (nvidia_rs) and binding to ${VIRT_BDF}"
      run modprobe nvidia_rs || true
      bind_driver nvidia_rs
      if [ "$DRY_RUN" = "1" ]; then
        echo "[dry-run] modprobe nvidia_rs_modeset; modprobe nvidia_rs_drm"
      else
        modprobe nvidia_rs_modeset 2>/dev/null || true
        modprobe nvidia_rs_drm 2>/dev/null || true
      fi ;;
    nouveau)
      log "loading nouveau and binding to ${VIRT_BDF}"
      run modprobe nouveau || true
      bind_driver nouveau ;;
    none) log "host driver none; skipping virtual device bind" ;;
    *) log "unknown host driver '${DRIVER}'; skipping" ;;
  esac
else
  log "host video disabled; skipping virtual host device driver bind"
fi
if [ "$DRY_RUN" != "1" ]; then
  echo "ok driver=${DRIVER} host_video=${HOST_VIDEO} bdf=${BDF}" > /run/vmfe-vgsp.status 2>/dev/null || true
fi
log "done"
