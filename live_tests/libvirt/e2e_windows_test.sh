#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Live Windows 10/11 unattended ISO end-to-end test for vmfe.
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$REPO_ROOT"
NOCA="$REPO_ROOT/bin/noca"
VMFE="$REPO_ROOT/bin/vmfe"
ISO=""; VM=""; OS="win11"; VIRTIO=""; TIMEOUT=3600; DO_TEMPLATE=0
while [ $# -gt 0 ]; do
  case "$1" in
    --iso) ISO="$2"; shift ;;
    --name) VM="$2"; shift ;;
    --os) OS="$2"; shift ;;
    --virtio-win) VIRTIO="$2"; shift ;;
    --timeout) TIMEOUT="$2"; shift ;;
    --template) DO_TEMPLATE=1 ;;
    *) echo "unknown arg $1" >&2; exit 2 ;;
  esac
  shift
done
[ -n "$ISO" ] && [ -n "$VM" ] || { echo "usage: $0 --iso PATH --name NAME [--os win10|win11]"; exit 2; }
[ -f "$ISO" ] || { echo "ISO not found: $ISO" >&2; exit 1; }
if [ -z "$VIRTIO" ]; then
  for cand in "$HOME/.cache/vmfe/virtio-win.iso" /var/lib/libvirt/images/vmfe/isos/virtio-win.iso; do
    if [ -f "$cand" ]; then VIRTIO="$cand"; break; fi
  done
fi
[ -f "$VIRTIO" ] || { echo "virtio-win ISO not found; pass --virtio-win" >&2; exit 1; }

make -C "$REPO_ROOT" binaries >/dev/null
TD="$(mktemp -d /tmp/vmfe-win-e2e-XXXXXX)"; chmod 755 "$TD"
export NOCA_CREDENTIAL_ROOT="$TD/noca-home"
SHARE_DIR="/var/lib/libvirt/images/vmfe/shares/${VM}"
TPL="${VM}-tpl"
cleanup() {
  set +e
  "$VMFE" stop "$VM" --force >/dev/null 2>&1
  "$VMFE" rm "$VM" >/dev/null 2>&1
  "$VMFE" template rm "$TPL" --force >/dev/null 2>&1
  rm -rf "$SHARE_DIR" "$TD" >/dev/null 2>&1
}
trap cleanup EXIT
rm -rf "$SHARE_DIR"
FW="uefi"; [ "$OS" != "win11" ] || FW="uefi-secure"
MEM="4096M"; [ "$OS" != "win11" ] || MEM="6144M"
cat > "$TD/VMfile" <<EOF
FROM windows:10
# vmfe: name ${VM}
# vmfe: os windows
# vmfe: firmware ${FW}
# vmfe: tpm true
# vmfe: cpu 4c1t
# vmfe: memory ${MEM}
# vmfe: disk 64G
# vmfe: driver none
# vmfe: display looking-glass
# vmfe: user vmfe
# vmfe: password vmfe
# vmfe: lang en-US
# vmfe: share ${SHARE_DIR}
CMD ["cmd.exe", "/c", "echo", "windows-e2e-ready"]
EOF
echo "=== 1. vmfe build Windows unattended installer (${OS}, ${FW}) ==="
"$VMFE" build -f "$TD/VMfile" --name "$VM" --iso "$ISO" --virtio-win "$VIRTIO" --force --install > "$TD/build.log" 2>&1 || { cat "$TD/build.log"; exit 1; }
cat "$TD/build.log"
echo "=== 2. waiting for unattended install + provisioning (timeout ${TIMEOUT}s) ==="
"$VMFE" wait "$VM" --timeout "$TIMEOUT" > "$TD/wait.log" 2>&1 || { cat "$TD/wait.log"; virsh -c qemu:///system list --all; exit 1; }
cat "$TD/wait.log"
echo "=== 3. starting provisioned Windows VM ==="
"$VMFE" start "$VM" --timeout 180 > "$TD/start.log" 2>&1 || { cat "$TD/start.log"; exit 1; }
"$NOCA" vm test "$VM" -o json | grep -q '"ok": true' || { echo "noca vm test failed"; exit 1; }
ps_run() { "$VMFE" run "$VM" -- powershell -NoProfile -Command "$1"; }
OSINFO=$(ps_run '$o=Get-CimInstance Win32_OperatingSystem; "$($o.Caption)|$($o.Version)|$($o.BuildNumber)"')
echo "OSINFO=$OSINFO"
echo "$OSINFO" | grep -qi "Windows 10\|Windows 11" || { echo "OS check failed"; exit 1; }
ps_run 'Test-Path C:\Windows\System32\drivers\tpm.sys; Get-Service VirtioFsSvc | Select-Object -ExpandProperty Status; "c_vmfe=" + (Test-Path C:\vmfe); "idd_video=" + [bool](Get-CimInstance Win32_VideoController | Where-Object { $_.Name -match "Looking Glass" }); Get-Content C:\ProgramData\vmfe\provision.status' | tr -d '\r' | tee "$TD/prov.txt"
grep -q '^ok$' "$TD/prov.txt" || { echo "provision status not ok"; exit 1; }
grep -q '^c_vmfe=True$' "$TD/prov.txt" || { echo "C:\\vmfe virtio-fs mount missing"; exit 1; }
grep -q '^idd_video=True$' "$TD/prov.txt" || { echo "Looking Glass IDD display missing"; exit 1; }
"$VMFE" run "$VM" -- cmd.exe /c echo win-run-ok | tr -d '\r' | grep -qx 'win-run-ok'
"$VMFE" stop "$VM" --timeout 120 >/dev/null
if [ "$DO_TEMPLATE" = "1" ]; then
  "$VMFE" template mark "$VM" "$TPL" >/dev/null
  OUT=$("$VMFE" disp "$TPL" --no-share --start-timeout 300 -- cmd.exe /c echo win-disp-ok | tr -d '\r')
  echo "$OUT" | grep -qx 'win-disp-ok' || { echo "disposable output: $OUT"; exit 1; }
  "$VMFE" template rm "$TPL" --force >/dev/null
fi
echo "VMFE WINDOWS E2E PASS ($OS: $OSINFO)"
