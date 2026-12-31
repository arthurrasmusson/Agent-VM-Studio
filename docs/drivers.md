# GPUs, Drivers, Firmware, and Desktop Viewing

`vmfe` is **GPU-backend agnostic**: it emits standard libvirt `<hostdev>` XML and works with CPU-only VMs, vendor-neutral VFIO PCI passthrough, SR-IOV virtual functions, any VFIO mediated-device (`mdev`) provider, or optionally [Open-IOV `vgsp`](https://open-iov.org).

> **Boundary with Open-IOV `vgsp`:** `vmfe` does not require `vgsp`, and `vgsp` does not require `vmfe`. Any GPU feature supported by `vgsp` works identically with plain `virsh`, `virt-manager`, or QEMU.

---

## Attaching a GPU to a VM

Use `# vmfe: gpu <spec>` in a `VMfile` or `--gpu <spec>` on `vmfe build`:

| Spec | Mechanism | Works with |
| --- | --- | --- |
| `none` | No GPU attached | Any host (CPU/microVMs) |
| `passthrough:0000:01:00.0` | `<hostdev type='pci' managed='yes'>` | Any PCIe GPU (AMD, Intel, NVIDIA) on an IOMMU-enabled host |
| `sriov:auto` | `<hostdev type='pci' managed='yes'>` on first available VF | Any SR-IOV GPU exposing `virtfn*` |
| `mdev:<type-substring>` | `<hostdev type='mdev' model='vfio-pci'>` | Any host `mdev` driver (Intel GVT-g, `vgsp`, etc.) |
| `vgsp:auto\|1g\|2g\|4g` | Convenience alias for `mdev` profile selection | Optional Open-IOV `vgsp` hosts |

Pass `--gpu none` to `vmfe build` to strip any `# vmfe: gpu` directive defined in a `VMfile`.

Check all detected host GPUs (NVIDIA, AMD, Intel, etc.) and any available `mdev` profiles with:

```bash
vmfe info
```

---

## Optional: Open-IOV `vgsp` Host Helper

If you choose to use Open-IOV `vgsp`, you can either install `vgsp-dkms` manually from [open-iov releases](https://github.com/arthurrasmusson/open-iov/releases) or use `vmfe`'s opt-in host helper:

```bash
# Install vgsp-dkms, enable boot service, and load vgsp.ko immediately (no reboot required):
vmfe host-setup --with-vgsp --load-vgsp --host-driver nvidia

# Or install and activate on the next reboot:
vmfe host-setup --with-vgsp --host-driver nvidia
```

This writes `/etc/vmfe/host.conf` and enables `vmfe-vgsp.service`, which runs `scripts/vmfe-vgsp-boot.sh` on boot (or immediately with `--load-vgsp`):

1. Selects the NVIDIA GPU (or `VMFE_GPU_BDF`).
2. Unbinds it from its current driver and loads `vfio`, `vfio_iommu_type1`, `mdev`, and `vgsp` with architecture-matched GSP firmware.
3. Waits for `rm_init_done=1` and arms the host RM ladder (`5 -> 3 -> 4`) on Turing/Ampere/Ada (skipped on Blackwell `gb202`).
4. When host video is enabled, binds the chosen host driver to virtual PCI function `8000:00:00.0`.

| `--host-driver` | Host module on `8000:00:00.0` | Notes |
| --- | --- | --- |
| `nvidia` | Stock `nvidia` stack (`nvidia`, `nvidia_uvm`, `nvidia_modeset`, `nvidia_drm`) | Loads `vgsp_host_video=1` |
| `nvdriver` | `nvidia_rs` (+ modeset/drm if present) | Clean-room Rust host driver |
| `nouveau` | In-kernel `nouveau` | Ensure nouveau is not blacklisted |
| `none` | None (`vgsp_host_video=0`) | Compute-only host; guest vGPUs still work |

Pass `--no-host-video` to force `vgsp_host_video=0` regardless of `--host-driver`. To skip the boot service once at boot, add `vmfe.skip_vgsp` to the kernel command line.

---

## Guest GPU Drivers

Set `# vmfe: driver <mode>[@version]` in the `VMfile` (or `--driver` on `vmfe build`). The default `auto` installs `nvidia` when a GPU is requested and `none` otherwise.

| Driver | Guest OS | Install behavior |
| --- | --- | --- |
| `none` | Linux, Windows | Leaves default/distro display driver untouched (recommended for AMD/Intel passthrough or CPU VMs) |
| `nvidia` | Linux | Writes `/etc/modprobe.d/nvidia-vgsp.conf` (`RMInstLoc{,2,3}=0xAAAAAAAA`, `options nvidia_uvm uvm_disable_hmm=1`), updates initramfs, installs exact OpenRM runfile (`570.144` default on `x86_64`, `-m=kernel-open`), and configures XFCE4/Xorg no-DPMS when `# vmfe: desktop xfce` is enabled |
| `nvidia` / `nvidia-windows` | Windows | Seeds `EnableGpuFirmware=1`, `RMInstLoc{,2,3,4}=0xaaaaaaaa`, `TdrDelay=30`, `MSISupported=1`, and `MessageNumberLimit=1` onto the newly created `Class\{4d36e968...}\000X` & `Services\nvlddmkm` keys during WHQL (`572.83` default) `pnputil /add-driver nv_dispi.inf /install` |
| `nvdriver` | Linux | Downloads latest `nvdriver` release and runs `install.sh` |
| `nvdriver-windows` | Windows | Enables `testsigning` and installs prebuilt `nvdriver-windows` MSI |
| `nouveau` | Linux | Blacklists `nvidia*` and loads `nouveau` |

---

## Firmware, TPM 2.0, and Paravirtual Devices

- **Firmware:** OVMF UEFI (`OVMF_CODE_4M.fd` + per-VM `OVMF_VARS`) by default on Q35 (`virt` + `AAVMF` on `arm64`). `# vmfe: firmware uefi-secure` enables Secure Boot with Microsoft keys; `# vmfe: firmware bios` disables UEFI and TPM.
- **TPM 2.0:** Enabled by default via `<tpm model='tpm-crb'><backend type='emulator' version='2.0'/></tpm>` (`swtpm`), ready for Windows 11.
- **Paravirtual devices:** `virtio-blk`/`virtio-scsi`, `virtio-net`, `virtio-rng`, `virtio-fs`, `virtio-serial` (`org.vmfe.guest` + `org.qemu.guest_agent.0`), SPICE `vdagent`, Hyper-V enlightenments, KVM clock, `host-passthrough` CPU topology, and `memfd` shared memory.
- **Emulator discovery:** Automatically resolves `/usr/bin/qemu-system-<arch>`, `/usr/libexec/qemu-kvm`, or `/usr/bin/qemu-kvm` across Debian/Ubuntu and RHEL/AlmaLinux/Fedora hosts.

---

## Looking Glass B8 (DXGI & IDD) and SPICE USB Audio

`vmfe` never compiles Looking Glass from source. On Windows guests with `# vmfe: display looking-glass`:

- **Hardware GPU / vGSP Windows VMs (`nvidia` driver):** `guest/windows/install-driver.ps1` configures **Looking Glass Host B8-rc1 (`capture=DXGI`, Direct3D 11)** directly over the native NVIDIA virtual display (`A083` / `DISPLAY\NVD0000`) for zero-copy full-framerate 3D/DirectX capture, disabling the fallback Indirect Display Device so D3D11/Unigine/CUDA workloads stream cleanly.
- **CPU / no-GPU Windows VMs:** Stages prebuilt B8 (`rc`) Windows IDD artifacts (`looking-glass-idd-setup.exe` installed silently with `/S /ivshmem` + Authenticode publisher trust + `LGIddInstall.exe install LGIdd LGInput`), with B7 host fallback if configured via `VMFE_LG_CHANNEL=stable`.
- Configures a 128 MiB IVSHMEM device at `/dev/shm/vmfe-kvmfr-<vm>` (`0666` permissions applied automatically on VM start), omits `usb-tablet` so Looking Glass SPICE relative mouse deltas route smoothly to the active PS/2 mouse (`Right-Ctrl` releases capture), and disables `virtio-balloon` (`<memballoon model='none'/>`) whenever a GPU or Looking Glass is attached.
- Enables Looking Glass B8 SPICE USB audio (`spice:audio=yes`, `spice:usbAudio=yes`) via `<redirdev bus='usb' type='spicevmc'/>` alongside classic ICH9 SPICE audio fallback.
- Embedded automatically inside `noca-studio` (`lgmp:shmDevice=/dev/shm/vmfe-kvmfr-<vm>`, `lgmp:allowDMA=no`, `input:captureOnFocus=yes`, `spice:input=yes`) or launched standalone via `vmfe view <vm>` (`vmfe view <vm> --dry-run` prints the exact command line).
