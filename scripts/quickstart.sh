#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# From-scratch scripted setup for NOCA Studio + vmfe (libvirt/QEMU/KVM) + optional Open-IOV vgsp.
#
# Examples:
#   ./scripts/quickstart.sh                                  # CPU/VFIO host + NOCA Studio desktop IDE
#   ./scripts/quickstart.sh --with-vgsp --load-vgsp          # + Open-IOV vgsp-dkms loaded immediately
#   ./scripts/quickstart.sh --with-vgsp --sample-vm --launch # + build Ubuntu microVM and launch GUI
#   ./scripts/quickstart.sh --with-vgsp --linux-desktop      # + build Ubuntu XFCE4 + NVIDIA vGSP desktop
#   ./scripts/quickstart.sh --dry-run --with-vgsp --sample-vm
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
export PATH="${HOME}/.local/bin:${HOME}/.local/go/bin:/usr/local/bin:${PATH}"

WITH_VGSP=0
LOAD_VGSP=0
HOST_DRIVER="${VMFE_HOST_DRIVER:-nvidia}"
VGSP_VERSION="${VMFE_VGSP_VERSION:-}"
GPU_BDF="${VMFE_GPU_BDF:-}"
NO_HOST_VIDEO=0
SKIP_PACKAGES=0
SKIP_BUILD=0
SAMPLE_VM=0
LINUX_DESKTOP=0
WINDOWS_ISO=""
BASE_IMAGE=""
LAUNCH_STUDIO=0
DRY_RUN=0

usage() {
  cat <<'EOF'
Usage: ./scripts/quickstart.sh [options]

One-command from-scratch setup for NOCA Studio, vmfe (standard libvirt/QEMU/KVM),
and optional Open-IOV vgsp GPU virtualization.

Options:
  --with-vgsp               Opt in to Open-IOV vgsp-dkms + vmfe-vgsp.service on boot
  --load-vgsp               Implies --with-vgsp and loads vgsp.ko immediately (no reboot)
  --host-driver <drv>       Host GPU driver for --with-vgsp: nvidia|nvdriver|nouveau|none (default: nvidia)
  --vgsp-version <tag>      Pin a specific open-iov vgsp-dkms release tag (implies --with-vgsp)
  --bdf <PCI>               Pin physical GPU PCI BDF (e.g. 0000:01:00.0)
  --no-host-video           Disable host display function (vgsp_host_video=0)
  --skip-packages           Skip apt/dnf host package installation
  --skip-build              Skip Go build (use prebuilt bin/ binaries)
  --sample-vm               Build, start, and verify a fast Ubuntu 24.04 microVM (vmfe-microvm)
  --linux-desktop           Build and start an Ubuntu 24.04 XFCE4 desktop VM (vmfe-linux-desktop)
  --windows-iso <path>      Start unattended Windows 10/11 + Looking Glass B8 install (win-desktop)
  --base-image <path>       Use a local Ubuntu cloud qcow2/img instead of downloading
  --launch                  Launch the native NOCA Studio desktop IDE when setup finishes
  --dry-run                 Print all planned actions without modifying the host
  -h, --help                Show this help
EOF
}

while [ $# -gt 0 ]; do
  case "$1" in
    --with-vgsp) WITH_VGSP=1 ;;
    --load-vgsp) WITH_VGSP=1; LOAD_VGSP=1 ;;
    --host-driver) HOST_DRIVER="$2"; shift ;;
    --vgsp-version) VGSP_VERSION="$2"; WITH_VGSP=1; shift ;;
    --bdf) GPU_BDF="$2"; shift ;;
    --no-host-video) NO_HOST_VIDEO=1 ;;
    --skip-packages) SKIP_PACKAGES=1 ;;
    --skip-build) SKIP_BUILD=1 ;;
    --sample-vm) SAMPLE_VM=1 ;;
    --linux-desktop) LINUX_DESKTOP=1 ;;
    --windows-iso) WINDOWS_ISO="$2"; shift ;;
    --base-image) BASE_IMAGE="$2"; shift ;;
    --launch) LAUNCH_STUDIO=1 ;;
    --dry-run) DRY_RUN=1 ;;
    -h|--help) usage; exit 0 ;;
    *) echo "unknown option: $1" >&2; usage >&2; exit 2 ;;
  esac
  shift
done

log() { printf '\033[1;34m[noca-quickstart]\033[0m %s\n' "$*"; }
run() {
  if [ "$DRY_RUN" = "1" ]; then
    printf '[dry-run] %s\n' "$*"
  else
    "$@"
  fi
}

GO_BIN=""

go_version_ge() {
  local have="$1" want="$2"
  [ -n "$have" ] || return 1
  [ "$(printf '%s\n%s\n' "$want" "$have" | sort -V | head -1)" = "$want" ]
}

go_bin_version() {
  "$1" version 2>/dev/null | sed -n 's/^go version go\([0-9][0-9.]*\).*/\1/p' | head -1
}

find_go() {
  local want_ver="$1" cand ver
  for cand in "${HOME}/.local/go/bin/go" "$(command -v go 2>/dev/null || true)"; do
    [ -n "$cand" ] && [ -x "$cand" ] || continue
    ver="$(go_bin_version "$cand")"
    if go_version_ge "$ver" "$want_ver"; then
      echo "$cand"
      return 0
    fi
  done
  return 1
}

ensure_build_prereqs() {
  local missing=()
  for tool in make curl tar; do
    command -v "$tool" >/dev/null 2>&1 || missing+=("$tool")
  done
  [ "${#missing[@]}" -eq 0 ] && return 0
  if [ "$SKIP_PACKAGES" = "1" ]; then
    echo "Missing required build tools (${missing[*]}) while --skip-packages is set." >&2
    exit 1
  fi
  log "Installing bootstrap build tools: ${missing[*]}"
  if command -v apt-get >/dev/null 2>&1; then
    run sudo apt-get update -qq
    run sudo apt-get install -y -qq --no-install-recommends make curl tar ca-certificates
  elif command -v dnf >/dev/null 2>&1; then
    run sudo dnf install -y -q make curl tar ca-certificates
  else
    echo "Please install ${missing[*]} and re-run ./scripts/quickstart.sh" >&2
    exit 1
  fi
}

ensure_go() {
  local want_ver
  want_ver="$(awk '/^go / {print $2; exit}' "${REPO_ROOT}/go.mod" 2>/dev/null || echo "1.26.12")"
  if GO_BIN="$(find_go "$want_ver")"; then
    log "Go toolchain ready: $("$GO_BIN" version)"
    return 0
  fi
  local arch
  case "$(uname -m)" in
    x86_64|amd64) arch="amd64" ;;
    aarch64|arm64) arch="arm64" ;;
    *) echo "Unsupported CPU architecture for Go bootstrap: $(uname -m)" >&2; exit 1 ;;
  esac
  local tarball="go${want_ver}.linux-${arch}.tar.gz"
  local url="https://go.dev/dl/${tarball}"
  log "Go >= ${want_ver} not found; bootstrapping Go ${want_ver} into ${HOME}/.local/go"
  if [ "$DRY_RUN" = "1" ]; then
    echo "[dry-run] curl -fsSL ${url} | tar -C ${HOME}/.local -xzf -"
    GO_BIN="${HOME}/.local/go/bin/go"
    return 0
  fi
  mkdir -p "${HOME}/.local"
  rm -rf "${HOME}/.local/go"
  curl -fsSL "$url" | tar -C "${HOME}/.local" -xzf -
  export PATH="${HOME}/.local/go/bin:${PATH}"
  GO_BIN="${HOME}/.local/go/bin/go"
  log "Installed $("$GO_BIN" version)"
}

ensure_path_hint() {
  case ":$PATH:" in
    *":${HOME}/.local/bin:"*) ;;
    *) log "Tip: add ~/.local/bin to your shell profile: export PATH=\"\$HOME/.local/bin:\$PATH\"" ;;
  esac
}

run_vmfe() {
  local bin="${REPO_ROOT}/bin/vmfe"
  [ -x "$bin" ] || bin="vmfe"
  if [ "$DRY_RUN" = "1" ]; then
    printf '[dry-run] %s %s\n' "$bin" "$*"
    return 0
  fi
  # If user was just added to the libvirt group in this run, sg avoids needing re-login.
  if ! "$bin" doctor >/dev/null 2>&1 && getent group libvirt >/dev/null 2>&1 && ! id -nG | grep -qw libvirt; then
    sg libvirt -c "$(printf '%q ' "$bin" "$@")"
  else
    "$bin" "$@"
  fi
}

log "Starting NOCA Studio from-scratch setup (repo: ${REPO_ROOT})"

# Step 1: Build and install noca-studio, vmfe, noca + desktop icon/launcher
if [ "$SKIP_BUILD" != "1" ]; then
  ensure_build_prereqs
  ensure_go
  log "Building noca-studio, vmfe, noca and installing desktop launcher"
  run make -C "$REPO_ROOT" "GO=${GO_BIN}" install-desktop
else
  log "Skipping Go build (--skip-build)"
fi

# Step 2: Host virtualization stack + GTK3/WebKit2 runtime + optional Open-IOV vgsp
HOST_ARGS=()
[ "$WITH_VGSP" != "1" ] || HOST_ARGS+=(--with-vgsp --host-driver "$HOST_DRIVER")
[ "$LOAD_VGSP" != "1" ] || HOST_ARGS+=(--load-vgsp)
[ -z "$VGSP_VERSION" ] || HOST_ARGS+=(--vgsp-version "$VGSP_VERSION")
[ -z "$GPU_BDF" ] || HOST_ARGS+=(--bdf "$GPU_BDF")
[ "$NO_HOST_VIDEO" != "1" ] || HOST_ARGS+=(--no-host-video)
[ "$SKIP_PACKAGES" != "1" ] || HOST_ARGS+=(--skip-packages)
[ "$DRY_RUN" != "1" ] || HOST_ARGS+=(--dry-run)

log "Configuring host virtualization dependencies & binaries"
"${SCRIPT_DIR}/vmfe-host-setup.sh" "${HOST_ARGS[@]}"

# Step 3: Verify host readiness
log "Checking host readiness (vmfe doctor & vmfe info)"
if [ "$DRY_RUN" = "1" ]; then
  echo "[dry-run] vmfe doctor && vmfe info"
else
  run_vmfe doctor || log "warning: vmfe doctor reported an issue — re-login if you were just added to the libvirt group"
  run_vmfe info || true
fi

# Step 4: Optional scripted VM creation
if [ "$SAMPLE_VM" = "1" ]; then
  log "Building and verifying sample Ubuntu 24.04 microVM (vmfe-microvm)"
  BUILD_ARGS=(build -f "${REPO_ROOT}/examples/vmfe/VMfile.linux-microvm" --start)
  [ -z "$BASE_IMAGE" ] || BUILD_ARGS+=(--base-image "$BASE_IMAGE")
  run_vmfe "${BUILD_ARGS[@]}"
  run_vmfe run vmfe-microvm -- /bin/uname -a
fi

if [ "$LINUX_DESKTOP" = "1" ]; then
  log "Building Ubuntu 24.04 XFCE4 desktop VM (vmfe-linux-desktop)"
  GPU_SPEC="none"
  [ "$WITH_VGSP" != "1" ] || GPU_SPEC="vgsp:2g"
  BUILD_ARGS=(build -f "${REPO_ROOT}/examples/vmfe/VMfile.linux-desktop" --gpu "$GPU_SPEC" --start)
  [ -z "$BASE_IMAGE" ] || BUILD_ARGS+=(--base-image "$BASE_IMAGE")
  run_vmfe "${BUILD_ARGS[@]}"
fi

if [ -n "$WINDOWS_ISO" ]; then
  log "Starting unattended Windows + Looking Glass B8 setup (win-desktop)"
  GPU_SPEC="none"
  [ "$WITH_VGSP" != "1" ] || GPU_SPEC="vgsp:4g"
  run_vmfe build -f "${REPO_ROOT}/examples/vmfe/VMfile.windows-desktop" --iso "$WINDOWS_ISO" --gpu "$GPU_SPEC" --install
fi

ensure_path_hint
log "Setup complete!"
cat <<EOF

Quick commands:
  noca-studio                                                        # Launch native Multi-VM IDE
  noca-studio --headless --addr 127.0.0.1:7740                       # Headless API / browser mode
  noca-studio mcp                                                    # MCP server for OpenCode/Claude/Codex
  vmfe build -f examples/vmfe/VMfile.linux-microvm --start           # Fast CPU microVM
  vmfe build -f examples/vmfe/VMfile.linux-desktop --start           # Ubuntu XFCE4 desktop (add --gpu vgsp:2g for vGSP)
  vmfe build -f examples/vmfe/VMfile.windows-desktop --iso WIN.iso --install
EOF

if [ "$LAUNCH_STUDIO" = "1" ]; then
  log "Launching NOCA Studio..."
  run "${HOME}/.local/bin/noca-studio"
fi
