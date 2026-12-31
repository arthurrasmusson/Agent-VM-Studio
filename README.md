# NOCA Studio

**Multi-VM Looking Glass Desktop IDE, Computer-Use Prompting & AI Agent Swarm Workspace — built on `vmfe` (standard libvirt/QEMU/KVM) and `noca`.**

`noca-studio` combines:
1. **`noca-studio` (Desktop GUI IDE)** — a native Linux desktop workspace centered around **Looking Glass**, live multi-VM screen walls (`1×1`, `2×1`, `2×2`, `3×3`), interactive mouse/keyboard control, integrated guest shell & file browser, declarative `VMfile` builder, **OpenCode-style prompting** (`@vm` mentions, `/slash` commands, collapsible thinking, tool cards, screenshot zoom, live pause/inject/approve), multimodal **Computer-Use vision loops**, and a **Multi-VM AI Agent Swarm Orchestrator** (`coordinator`, `parallel`, `pipeline`, auto-spawning disposable VMs).
2. **`vmfe` (VM Front End CLI)** — boring, easy-to-use glue on top of standard `libvirt`/`virsh` (declarative `VMfile`, zero-SSH `vmfe-guest` over `virtio-serial`, unattended Linux & Windows 10/11 + Looking Glass B8 IDD, TemplateVMs & disposable clones, vendor-neutral GPU attachment, Docker container migration).
3. **`noca` (Agent Sandbox & Model Router CLI + MCP)** — derived from [NVIDIA NOCA](https://github.com/NVIDIA/NOCA) (Apache-2.0), plus `noca-studio mcp` exposing live Looking Glass screenshots, QMP input, `vmfe-guest` exec/files, and swarm dispatch directly to `opencode`, `claude`, or `codex`.

> **Independence & Scope:**
>
> - **Not a replacement for `libvirt` or `virsh`.** Every VM created by `noca-studio` / `vmfe` is plain libvirt domain XML under `qemu:///system`.
> - **Not coupled to any GPU backend.** Works with plain CPU/microVMs, vendor-neutral VFIO PCI passthrough (AMD, Intel, NVIDIA), SR-IOV VFs, any VFIO `mdev` provider, and optionally [Open-IOV `vgsp`](https://open-iov.org).
> - **Helper glue & IDE, not virtualization core.** Open-IOV `vgsp.ko` does **not** depend on `noca-studio` or `vmfe`; all core virtualization features remain 100% available to plain QEMU, `libvirt`, `virt-manager`, or any other wrapper.

---

## Quick Start from Scratch (2 Commands)

Full guide: **[docs/install.md](docs/install.md)** · Desktop IDE guide: **[docs/studio.md](docs/studio.md)**

```bash
# 1. Clone and run the all-in-one setup script (builds binaries, installs libvirt/KVM/GTK3/Looking Glass, desktop icon)
git clone https://github.com/arthurrasmusson/Agent-VM-Studio.git && cd Agent-VM-Studio
./scripts/quickstart.sh --sample-vm
# Optional: add --with-vgsp --load-vgsp to install & activate Open-IOV vgsp.ko immediately (no reboot required)
# Optional: add --linux-desktop and/or --windows-iso /path/to/win10.iso to compose GPU desktop VMs automatically

# 2. Launch the native NOCA Studio Desktop IDE
noca-studio
```

Prefer explicit step-by-step commands?

```bash
make install-desktop                     # Build & install noca-studio, vmfe, noca + GNOME launcher (~/.local)
./bin/vmfe host-setup                    # Add --with-vgsp --load-vgsp for optional Open-IOV vgsp GPU slicing
vmfe doctor && vmfe info                 # Verify KVM, libvirt, OVMF, swtpm, virtiofsd, GPUs
noca-studio                              # Or: noca-studio --headless --addr 127.0.0.1:7740
```

---

## Desktop GUI IDE Highlights (`noca-studio`)

| Capability | How it works |
| --- | --- |
| **Native Multi-VM Looking Glass + SPICE Wall** | 100% native Linux GTK3 + WebKit2 desktop app (never Chrome). View and control `1×1`, `2×1`, `2×2`, `3×3`, or `ALL` VMs simultaneously at **full guest framerate** — zero-copy borderless X11 **Looking Glass B8-rc1** (`DXGI` or `IDD`) for Windows/GPU VMs and native **`SpiceClientGtk`** embedding for Linux VMs, plus edge-to-edge **`F11` Fullscreen** with floating hover HUD & `Ctrl+Space` AI prompt slide-over. |
| **Direct Native Input + AI HUD** | Seamless zero-click absolute mouse inside `SpiceClientGtk` Linux VMs; click inside any Looking Glass pane to capture smooth 1000 Hz mouse & keyboard (**`Right-Ctrl`** releases cleanly). When an AI agent acts on a VM, live action badges and click reticles appear directly over the wall. |
| **OpenCode-Style Prompting & Vision** | Switch between **Computer-Use** (29 built-in tools including `vm_build`, `vm_delete`, `vm_exec`, `vm_transfer_file`, `vm_set_airgap`, `vm_screenshot`, `swarm_launch`), **OpenCode** (`opencode run --format json` wired to `noca-studio mcp`), **Swarm**, and **NOCA** modes. Supports `/swarm`, `/build`, `/screenshot`, `/exec`, `/spawn`, `/lg`, `@vm` mentions, collapsible reasoning, screenshot zoom, live **Pause / Resume / Inject / Stop**, and optional **Approve / Deny** tool gating. |
| **Multi-VM AI Agent Swarms** | Select multiple running VMs across Linux and Windows and/or auto-spawn `N` ephemeral CoW disposable VMs from any `vmfe` TemplateVM. Choose **Coordinator** (Plan → Parallel Workers → Synthesize), **Parallel Broadcast**, or **Pipeline Handoff**, watch every worker live on the Multi-VM Wall, and inspect the synthesized Markdown report in the Swarm Board. |
| **Integrated IDE Drawer** | **Guest Shell** (`vmfe-guest` over `virtio-serial`, works even on strictly 0-NIC airgapped VMs), **Guest Files** (browse/edit/save files across Linux & Windows guests), **VMfile Builder** (bundled presets + live streaming build logs), and **Swarm Board** — plus `Ctrl+K` Command Palette. |
| **Auto-Discovered Models + MCP** | Automatically discovers routes from `~/.local/share/opencode/auth.json`, `~/.noca/router.yaml`, `~/.config/opencode/opencode.jsonc`, and env vars, and lets you add any OpenAI-compatible (OpenRouter / vLLM / DGX Spark / Ollama) or Anthropic vision model. Run `noca-studio mcp` to expose 21 live VM/Looking Glass/Swarm tools to external OpenCode, Claude, or Codex agents. |

---

## CLI Quick Reference (`vmfe` & `noca`)

```bash
# Host readiness & GPU inspection (all vendors)
vmfe doctor
vmfe info

# Build & run a VM from a declarative VMfile
vmfe build -f examples/vmfe/VMfile.linux-microvm --start
vmfe run vmfe-microvm -- /bin/uname -a
vmfe shell vmfe-microvm
vmfe view vmfe-microvm

# Templates & ephemeral disposable VMs
vmfe stop vmfe-microvm
vmfe template mark vmfe-microvm ubuntu-base
vmfe disp ubuntu-base --no-share -- /bin/hostname

# NOCA CLI & agent sandboxes (uses ghcr.io/nvidia/noca; see hosted_docs/docs/quickstart/index.mdx)
noca studio                     # Launch NOCA Studio from noca CLI
noca vm list -o json
noca router status
```

---

## Documentation

- [docs/studio.md](docs/studio.md) — NOCA Studio Desktop IDE, Looking Glass integration, OpenCode MCP & Multi-VM Swarm guide
- [docs/install.md](docs/install.md) — Host prerequisites, build, desktop install, optional GPU backends
- [docs/vmfile.md](docs/vmfile.md) — `VMfile` specification and `# vmfe:` directives
- [docs/drivers.md](docs/drivers.md) — Host & guest GPU drivers, Looking Glass B8 IDD, optional Open-IOV `vgsp`
- [docs/vmfe-architecture.md](docs/vmfe-architecture.md) — Architecture, `vmfe-guest` protocol, NOCA interoperability
- [hosted_docs/docs/quickstart/index.mdx](hosted_docs/docs/quickstart/index.mdx) — Upstream NOCA sandbox & inference router quickstart

---

## Development & Verification

```bash
make binaries                  # Build bin/noca-studio, bin/vmfe, bin/noca
make guest guest-windows       # Rebuild Linux + Windows vmfe-guest Rust binaries
make test                      # Rust tests + Go test suite (-race)
make vet clippy cognit docs-check
make e2e-linux                 # Live Linux VM + virtio-fs + Docker + Template/Disposable E2E
make e2e-vgsp                  # Optional live Open-IOV vgsp GPU E2E
```

## License

Apache-2.0 — see [LICENSE](LICENSE), [NOTICE](NOTICE), and [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).
