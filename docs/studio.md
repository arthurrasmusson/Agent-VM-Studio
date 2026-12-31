# NOCA Studio Desktop IDE Guide

**NOCA Studio** is a native Linux desktop GUI built around **Looking Glass**, **`vmfe` (standard libvirt/QEMU/KVM)**, **NOCA**, and **OpenCode-style AI prompting** so you can view, interact with, and orchestrate **multiple VMs simultaneously** using multimodal Computer-Use models and parallel AI agent swarms.

---

## Launching NOCA Studio

```bash
# Native GTK + WebKit desktop window (default)
noca-studio

# Or via the noca CLI:
noca studio

# Open in your default web browser instead of the native window:
noca-studio --web

# Run headless HTTP/WebSocket backend only (e.g. over SSH port forwarding):
noca-studio --headless --addr 127.0.0.1:7740

# Run the built-in MCP server over stdio for OpenCode / Claude / Codex:
noca-studio mcp
```

Desktop menu installation:

```bash
make install-desktop
```

---

## Architecture

```text
┌─────────────────────────────────────────────────────────────────────────┐
│                    noca-studio (Native GTK/WebKit Desktop)              │
│  ┌──────────────┐  ┌─────────────────────────────┐  ┌────────────────┐ │
│  │  VM Fleet    │  │ Multi-VM Looking Glass Wall │  │ OpenCode-Style │ │
│  │  Templates   │  │  1×1 · 2×1 · 2×2 · 3×3      │  │ Prompt Console │ │
│  │  Swarms      │  │  LGMP / QEMU FB + QMP Input │  │  Computer-Use  │ │
│  │  Sessions    │  │  Dock/Pop Native LG Client  │  │  OpenCode MCP  │ │
│  │              │  ├─────────────────────────────┤  │  Swarm · NOCA  │ │
│  │              │  │ IDE Drawer: Shell · Files · │  │  Pause/Inject  │ │
│  │              │  │ VMfile Builder · Swarm Board│  │  Approve/Deny  │ │
│  └──────────────┘  └─────────────────────────────┘  └────────────────┘ │
└───────────────────────────────┬─────────────────────────────────────────┘
                                │ HTTP REST + WebSocket (/ws) + SQLite
┌───────────────────────────────▼─────────────────────────────────────────┐
│                     internal/studio (Go Backend)                        │
│  LGMP Reader (/dev/shm/vmfe-kvmfr-*) · QEMU Screendump · QMP Input      │
│  Looking Glass Manager · Computer-Use Loop · OpenCode Bridge · Swarm    │
│  Embedded MCP Server (noca-studio mcp) · SQLite (~/.local/share/...)    │
└───────────────────────────────┬─────────────────────────────────────────┘
                                │
        ┌───────────────────────┼───────────────────────┐
        ▼                       ▼                       ▼
   libvirt / QEMU         vmfe-guest (Rust)       NOCA Router / OpenCode
  (standard virsh)    (org.vmfe.guest serial)     (Vision + Tool LLMs)
```

---

## Native Looking Glass, SPICE & Multi-VM Wall

`noca-studio` runs as a **100% native Linux GTK3 + WebKit2 desktop application** (`internal/studio/shell.py`) with full guest-framerate hardware display embedding — never a slow screenshot-polling browser wrapper:

1. **Zero-copy embedded Looking Glass B8-rc1 (`Windows / GPU VMs`)**: When a VM has a KVMFR shared memory device (`/dev/shm/vmfe-kvmfr-<vm>`), `noca-studio` embeds a borderless `looking-glass-client` directly over the VM tile via X11 `WM_TRANSIENT_FOR` docking (`lgmp:shmDevice`, `lgmp:allowDMA=no`, `win:fpsMin=-1`, `win:jitRender=yes`) for full native guest framerate (D3D11 DXGI capture or B8 IDD).
   - **Mouse & keyboard:** Click inside any Looking Glass VM tile to focus & capture smooth 1000 Hz mouse and keyboard immediately (`input:captureOnFocus=yes`, `input:grabKeyboard=yes`, `spice:input=yes`). Press **`Right-Ctrl`** (`-m 97`) at any time to release back to the host.
2. **Native embedded `SpiceClientGtk` (`Linux / SPICE VMs`)**: Non-KVMFR VMs with SPICE automatically embed a full-framerate `SpiceClientGtk.Display` directly inside the tile (`scaling=True`, zero-click seamless absolute mouse tracking; click to focus keyboard).
3. **Multi-VM Wall & Seamless Fullscreen**: Switch live between **`1×1`**, **`2×1`**, **`2×2`**, **`3×3`**, and **`ALL`** auto-wall layouts. Press **`F11`** (or double-click a tile) for edge-to-edge native fullscreen with a floating translucent hover HUD (`Switch VM`, `Looking Glass`, **`✦ AI Agent` (`Ctrl+Space`)** slide-over prompt panel, `Exit Fullscreen`).
4. **Lossless Vision Screenshots**: `vm_screenshot` captures directly from LGMP shared memory when active, with automatic QEMU `screendump` and Windows DXGI/GDI fallback for `-vga none` GPU VMs.

---

## Prompting Modes, Tools & Slash Commands

| Mode | Engine | Best for |
| --- | --- | --- |
| **Computer-Use** | Built-in multimodal OpenAI/Anthropic loop with **29 VM & swarm tools** (`vm_list`, `vm_screenshot`, `vm_click`, `vm_drag`, `vm_scroll`, `vm_type`, `vm_key`, `vm_exec`, `vm_read_file`, `vm_write_file`, `vm_list_dir`, `vm_start`, `vm_stop`, `vm_delete`, `vm_build`, `vm_wait_install`, `vm_set_airgap`, `vm_transfer_file`, `vm_mark_template`, `vm_clone_template`, `vm_spawn_disposable`, `vm_list_presets`, `vm_list_templates`, `vm_list_media`, `vm_open_viewer`, `swarm_launch`, `swarm_status`, `host_vgsp_ensure`, `host_script`) | End-to-end VM composition, cross-OS workflows, airgapped security analysis, and visual desktop automation |
| **OpenCode** | Runs `opencode run --format json` automatically wired to `noca-studio mcp` | Full OpenCode agent workflows with native access to VM screens, clicks, shell exec, files, and swarm launch |
| **Swarm** | Multi-VM Swarm Orchestrator (`coordinator`, `parallel`, `pipeline`) | Parallel tasks across existing Linux + Windows VMs or auto-spawned ephemeral CoW disposable VMs |
| **NOCA** | Delegates to `noca task start` on linked NOCA OpenShell sandboxes | Managed NOCA policy-enforced sandbox tasks |

**Slash Commands:** `/swarm <goal>`, `/build <preset> <name>`, `/screenshot`, `/exec <cmd>`, `/spawn <template> [count]`, `/lg`, `/start`, `/stop`, `/model`, `/clear`.
**Mentions:** Type `@` to target specific VMs inline (e.g. `@win-desktop @ubuntu-dev compare GPU telemetry and transfer report`).
**Shortcuts:** `F11` Fullscreen Focused VM · `Ctrl+Space` Fullscreen AI Slide-Over · `Right-Ctrl` Release Looking Glass Capture · `Ctrl+K` Command Palette · `Ctrl+B` Toggle Sidebar · `Ctrl+Enter` Send Prompt.

---

## External MCP Integration (`opencode`, `claude`, `codex`)

Point any MCP client at `noca-studio mcp` to expose **21 tools** (live Looking Glass screenshots, QMP mouse/keyboard control, `vmfe-guest` shell/files, `vm_transfer_file`, `vm_set_airgap`, `vm_build`, `vm_delete`, `host_vgsp_ensure`, and `swarm_launch`):

```json
{
  "mcp": {
    "noca-studio": {
      "type": "local",
      "command": ["noca-studio", "mcp"],
      "enabled": true
    }
  }
}
```
