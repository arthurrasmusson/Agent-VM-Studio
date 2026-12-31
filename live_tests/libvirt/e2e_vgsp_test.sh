#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Optional live Open-IOV vGSP GPU test via vmfe Go binary.
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$REPO_ROOT"
NOCA="$REPO_ROOT/bin/noca"
VMFE="$REPO_ROOT/bin/vmfe"
VM="vmfe-e2e-gpu"
TD="$(mktemp -d /tmp/vmfe-vgsp-e2e-XXXXXX)"
chmod 755 "$TD"
export NOCA_CREDENTIAL_ROOT="$TD/noca-home"
BASE_IMAGE="${VMFE_BASE_IMAGE:-}"
LOADED_VGSP=0

cleanup() {
  set +e
  "$NOCA" vm destroy "$VM" >/dev/null 2>&1
  "$VMFE" rm "$VM" >/dev/null 2>&1
  if [ "$LOADED_VGSP" = "1" ] && [ -d /sys/module/vgsp ]; then
    timeout 60 sudo rmmod vgsp >/dev/null 2>&1
    sleep 2
    if [ ! -e /sys/bus/pci/devices/0000:01:00.0/driver ]; then
      sudo sh -c 'echo 0000:01:00.0 > /sys/bus/pci/drivers/nvidia/bind' >/dev/null 2>&1
    fi
  fi
  rm -rf "$TD"
}
trap cleanup EXIT

make -C "$REPO_ROOT" binaries >/dev/null
if [ -z "$BASE_IMAGE" ]; then
  for cand in /var/lib/libvirt/images/ubuntu-24.04-cloudimg.qcow2 /var/lib/libvirt/images/ubuntu-24.04-cloudimg-fresh.qcow2; do
    if [ -f "$cand" ]; then BASE_IMAGE="$cand"; break; fi
  done
fi

if [ ! -d /sys/module/vgsp ]; then
  sudo bash "$REPO_ROOT/scripts/vmfe-vgsp-boot.sh" --host-driver none > "$TD/vgsp-boot.log" 2>&1 || { cat "$TD/vgsp-boot.log"; exit 1; }
  LOADED_VGSP=1
fi

grep -q 'rm_init_done=1' <(sudo cat /sys/kernel/debug/vgsp/gsp-phys-state) || { echo "vgsp not ready"; exit 1; }

cat > "$TD/VMfile" <<EOF
FROM ubuntu:24.04
# vmfe: name ${VM}
# vmfe: cpu 2c1t
# vmfe: memory 2048M
# vmfe: disk 8G
# vmfe: driver none
# vmfe: display spice
# vmfe: gpu vgsp:2g
CMD ["/bin/echo", "gpu-vm"]
EOF

ARGS=(build -f "$TD/VMfile" --name "$VM" --force --timeout 800)
[ -z "$BASE_IMAGE" ] || ARGS+=(--base-image "$BASE_IMAGE")
"$VMFE" "${ARGS[@]}" > "$TD/build.log" 2>&1 || { cat "$TD/build.log"; exit 1; }
"$VMFE" start "$VM" --timeout 120 > "$TD/start.log" 2>&1 || { cat "$TD/start.log"; exit 1; }

PCI=$("$VMFE" run "$VM" -- /bin/sh -c 'for d in /sys/bus/pci/devices/*; do v=$(cat $d/vendor 2>/dev/null); if [ "$v" = "0x10de" ]; then echo "$(cat $d/vendor):$(cat $d/device)"; fi; done')
echo "$PCI" | grep -q '^0x10de:' || { echo "no NVIDIA PCI function in guest: $PCI"; exit 1; }
sudo grep -q '^faults: seen=0' /sys/kernel/debug/vgsp/gsp-phys-state || { echo "GPU faults detected"; exit 1; }
echo "[vgsp e2e PASS] guest sees virtual NVIDIA PCI function: $PCI (faults: seen=0)"

"$VMFE" stop "$VM" --timeout 60 >/dev/null
[ -z "$(ls /sys/bus/mdev/devices/ 2>/dev/null)" ] || { echo "mdev leaked"; exit 1; }
"$VMFE" rm "$VM" >/dev/null
echo "VMFE VGSP E2E PASS"
