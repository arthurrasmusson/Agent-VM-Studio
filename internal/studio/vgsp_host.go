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

// VGSPHostInfo reports host Open-IOV vgsp.ko readiness.
type VGSPHostInfo struct {
	Installed  bool               `json:"installed"`
	Loaded     bool               `json:"loaded"`
	RMInitDone bool               `json:"rm_init_done"`
	MdevTypes  []libvirt.MdevType `json:"mdev_types"`
}

// InspectVGSPHost checks whether vgsp.ko is installed, loaded, and exposing mdev types.
func InspectVGSPHost() VGSPHostInfo {
	loaded := fileExistsPath("/sys/module/vgsp")
	installed := loaded || hasVGSPModuleInstalled()
	rmReady := false
	if loaded {
		if raw, err := os.ReadFile("/sys/kernel/debug/vgsp/gsp-phys-state"); err == nil {
			rmReady = strings.Contains(string(raw), "rm_init_done=1")
		}
	}
	return VGSPHostInfo{
		Installed:  installed,
		Loaded:     loaded,
		RMInitDone: rmReady,
		MdevTypes:  libvirt.AllMdevTypes(libvirt.DetectGPUs()),
	}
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

// EnsureVGSPHost loads vgsp.ko on the host via scripts/vmfe-vgsp-boot.sh when installed and not yet loaded.
func EnsureVGSPHost(ctx context.Context, hostDriver string) (string, error) {
	if fileExistsPath("/sys/module/vgsp") {
		return "vgsp already loaded", nil
	}
	if !hasVGSPModuleInstalled() {
		return "", fmt.Errorf("vgsp.ko not installed on host (run `vmfe host-setup --with-vgsp`)")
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

func specWantsVGSP(spec libvirt.VMSpec) bool {
	for _, g := range spec.GPU {
		low := strings.ToLower(strings.TrimSpace(g))
		if strings.HasPrefix(low, "vgsp") || strings.HasPrefix(low, "mdev") {
			return true
		}
	}
	return false
}
