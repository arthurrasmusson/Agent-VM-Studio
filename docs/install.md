# Installing `noca-studio` (`noca-studio`, `vmfe`, `noca`)

`noca-studio` ships three Go binaries (`noca-studio` desktop IDE + `vmfe` libvirt CLI + `noca` agent/router CLI) plus a tiny static Rust guest agent (`vmfe-guest` / `vmfe-guest.exe`, prebuilt under `guest/bin/`) that talks to standard `libvirt` (`virsh`).

> **Independence note:** `noca-studio` and `vmfe` do **not** require Open-IOV `vgsp`, and `vgsp` does **not** require `noca-studio` or `vmfe`. By default, `vmfe host-setup` installs only standard KVM/libvirt/OVMF/TPM/virtiofsd/Looking Glass tooling.

---

## Requirements

- Linux host (`x86_64` or `arm64`) with KVM enabled (`/dev/kvm`)
- Ubuntu/Debian (`apt`) or AlmaLinux/Rocky/RHEL 10/Fedora (`dnf`)
- Go `1.26+` (auto-bootstrapped into `~/.local/go` by `./scripts/quickstart.sh` if missing; Rust is only needed if modifying `guest/vmfe-guest`)
- For the native GTK3 desktop IDE (`noca-studio`): `python3-gi`, GTK 3, WebKit2GTK 4.1, `SpiceClientGtk`, `xdotool` (installed automatically by `quickstart.sh` / `vmfe host-setup`)

---

## Option A: Scripted From-Scratch Setup (2 Commands — Recommended)

### CPU / Standard VFIO Host (no `vgsp`)

```bash
git clone https://github.com/arthurrasmusson/Agent-VM-Studio.git && cd Agent-VM-Studio
./scripts/quickstart.sh --sample-vm --launch
```

### Dual-OS Hardware GPU Virtualization Host (with Optional Open-IOV `vgsp`)

```bash
git clone https://github.com/arthurrasmusson/Agent-VM-Studio.git && cd Agent-VM-Studio
./scripts/quickstart.sh --with-vgsp --load-vgsp --linux-desktop --launch
```

Want Windows 10/11 + Looking Glass B8 provisioned in the exact same scripted run? Pass your local Windows ISO:

```bash
./scripts/quickstart.sh --with-vgsp --load-vgsp \
    --linux-desktop \
    --windows-iso /var/lib/libvirt/images/vmfe/isos/win10-eval.iso \
    --launch
```

Preview every action without modifying the host first:

```bash
./scripts/quickstart.sh --dry-run --with-vgsp --load-vgsp --sample-vm
```

What `scripts/quickstart.sh` automates end-to-end:
1. Checks Go (bootstraps Go into `~/.local/go` if missing) and runs `make install-desktop` (builds & installs `noca-studio`, `vmfe`, `noca`, assets under `~/.local/share/noca-studio/assets/`, SVG icon, and GNOME `.desktop` launcher).
2. Runs `scripts/vmfe-host-setup.sh` to install KVM/libvirt/OVMF/`swtpm`/`virtiofsd`/Looking Glass + GTK3/WebKit2/`SpiceClientGtk` runtime packages, create `/var/lib/libvirt/images/vmfe` & `/run/vmfe`, and optionally install `vgsp-dkms` + `vmfe-vgsp.service` (and load `vgsp.ko` immediately when `--load-vgsp` is set).
3. Verifies readiness via `vmfe doctor && vmfe info`.
4. Optionally builds & starts a sample Ubuntu microVM (`--sample-vm`), an Ubuntu XFCE4 GPU desktop (`--linux-desktop`), and/or unattended Windows + Looking Glass B8 (`--windows-iso`), then launches `noca-studio` (`--launch`).

---

## Option B: Step-by-Step Build & Install from Source

```bash
git clone https://github.com/arthurrasmusson/Agent-VM-Studio.git
cd Agent-VM-Studio
make install-desktop
```

This builds and installs `noca-studio` (desktop GUI IDE), `vmfe` (libvirt CLI), and `noca` (NOCA agent/sandbox/router CLI) into `~/.local/bin`, syncs `guest/`, `scripts/`, and `examples/` into `~/.local/share/noca-studio/assets/`, and installs the `NOCA Studio` desktop launcher.

Next, install host virtualization + GTK3/WebKit2/SPICE GUI dependencies, create `/var/lib/libvirt/images/vmfe` and `/run/vmfe`, and install `noca-studio`, `vmfe`, and `noca` into `/usr/local/bin`:

```bash
./bin/vmfe host-setup
```

Preview every action first without modifying the host:

```bash
./bin/vmfe host-setup --dry-run
```

If you already installed libvirt/QEMU packages manually, skip package installation:

```bash
./bin/vmfe host-setup --skip-packages
```

---

## Configure an AI Model Provider (Optional — for Prompting & Swarms)

`noca-studio` automatically discovers existing model credentials without extra setup from:
- `~/.local/share/opencode/auth.json` (OpenRouter / OpenAI / Anthropic — loaded in-memory only)
- `~/.noca/router.yaml` (NOCA Model Router routes)
- `~/.config/opencode/opencode.jsonc`
- Environment variables (`OPENROUTER_API_KEY`, `OPENAI_API_KEY`, `ANTHROPIC_API_KEY`)

You can also add any OpenAI-compatible (vLLM, Ollama, DGX Spark, OpenRouter) or Anthropic model directly in the GUI via **Models → Models & API Providers…**.

---

## Verify Installation

Log out and back in if `host-setup` added your user to the `libvirt` or `kvm` groups, then run:

```bash
vmfe doctor
vmfe info
```

You should see `doctor: OK` and a list of your host tools and PCI GPUs.

---

## Run Your First VM

```bash
# 1. Build a minimal Ubuntu 24.04 microVM (downloads cloud image automatically on first run)
vmfe build -f examples/vmfe/VMfile.linux-microvm --start

# 2. Run a command inside it via vmfe-guest (no SSH keys or passwords needed)
vmfe run vmfe-microvm -- /bin/uname -a

# 3. Inspect the plain libvirt domain directly with virsh
virsh -c qemu:///system list --all

# 4. Clean up
vmfe stop vmfe-microvm
vmfe rm vmfe-microvm
```

To use a local Ubuntu cloud image instead of downloading one:

```bash
vmfe build -f examples/vmfe/VMfile.linux-microvm \
    --base-image /var/lib/libvirt/images/ubuntu-24.04-cloudimg.qcow2 --start
```

---

## Optional: GPU Virtualization Backends

`vmfe` works with any libvirt GPU setup:

| Setup | How to use in `vmfe` | Host requirement |
| --- | --- | --- |
| **No GPU (CPU/microVM)** | Default (`--gpu none`) | `/dev/kvm` only |
| **VFIO PCI Passthrough** (AMD, Intel, NVIDIA) | `--gpu passthrough:0000:01:00.0` (see `examples/vmfe/VMfile.vfio-passthrough`) | IOMMU enabled (`intel_iommu=on` or `amd_iommu=on`) |
| **SR-IOV Virtual Function** | `--gpu sriov:auto` | SR-IOV VFs enabled on your GPU |
| **Any VFIO `mdev` provider** | `--gpu mdev:<type-substring>` | Any host driver exposing `mdev_supported_types` |
| **Open-IOV `vgsp` (optional)** | `--gpu vgsp:2g` (or `4g`, `auto`) | Install `vgsp-dkms` directly from [open-iov releases](https://github.com/arthurrasmusson/open-iov/releases) or run `vmfe host-setup --with-vgsp` |

If you want `vmfe` to install `vgsp-dkms`, enable the optional boot helper (`vmfe-vgsp.service`), and load `vgsp.ko` right away:

```bash
vmfe host-setup --with-vgsp --load-vgsp --host-driver nvidia
# Omit --load-vgsp if you prefer activating on the next reboot
# Use --no-host-video for headless/compute-only hosts, or --host-driver none
```

### Composing a Dual-OS GPU Fleet (Ubuntu XFCE4 + Windows 10/11 Looking Glass)

Once `vmfe doctor` reports `OK`, spin up simultaneous Linux + Windows desktop VMs:

```bash
# Ubuntu 24.04 XFCE4 graphical desktop with OpenRM 570.144 on a 2 GiB vGSP slice (or --gpu none)
vmfe build -f examples/vmfe/VMfile.linux-desktop --gpu vgsp:2g --start

# Unattended Windows 10/11 + Looking Glass B8 + WHQL 572.83 on a 4 GiB vGSP slice (or --gpu none)
vmfe build -f examples/vmfe/VMfile.windows-desktop \
    --iso /var/lib/libvirt/images/vmfe/isos/win10-eval.iso \
    --gpu vgsp:4g --install

# Launch the native Multi-VM Wall IDE and switch to 2×1 or 2×2 Wall
noca-studio
```

See [docs/drivers.md](drivers.md) for host driver choices, Looking Glass B8 DXGI/IDD setup, and Linux/Windows guest GPU drivers.

---

## Environment Variables

| Variable | Default | Purpose |
| --- | --- | --- |
| `VMFE_HOME` | `/var/lib/libvirt/images/vmfe` | Disk images, templates, ISOs, shares, and VM metadata |
| `VMFE_RUN_DIR` | `/run/vmfe` | Per-VM `vmfe-guest` and QGA Unix sockets |
| `VMFE_CACHE` | `~/.cache/vmfe` | Cached cloud images and guest artifacts |
| `VMFE_VIRSH_URI` | `qemu:///system` | Libvirt connection URI |
| `VMFE_ASSETS_DIR` | auto-detected / `/usr/local/lib/vmfe` | Location of `guest/` and `scripts/` assets |
| `VMFE_VIEWER_BIN` | auto (`looking-glass-client` / `virt-viewer`) | Override desktop viewer binary |
| `VMFE_LG_CHANNEL` | auto-detected (`rc`) | Looking Glass Windows artifact channel (`rc`, `bleeding`, `stable`) |

---

## Troubleshooting

- **`cannot connect to libvirt (qemu:///system)`:** Ensure `libvirtd` (or `virtqemud`) is running (`sudo systemctl enable --now libvirtd`) and your user is in the `libvirt` group (`groups` — re-login after `usermod`).
- **`MISSING OVMF firmware`:** Install `ovmf` (Ubuntu/Debian) or `edk2-ovmf` (RHEL/AlmaLinux/Fedora).
- **`default` network inactive:** Run `sudo virsh net-start default && sudo virsh net-autostart default`.
- **Inspecting a VM directly:** Every VM's generated domain XML is at `/var/lib/libvirt/images/vmfe/vms/<name>.xml` and its serial console log is at `/var/lib/libvirt/images/vmfe/logs/<name>-serial.log`.
