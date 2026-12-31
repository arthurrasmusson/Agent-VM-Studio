#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Live end-to-end test on libvirt using the Go vmfe + noca binaries:
# OVMF + TPM 2.0 + virtio-fs + vmfe-guest + NOCA vm registry + vmfe run +
# Docker import/export/migration + TemplateVM/disposable VMs + AppVM clone.
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$REPO_ROOT"
NOCA="$REPO_ROOT/bin/noca"
VMFE="$REPO_ROOT/bin/vmfe"
VM="vmfe-e2e-linux"
TPL="vmfe-e2e-tpl"
APP="vmfe-e2e-app"
SHARE_DIR="/var/lib/libvirt/images/vmfe/shares/${VM}"
TD="$(mktemp -d /tmp/vmfe-e2e-XXXXXX)"
chmod 755 "$TD"
export NOCA_CREDENTIAL_ROOT="$TD/noca-home"
BASE_IMAGE="${VMFE_BASE_IMAGE:-}"

pass() { echo "[e2e PASS] $*"; }
fail() { echo "[e2e FAIL] $*" >&2; exit 1; }

cleanup() {
  set +e
  "$VMFE" stop "$VM" --force >/dev/null 2>&1
  "$VMFE" rm "$VM" >/dev/null 2>&1
  "$VMFE" stop "$APP" --force >/dev/null 2>&1
  "$VMFE" rm "$APP" >/dev/null 2>&1
  "$VMFE" template rm "$TPL" --force >/dev/null 2>&1
  docker rm -f vmfe-e2e-svc >/dev/null 2>&1
  docker volume rm vmfe-e2e-vol >/dev/null 2>&1
  docker rmi -f vmfe-e2e-export:latest >/dev/null 2>&1
  for img in $(docker images --format '{{.Repository}}:{{.Tag}}' 2>/dev/null | grep '^vmfe-move-' || true); do
    docker rmi -f "$img" >/dev/null 2>&1
  done
  for v in $(virsh -c qemu:///system list --all --name 2>/dev/null | grep -E '^disp-' || true); do
    virsh -c qemu:///system destroy "$v" >/dev/null 2>&1
    virsh -c qemu:///system undefine --nvram "$v" >/dev/null 2>&1
  done
  rm -rf "$SHARE_DIR" "$TD" >/dev/null 2>&1
  rm -f /var/lib/libvirt/images/vmfe/logs/disp-*-serial.log >/dev/null 2>&1
}
trap cleanup EXIT

make -C "$REPO_ROOT" binaries >/dev/null
if [ -z "$BASE_IMAGE" ]; then
  for cand in /var/lib/libvirt/images/ubuntu-24.04-cloudimg.qcow2 /var/lib/libvirt/images/ubuntu-24.04-cloudimg.img /var/lib/libvirt/images/ubuntu-24.04-cloudimg-fresh.qcow2; do
    if [ -f "$cand" ]; then BASE_IMAGE="$cand"; break; fi
  done
fi

rm -rf "$SHARE_DIR"
cat > "$TD/VMfile" <<EOF
FROM ubuntu:24.04
# vmfe: name ${VM}
# vmfe: cpu 2c1t
# vmfe: memory 2048M
# vmfe: disk 12G
# vmfe: driver none
# vmfe: display spice
# vmfe: docker true
# vmfe: share ${SHARE_DIR}
RUN echo hello-from-vmfile > /opt/vmfile-marker
CMD ["/bin/echo", "hello-from-cmd"]
EOF

echo "=== 0. vmfe doctor & info (human + --json) ==="
"$VMFE" doctor >/dev/null || fail "vmfe doctor"
"$VMFE" doctor --json | grep -q '"ok": true' || fail "vmfe doctor --json"
"$VMFE" info --json | grep -q '"version":' || fail "vmfe info --json"
pass "vmfe doctor and info"

echo "=== 1. vmfe build (cloud-init + OVMF + TPM2 + virtiofs + docker + RUN + NOCA registry) ==="
BUILD_ARGS=(build -f "$TD/VMfile" --name "$VM" --force --timeout 800 --json)
[ -z "$BASE_IMAGE" ] || BUILD_ARGS+=(--base-image "$BASE_IMAGE")
"$VMFE" "${BUILD_ARGS[@]}" > "$TD/build.log" 2>&1 || { cat "$TD/build.log"; fail "build"; }
"$NOCA" vm list -o json | grep -q "\"id\": \"$VM\"" || { "$NOCA" vm list -o json; fail "NOCA registry missing libvirt VM"; }
pass "vmfe build completed and registered KindLibvirt VM in NOCA store"

echo "=== 2. vmfe start + noca vm test + guest checks ==="
"$VMFE" start "$VM" --timeout 120 > "$TD/start.log" 2>&1 || { cat "$TD/start.log"; fail "start"; }
"$NOCA" vm test "$VM" -o json | grep -q '"ok": true' || fail "noca vm test"
MARKER=$("$VMFE" run "$VM" -- /bin/cat /opt/vmfile-marker)
[ "$MARKER" = "hello-from-vmfile" ] || fail "RUN marker: got '$MARKER'"
CHECKS=$("$VMFE" run "$VM" -- /bin/sh -c 'echo "uefi=$([ -d /sys/firmware/efi ] && echo yes || echo no)"; echo "tpm=$(cat /sys/class/tpm/tpm0/tpm_version_major 2>/dev/null || echo none)"; echo "agent=$(systemctl is-active vmfe-guest)"; echo "qga=$(systemctl is-active qemu-guest-agent)"; echo "docker=$(docker info --format "{{.ServerVersion}}" 2>/dev/null || echo none)"; echo "fs=$(findmnt -no FSTYPE /mnt/vmfe 2>/dev/null || echo none)"; echo "port=$([ -e /dev/virtio-ports/org.vmfe.guest ] && echo yes || echo no)"')
for expect in "uefi=yes" "tpm=2" "agent=active" "qga=active" "fs=virtiofs" "port=yes"; do
  echo "$CHECKS" | grep -qx "$expect" || { echo "$CHECKS"; fail "check '$expect'"; }
done
echo "$CHECKS" | grep -Eq '^docker=[0-9]' || { echo "$CHECKS"; fail "docker not running in guest"; }
pass "OVMF UEFI, TPM 2.0, vmfe-guest, qemu-guest-agent, virtio-fs, Docker, and noca vm test active"

echo "=== 3. vmfe run: virtio-fs path translation, small file streaming, GUI viewer lifecycle ==="
printf '#!/bin/sh\necho host-shared-tool-ok\n' > "$SHARE_DIR/host-tool.sh" && chmod 755 "$SHARE_DIR/host-tool.sh"
[ "$("$VMFE" run "$VM" -- "$SHARE_DIR/host-tool.sh")" = "host-shared-tool-ok" ] || fail "virtio-fs path translation"
printf '#!/bin/sh\necho stream-tool-ok\n' > "$TD/stream-tool.sh" && chmod 755 "$TD/stream-tool.sh"
[ "$("$VMFE" run "$VM" -- "$TD/stream-tool.sh")" = "stream-tool-ok" ] || fail "host file stream copy"
printf '#!/bin/sh\nsleep 1\nexit 0\n' > "$TD/fake-viewer.sh" && chmod 755 "$TD/fake-viewer.sh"
T0=$(date +%s)
VMFE_VIEWER_BIN="$TD/fake-viewer.sh" "$VMFE" run "$VM" --gui -- /bin/sleep 8
T1=$(date +%s)
[ $((T1 - T0)) -le 6 ] || fail "GUI viewer stub did not terminate guest app promptly ($((T1 - T0))s)"
"$VMFE" view "$VM" --dry-run | grep -qE 'virt-viewer|spice://' || fail "view dry-run"
pass "vmfe run path translation, streaming and GUI lifecycle"

echo "=== 4. docker import/export and service migration host <-> VM ==="
"$VMFE" docker import almalinux:10 "$VM" --json > "$TD/import.json"
"$VMFE" run "$VM" -- docker image inspect almalinux:10 --format '{{.Id}}' | grep -q '^sha256:' || fail "imported image missing"
"$VMFE" docker export "$VM" almalinux:10 --tag vmfe-e2e-export:latest --json > "$TD/export.json"
docker image inspect vmfe-e2e-export:latest >/dev/null || fail "exported image missing"
docker rmi vmfe-e2e-export:latest >/dev/null

docker rm -f vmfe-e2e-svc >/dev/null 2>&1 || true
docker volume rm vmfe-e2e-vol >/dev/null 2>&1 || true
docker volume create vmfe-e2e-vol >/dev/null
docker run -d --name vmfe-e2e-svc -v vmfe-e2e-vol:/data almalinux:10 sh -c 'echo migrate-me > /data/msg && sleep 600' >/dev/null
sleep 1
"$VMFE" docker move vmfe-e2e-svc --from host --to "$VM" --json > "$TD/move-to-vm.json"
docker inspect vmfe-e2e-svc >/dev/null 2>&1 && fail "source host container still exists"
VMCHECK=$("$VMFE" run "$VM" -- /bin/sh -c "docker inspect -f '{{.State.Running}}' vmfe-e2e-svc; docker exec vmfe-e2e-svc cat /data/msg")
echo "$VMCHECK" | grep -qx "true" || fail "VM container not running"
echo "$VMCHECK" | grep -qx "migrate-me" || fail "VM volume content"
"$VMFE" docker move vmfe-e2e-svc --from "$VM" --to host --json > "$TD/move-to-host.json"
[ "$(docker exec vmfe-e2e-svc cat /data/msg)" = "migrate-me" ] || fail "host volume content after move back"
docker rm -f vmfe-e2e-svc >/dev/null
docker volume rm vmfe-e2e-vol >/dev/null
pass "Docker import/export and live service + volume migration"

echo "=== 5. TemplateVM + disposable VMs + AppVM clone + noca vm destroy ==="
"$VMFE" stop "$VM" --timeout 60 >/dev/null
"$VMFE" template mark "$VM" "$TPL" >/dev/null
"$VMFE" template ls --json | grep -q "\"name\": \"$TPL\"" || fail "template not listed"
[ "$("$VMFE" disp "$TPL" --no-share -- /bin/echo disposed-ok)" = "disposed-ok" ] || fail "disposable no-share"
[ "$("$VMFE" disp "$TPL" --no-share)" = "hello-from-cmd" ] || fail "disposable default CMD"
mkdir -p "$TD/dshare" && chmod 755 "$TD/dshare"
printf '#!/bin/sh\necho disp-share-ok\n' > "$TD/dshare/dtool.sh" && chmod 755 "$TD/dshare/dtool.sh"
[ "$("$VMFE" disp "$TPL" --share "$TD/dshare" -- "$TD/dshare/dtool.sh")" = "disp-share-ok" ] || fail "disposable share"
"$VMFE" template clone "$TPL" "$APP" --start >/dev/null
[ "$("$VMFE" run "$APP" -- /bin/echo app-ok)" = "app-ok" ] || fail "AppVM run"
"$NOCA" vm destroy "$APP" >/dev/null
"$VMFE" template rm "$TPL" --force >/dev/null
pass "TemplateVM, disposable VMs, AppVM clone, and noca vm destroy"

echo "=== 6. final state ==="
if virsh -c qemu:///system list --all --name | grep -qE '^(vmfe-e2e|disp-)'; then
  virsh -c qemu:///system list --all
  fail "test domains left behind"
fi
pass "clean teardown"
echo "VMFE LIBVIRT E2E PASS"
