// SPDX-License-Identifier: Apache-2.0

package studio

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/NVIDIA/NOCA/internal/libvirt"
)

// VGSPHostInfo reports host Open-IOV (vgsp.ko or open-iov-rs vgpu_rs.ko) readiness.
type VGSPHostInfo struct {
	Backend    string             `json:"backend,omitempty"` // "vgpu_rs" | "vgsp" | ""
	Installed  bool               `json:"installed"`
	Loaded     bool               `json:"loaded"`
	RMInitDone bool               `json:"rm_init_done"`
	MdevTypes  []libvirt.MdevType `json:"mdev_types"`
}

// InspectVGSPHost checks whether open-iov-rs (vgpu_rs.ko) or vgsp.ko is installed, loaded, and exposing mdev types.
func InspectVGSPHost() VGSPHostInfo {
	mdevTypes := libvirt.AllMdevTypes(libvirt.DetectGPUs())
	if fileExistsPath("/sys/module/vgpu_rs") {
		matched := libvirt.FilterVgpuRSMdevTypes(mdevTypes)
		return VGSPHostInfo{
			Backend:    "vgpu_rs",
			Installed:  true,
			Loaded:     true,
			RMInitDone: len(matched) > 0,
			MdevTypes:  matched,
		}
	}
	loaded := fileExistsPath("/sys/module/vgsp")
	hasVgpuRS := hasKernelModuleInstalled("vgpu_rs")
	installed := loaded || hasVGSPModuleInstalled() || hasVgpuRS
	rmReady := false
	backend := ""
	if loaded {
		backend = "vgsp"
		if raw, err := os.ReadFile("/sys/kernel/debug/vgsp/gsp-phys-state"); err == nil {
			rmReady = strings.Contains(string(raw), "rm_init_done=1")
		}
	} else if hasVgpuRS && !hasVGSPModuleInstalled() {
		backend = "vgpu_rs"
	}
	return VGSPHostInfo{
		Backend:    backend,
		Installed:  installed,
		Loaded:     loaded,
		RMInitDone: rmReady,
		MdevTypes:  mdevTypes,
	}
}

func hasKernelModuleInstalled(mod string) bool {
	modinfo := "/usr/sbin/modinfo"
	if !fileExistsPath(modinfo) {
		p, err := exec.LookPath("modinfo")
		if err != nil {
			return false
		}
		modinfo = p
	}
	return exec.Command(modinfo, mod).Run() == nil
}

func hasVGSPModuleInstalled() bool {
	modinfo := "/usr/sbin/modinfo"
	if !fileExistsPath(modinfo) {
		p, err := exec.LookPath("modinfo")
		if err != nil {
			return false
		}
		modinfo = p
	}
	return exec.Command(modinfo, "vgsp").Run() == nil
}

// EnsureVGSPHost ensures an Open-IOV host module (vgpu_rs.ko or vgsp.ko) is loaded.
func EnsureVGSPHost(ctx context.Context, hostDriver string) (string, error) {
	if fileExistsPath("/sys/module/vgpu_rs") {
		return "vgpu_rs (open-iov-rs) already loaded", nil
	}
	if fileExistsPath("/sys/module/vgsp") {
		return "vgsp already loaded", nil
	}
	if !hasVGSPModuleInstalled() {
		if hasKernelModuleInstalled("vgpu_rs") {
			return "", fmt.Errorf("open-iov-rs (vgpu_rs.ko) is installed but not loaded (run `sudo vgpu-rs-ctl.sh load <BDF>` with hazard_ack=1)")
		}
		return "", fmt.Errorf("vgsp.ko not installed on host (run `vmfe host-setup --with-vgsp` or load open-iov-rs vgpu_rs.ko)")
	}
	script := filepath.Join(libvirt.AssetsRoot(), "scripts", "vmfe-vgsp-boot.sh")
	if !fileExistsPath(script) {
		return "", fmt.Errorf("vmfe-vgsp-boot.sh not found at %s", script)
	}
	if strings.TrimSpace(hostDriver) == "" {
		hostDriver = "nvidia"
	}
	tctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(tctx, "sudo", "-n", "bash", script, "--host-driver", hostDriver)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("load vgsp: %s: %w", truncateStr(strings.TrimSpace(string(out)), 500), err)
	}
	return strings.TrimSpace(string(out)), nil
}

func specWantsVgpuRS(spec libvirt.VMSpec) bool {
	for _, g := range spec.GPU {
		low := strings.ToLower(strings.TrimSpace(g))
		if strings.HasPrefix(low, "vgpu_rs") || strings.HasPrefix(low, "openiov") {
			return true
		}
	}
	return false
}

func specWantsVGSP(spec libvirt.VMSpec) bool {
	for _, g := range spec.GPU {
		low := strings.ToLower(strings.TrimSpace(g))
		if strings.HasPrefix(low, "vgsp") || strings.HasPrefix(low, "mdev") ||
			strings.HasPrefix(low, "vgpu_rs") || strings.HasPrefix(low, "openiov") {
			return true
		}
	}
	return false
}
