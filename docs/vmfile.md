# VMfile Reference

A `VMfile` is a valid Dockerfile with optional `vmfe` VM directives. Standard
Dockerfile instructions (`FROM`, `ENV`, `ARG`, `WORKDIR`, `COPY`, `ADD`, `RUN`,
`LABEL`, `ENTRYPOINT`, `CMD`, `VOLUME`) are parsed and preserved; `# vmfe: key value`
comments or `LABEL org.vmfe.<key>=<value>` entries configure the virtual machine,
firmware, GPU, guest drivers, virtio-fs shares, and lifecycle hooks.

Run `vmfe export-dockerfile <VMfile>` to print a strictly standard Dockerfile
without `# vmfe:` comments. The same `VMfile` can be built directly with
`docker build -f VMfile .`.

When passing a directory to `vmfe build`, `vmfe` searches for `VMfile`,
`vmfile`, `Dockerfile`, and `Containerfile` in that order.

## Directive syntax

Comments starting with `# vmfe:` are recognized anywhere at the start of a line
and ignored by Docker:

```dockerfile
FROM windows:10
# vmfe: name win-desktop
# vmfe: gpu passthrough:0000:01:00.0
# vmfe: display looking-glass
# vmfe: driver auto
```

Equivalent portable `LABEL` form:

```dockerfile
LABEL org.vmfe.name="win-desktop" org.vmfe.display="looking-glass"
```

## VM directives (`# vmfe: key value`)

| Key | Default | Description |
| --- | --- | --- |
| `name` | file stem | VM name (`[A-Za-z0-9][A-Za-z0-9_.-]{0,62}`) |
| `os` | `linux` | `linux` or `windows` (auto-detected from `FROM` / ISO name too) |
| `image` | from `FROM` | Linux base qcow2 path, URL, or cloud alias: `ubuntu:24.04`, `ubuntu:22.04`, `debian:12` |
| `iso` | none | Installer ISO path for unattended Windows (or ISO-based) install |
| `cpu` / `cpus` | `4c1t` | `N`, `NcMt`, `NcMtMs`, or `cores=4,threads=1,sockets=1` |
| `memory` | `4096M` | Guest RAM (`2G`, `4096M`, or MiB integer) |
| `disk` | `20G` Linux / `64G` Windows (`8G` microVM) | Primary qcow2 disk size (explicit sizes are always honored) |
| `kernel` | current | Requested guest kernel version installed by Linux provisioning |
| `driver` | `auto` | Guest GPU driver: `auto` (`nvidia` if a GPU is attached, else `none`), `nvidia`, `nvidia-windows`, `nvdriver`, `nvdriver-windows`, `nouveau`, `none`; optional `@version` |
| `gpu` | none | GPU attachment, repeatable: `passthrough:<PCI BDF>`, `sriov:auto`, `mdev:<type-substring>`, `vgsp:auto\|1g\|2g\|4g`, `none` |
| `firmware` | `uefi` | `uefi` (OVMF), `uefi-secure` (OVMF Secure Boot + MS keys), `bios`, `seabios` |
| `tpm` | `true` | TPM 2.0 emulator (`swtpm`, `tpm-crb`; disabled automatically for BIOS) |
| `display` | `spice` | `spice`, `looking-glass` (Windows IVSHMEM + SPICE audio), `vnc`, `none` |
| `desktop` | `none` | Linux graphical desktop environment: `xfce` (XFCE4 + LightDM auto-login + no-DPMS) or `none` |
| `airgap` / `airgapped` | `false` | Build VM with zero network interfaces (`0 NICs` at hypervisor level; `vmfe-guest` still works over `virtio-serial`) |
| `looking_glass` | `false` | Boolean shorthand for `display looking-glass` / `spice` |
| `share` | none | `virtio-fs` share, repeatable: `host[:guest[:tag[:ro\|rw]]]` (Windows: `host:C:\vmfe:tag`) |
| `microvm` | `false` | Minimal guest profile (caps CPU to 2, RAM to 2G, default disk to 8G, skips `spice-vdagent`) |
| `template` | none | Base a VM on an existing TemplateVM (instant CoW clone) |
| `disposable` | `false` | Mark as a disposable profile, or `disposable <template>` |
| `docker` | `false` | Install and enable Docker inside a Linux guest |
| `docker_image` | none | Docker image to import from host via `virtio-fs` (or pull), repeatable |
| `disk_bus` | `auto` | `auto` (`virtio` for Linux, `sata` for Windows), `virtio`, `sata`, `scsi` |
| `video` | `auto` | `auto`, `none`, `virtio`, `vga`, `qxl` |
| `nic` | DHCP | Static NIC config applied by MAC (e.g. `mac=52:54:00:...,ip=192.168.122.50/24,gateway=192.168.122.1`) |
| `usb` | none | USB passthrough, repeatable: `vendor:product` hex (e.g. `046d:c52b`) |
| `blacklist_pci` | none | PCI BDF substring to skip during automatic GPU/mdev selection |
| `ssh_port` | `22` | SSH port metadata (also expanded as `#ssh#` in host hooks) |
| `spice_port` | auto | Fixed SPICE TCP port for viewers / Looking Glass |
| `user` | `ubuntu` (Linux), `vmfe` (Windows) | Guest login username |
| `password` | `vmfe` | Guest password (Windows logon + optional Linux `--ssh-pwauth`) |
| `lang` | `en-US` | Windows locale |
| `product_key` | none | Optional Windows product key |
| `install` | `false` | Start unattended Windows install immediately during build |
| `host_driver` | `nvidia` | Optional metadata hint for `--with-vgsp` host setup |
| `autostart` | `false` | Enable `virsh autostart` for the defined domain |

## Lifecycle hooks

Host hooks execute via `bash -c` on the host (prefix with `sudo:` to run via `sudo -n`) with placeholder expansion: `#uuid#`, `#ssh#`, `#ip#`, `#name#`, `#guest#`. Full shell syntax (pipes, redirects, `&&`) is preserved.

- `hook_start` (alias `startup_command`): host command after VM start
- `hook_stop` (alias `teardown_command`): host command before VM stop
- `guest_start`, `guest_stop`, `guest_install`, `guest_run`: commands executed inside the guest via `vmfe-guest`
