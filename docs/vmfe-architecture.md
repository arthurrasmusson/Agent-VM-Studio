# `vmfe` Architecture & Interoperability

`vmfe` is a thin, unopinionated orchestration frontend on top of standard
**libvirt / QEMU / KVM**. It owns no custom hypervisor, no proprietary daemon,
and no custom virtual-machine format:

- Every VM is a standard libvirt domain under `qemu:///system` (persisted XML at `/var/lib/libvirt/images/vmfe/vms/<name>.xml`).
- Disks are plain `qcow2` overlays (`qemu-img`).
- Guest filesystems are standard `virtio-fs` mounts (`virtiofsd`).
- Desktops use standard `looking-glass-client`, `virt-viewer`, or SPICE/VNC.
- GPUs use standard libvirt `<hostdev>` (PCI passthrough, SR-IOV, or VFIO `mdev`).

---

## Design Principles & Boundary with Open-IOV

1. **Libvirt is the source of truth.** `vmfe` is not a replacement for `libvirt` or `virsh`. You can inspect, edit, snapshot, or manage any VM created by `vmfe` with standard `virsh` or `virt-manager`.
2. **Zero lock-in with `vgsp`.**
   - `vgsp.ko` (`open-iov`) does **not** depend on `vmfe` in any way. Open-IOV will never restrict core virtualization functionality to `vmfe` without making it directly available to QEMU, libvirt, and other virtualization tools.
   - `vmfe` does **not** require `vgsp`. It works identically for CPU VMs, AMD/Intel/NVIDIA VFIO PCI passthrough, SR-IOV, and any VFIO `mdev` provider.
3. **Human + Agent parity.** Every command provides readable terminal output for humans and structured `--json` output for scripts and AI agents.

---

## Components

| Component | Path | Responsibility |
| --- | --- | --- |
| **`vmfe` CLI** (Go) | `cmd/vmfe/`, `cmd/vm_libvirt*.go` | Simple human + `--json` CLI for host checks, VM builds, lifecycle, `run`, `disp`, `shell`, `view`, `template`, and `docker` helpers. |
| **Core orchestration** (Go) | `internal/libvirt/` | `VMfile` parser, libvirt domain XML generator, `virsh` wrapper, vendor-neutral GPU/mdev discovery & rollback, cloud-init & Windows `Autounattend.xml` ISO builders, TemplateVM/Disposable CoW lifecycle, `GuestClient`, and Docker migration helper. |
| **`vmfe-guest`** (Rust) | `guest/vmfe-guest/` | Tiny zero-runtime-deps NDJSON guest agent over `virtio-serial` (`org.vmfe.guest` on Linux, `\\.\Global\org.vmfe.guest` overlapped I/O on Windows). Handles `ping`, `info`, `exec` (streaming, timeouts, detached PID exit-code tracking, GUI env), `wait_pid`, `kill_pid` (process group), `read_file`, `write_file`, `mount_share`, `set_network`, `docker`, and `shutdown`/`reboot`. |
| **NOCA interop** (Go) | `main.go`, `cmd/vm.go`, `internal/vm/`, `internal/vmtransfer/virtiofs.go` | Registers libvirt VMs as `vm.KindLibvirt` in `~/.noca/vms.yaml`, enabling OpenShell agent sandboxes, MCP, TUI, VM dashboard, and zero-SSH `virtio-fs` file transfers (`noca transfer`). |
| **Host & guest scripts** | `scripts/vmfe-*`, `guest/linux/`, `guest/windows/` | Unopinionated `vmfe-host-setup.sh` (with opt-in `--with-vgsp`), optional `vmfe-vgsp-boot.sh`, Linux cloud-init `provision.sh`, and Windows `provision.ps1` + `install-driver.ps1`. |

---

## `vmfe-guest` Wire Protocol (`org.vmfe.guest`)

Line-delimited JSON (NDJSON) over the QEMU `virtio-serial` Unix socket (`/run/vmfe/<vm>.agent.sock`):

```json
-> {"id": 1, "cmd": "ping"}
<- {"id": 1, "ok": true, "result": {"agent": "vmfe-guest/0.1.0", "os": "linux", "pong": true}}

-> {"id": 2, "cmd": "exec", "argv": ["/bin/uname", "-a"], "stream": true}
<- {"id": 2, "event": true, "stream": "stdout", "data": "Linux vmfe-microvm ...\n"}
<- {"id": 2, "ok": true, "result": {"exit_code": 0, "pid": 1234, "stdout": "", "stderr": ""}}
```

Supported commands: `ping`, `info`, `exec`, `wait_pid`, `kill_pid`, `read_file`, `write_file`, `mount_share`, `set_network`, `docker`, `shutdown`, `reboot`.

---

## TemplateVMs & Disposable Clones

1. `vmfe template mark <vm> <tpl>` (or `vmfe build --template <tpl>`) moves the stopped VM's qcow2 disk + NVRAM into `/var/lib/libvirt/images/vmfe/templates/<tpl>/` and marks `disk.qcow2` read-only (`0444`).
2. `vmfe template clone <tpl> <app>` creates a thin CoW overlay (`qemu-img create -b`) backed by the immutable template and defines a persistent libvirt domain.
3. `vmfe disp <tpl> [--share DIR] [--gui] -- <cmd>` creates a transient CoW overlay, launches it via `virsh create`, runs the command (optionally coupled to Looking Glass / SPICE viewer lifecycle), and destroys the domain, overlay disk, NVRAM, `swtpm` state, and IVSHMEM file on exit.

---

## Functional Experiments

Features clearly positioned as optional convenience helpers / experiments on top of standard libvirt:

- **Docker service + named-volume migration (`vmfe docker move`):** Snapshots a container with `docker commit`, streams the image and named volume tarballs across a `virtio-fs` share, recreates the container on the target with matching env/labels/ports/volumes/healthcheck, verifies it is running, and optionally removes the source.
- **Unattended Windows 10/11 + Looking Glass B8 IDD (`vmfe build --iso ... --install`):** Generates a single-pass UEFI GPT `Autounattend.xml` + OEM ISO staging `vmfe-guest.exe`, WinFsp, `VirtioFsSvc`, and prebuilt Looking Glass B8 IDD with automatic Authenticode trust.
- **NOCA agent interoperability (`noca vm ...` / `noca sandbox link`):** Connects any `vmfe` libvirt VM directly to OpenShell sandboxes, MCP tools, guardrails, and the NOCA TUI.
