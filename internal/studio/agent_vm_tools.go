// SPDX-License-Identifier: Apache-2.0

package studio

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/NVIDIA/NOCA/internal/libvirt"
)

var macAddrRE = regexp.MustCompile(`([0-9a-fA-F]{2}(?::[0-9a-fA-F]{2}){5})`)

func (ae *AgentEngine) dispatchLifecycleTool(ctx context.Context, name string, args map[string]any, defaultVM string) (string, string, bool, error) {
	vmName := strArg(args, "vm", defaultVM)
	switch name {
	case "vm_list_presets":
		b, _ := json.Marshal(ListVMfilePresets())
		return string(b), "", true, nil
	case "vm_list_templates":
		b, _ := json.Marshal(libvirt.ListTemplates())
		return string(b), "", true, nil
	case "vm_list_media":
		b, _ := json.Marshal(ListHostMedia())
		return string(b), "", true, nil
	case "vm_build":
		out, err := ae.toolVMBuild(ctx, args)
		return out, "", true, err
	case "vm_delete":
		if vmName == "" {
			return "", "", true, fmt.Errorf("vm is required")
		}
		if err := libvirt.DeleteVM(ctx, ae.Fleet.Virsh, vmName); err != nil {
			return "", "", true, err
		}
		ae.Hub.Publish(Event{Type: "fleet.update", VM: vmName})
		return fmt.Sprintf(`{"ok":true,"deleted":%q}`, vmName), "", true, nil
	case "vm_wait_install":
		out, err := ae.toolVMWaitInstall(ctx, vmName, args)
		return out, "", true, err
	case "vm_set_airgap":
		out, err := ae.toolVMSetAirgap(ctx, vmName, args)
		return out, "", true, err
	case "vm_transfer_file":
		out, err := ae.toolVMTransferFile(args)
		return out, "", true, err
	case "vm_mark_template":
		out, err := ae.toolVMMarkTemplate(ctx, vmName, args)
		return out, "", true, err
	case "vm_clone_template":
		out, err := ae.toolVMCloneTemplate(ctx, args)
		return out, "", true, err
	case "vm_open_viewer":
		out, err := ae.toolVMOpenViewer(ctx, vmName, args)
		return out, "", true, err
	case "swarm_launch":
		out, err := ae.toolSwarmLaunch(args)
		return out, "", true, err
	case "swarm_status":
		out, err := ae.toolSwarmStatus(args)
		return out, "", true, err
	case "host_vgsp_ensure":
		out, err := EnsureVGSPHost(ctx, strArg(args, "host_driver", "nvidia"))
		ae.Hub.Publish(Event{Type: "fleet.update"})
		return out, "", true, err
	case "host_script":
		out, err := ae.toolHostScript(ctx, args)
		return out, "", true, err
	default:
		return "", "", false, nil
	}
}

func (ae *AgentEngine) toolVMBuild(ctx context.Context, args map[string]any) (string, error) {
	spec, err := loadSpecForBuildTool(args)
	if err != nil {
		return "", err
	}
	applyBuildOverrides(&spec, args)
	if specWantsVgpuRS(spec) {
		if !fileExistsPath("/sys/module/vgpu_rs") {
			return "", fmt.Errorf("gpu spec requires open-iov-rs (vgpu_rs.ko), which is not loaded on host (load via `sudo vgpu-rs-ctl.sh load <BDF>` with hazard_ack=1)")
		}
	} else if specWantsVGSP(spec) && !InspectVGSPHost().Loaded {
		ae.Hub.Publish(Event{Type: "build.log", VM: spec.Name, Data: map[string]any{"line": "[agent] Loading Open-IOV vgsp.ko on host for GPU virtualization..."}})
		if _, err := EnsureVGSPHost(ctx, firstNonEmptyStr(spec.HostDriver, "nvidia")); err != nil {
			return "", err
		}
	}
	baseImage, iso := resolveBuildMedia(&spec, args)
	install := boolArg(args, "install", spec.EffectiveOS() == "windows")
	force := boolArg(args, "force", false)
	tplOut := strArg(args, "template_out", "")
	startAfter := boolArg(args, "start", true)

	ae.Hub.Publish(Event{Type: "build.log", VM: spec.Name, Data: map[string]any{"line": fmt.Sprintf("[agent] Building VM %q (os=%s, vcpus=%d, ram=%dMiB, airgapped=%v)...", spec.Name, spec.EffectiveOS(), spec.VCPUs(), spec.MemoryMB, spec.Airgapped)}})
	meta, err := libvirt.BuildVM(ctx, ae.Fleet.Virsh, spec, libvirt.BuildOptions{
		Name:           spec.Name,
		BaseImage:      baseImage,
		ISO:            iso,
		TemplateOut:    tplOut,
		Force:          force,
		Install:        install,
		FetchArtifacts: true,
	})
	if err != nil {
		ae.Hub.Publish(Event{Type: "build.log", VM: spec.Name, Data: map[string]any{"line": "[agent] Build failed: " + err.Error()}})
		return "", err
	}
	if startAfter && tplOut == "" && !ae.Fleet.Virsh.IsRunning(ctx, meta.Name) {
		c, err := libvirt.StartVM(ctx, ae.Fleet.Virsh, meta.Name, spec.EffectiveOS() == "linux", 2*time.Minute, true)
		if err != nil {
			return "", fmt.Errorf("built %s but failed to start: %w", meta.Name, err)
		}
		if c != nil {
			c.Close()
		}
	}
	ae.Hub.Publish(Event{Type: "build.log", VM: meta.Name, Data: map[string]any{"line": "[agent] VM ready: " + meta.Name, "done": true}})
	ae.Hub.Publish(Event{Type: "fleet.update", VM: meta.Name})
	return encodeBuildResult(ctx, ae.Fleet.Virsh, meta, tplOut), nil
}

func resolveBuildMedia(spec *libvirt.VMSpec, args map[string]any) (string, string) {
	baseImage := strArg(args, "base_image", "")
	iso := strArg(args, "iso", "")
	if baseImage == "" && spec.EffectiveOS() == "linux" && strings.Contains(strings.ToLower(spec.Image), "ubuntu") {
		baseImage = FindLocalUbuntuCloudImage()
	}
	if iso == "" && spec.EffectiveOS() == "windows" {
		iso = FindLocalWindowsISO()
	}
	return baseImage, iso
}

func encodeBuildResult(ctx context.Context, v *libvirt.Virsh, meta libvirt.VMMeta, tplOut string) string {
	res := map[string]any{
		"name":         meta.Name,
		"os":           meta.Spec.EffectiveOS(),
		"install_mode": meta.InstallMode,
		"installed":    meta.Installed,
		"airgapped":    meta.Spec.Airgapped,
		"template_out": tplOut,
		"running":      v.IsRunning(ctx, meta.Name),
		"ip":           v.DomIfAddr(ctx, meta.Name),
		"display":      meta.Spec.Display,
		"kvmfr":        meta.KVMFRName,
	}
	if meta.InstallMode {
		res["next_step"] = "Unattended Windows installer is running. You can work on other VMs in parallel and call vm_wait_install(vm=\"" + meta.Name + "\") to wait until Windows + Looking Glass B8 IDD provisioning finishes."
	}
	b, _ := json.Marshal(res)
	return string(b)
}

func loadSpecForBuildTool(args map[string]any) (libvirt.VMSpec, error) {
	vmfileText := strArg(args, "vmfile", "")
	if vmfileText == "" {
		preset := firstNonEmptyStr(strArg(args, "preset", ""), "linux-microvm")
		for _, p := range ListVMfilePresets() {
			if p.Name == preset || "VMfile."+p.Name == preset {
				vmfileText = p.Content
				break
			}
		}
		if vmfileText == "" {
			return libvirt.VMSpec{}, fmt.Errorf("unknown VMfile preset %q (call vm_list_presets to see available presets)", preset)
		}
	}
	tmp, err := os.CreateTemp("", "noca-studio-build-*")
	if err != nil {
		return libvirt.VMSpec{}, err
	}
	p := tmp.Name()
	_, _ = tmp.WriteString(vmfileText)
	_ = tmp.Close()
	defer func() { _ = os.Remove(p) }()
	return libvirt.ParseVMfile(p)
}

func applyBuildOverrides(spec *libvirt.VMSpec, args map[string]any) {
	if n := strArg(args, "name", ""); n != "" {
		spec.Name = n
	}
	if c := intArg(args, "cores", 0); c > 0 {
		spec.Cores = c
	}
	if m := intArg(args, "memory_mb", 0); m > 0 {
		spec.MemoryMB = m
	}
	if d := intArg(args, "disk_gb", 0); d > 0 {
		spec.DiskGB = d
	}
	if boolArg(args, "airgapped", false) {
		spec.Airgapped = true
	}
	if gpu := strArg(args, "gpu", ""); gpu != "" {
		if strings.EqualFold(gpu, "none") {
			spec.GPU = nil
		} else {
			spec.GPU = []string{gpu}
		}
	}
	if drv := strArg(args, "driver", ""); drv != "" {
		spec.Driver = strings.ToLower(drv)
	}
	if ver := strArg(args, "driver_version", ""); ver != "" {
		spec.DriverVersion = ver
	}
	if desk := strArg(args, "desktop", ""); desk != "" {
		spec.Desktop = strings.ToLower(desk)
	}
	for _, sh := range stringSliceArg(args, "shares") {
		spec.Shares = append(spec.Shares, libvirt.ParseShare(sh))
	}
}

func (ae *AgentEngine) toolVMWaitInstall(ctx context.Context, vmName string, args map[string]any) (string, error) {
	if vmName == "" {
		return "", fmt.Errorf("vm name is required")
	}
	timeoutSec := clampInt(intArg(args, "timeout_sec", 2400), 30, 3600)
	tplOut := strArg(args, "template_out", "")
	startAfter := boolArg(args, "start_after", tplOut == "")

	ae.Hub.Publish(Event{Type: "build.log", VM: vmName, Data: map[string]any{"line": fmt.Sprintf("[agent] Waiting for %s unattended installation + Looking Glass provisioning (timeout %ds)...", vmName, timeoutSec)}})
	meta, err := libvirt.WaitInstallVM(ctx, ae.Fleet.Virsh, vmName, tplOut, time.Duration(timeoutSec)*time.Second)
	if err != nil {
		return "", err
	}
	agentReady := false
	if startAfter && tplOut == "" {
		c, err := libvirt.StartVM(ctx, ae.Fleet.Virsh, vmName, true, 4*time.Minute, true)
		if err != nil {
			return "", fmt.Errorf("installed %s but failed to boot provisioned desktop: %w", vmName, err)
		}
		if c != nil {
			agentReady = true
			c.Close()
		}
	}
	ae.Hub.Publish(Event{Type: "build.log", VM: vmName, Data: map[string]any{"line": "[agent] Installation complete & ready: " + vmName, "done": true}})
	ae.Hub.Publish(Event{Type: "fleet.update", VM: vmName})
	b, _ := json.Marshal(map[string]any{
		"name":        meta.Name,
		"installed":   true,
		"running":     ae.Fleet.Virsh.IsRunning(ctx, vmName),
		"agent_ready": agentReady,
		"ip":          ae.Fleet.Virsh.DomIfAddr(ctx, vmName),
		"kvmfr":       meta.KVMFRName,
		"kvmfr_ready": meta.KVMFRName != "" && fileExistsPath(filepath.Join("/dev/shm", meta.KVMFRName)),
	})
	return string(b), nil
}

func (ae *AgentEngine) toolVMSetAirgap(ctx context.Context, vmName string, args map[string]any) (string, error) {
	if vmName == "" {
		return "", fmt.Errorf("vm name is required")
	}
	airgapped := boolArg(args, "airgapped", true)
	meta, err := libvirt.LoadVM(vmName)
	if err != nil {
		return "", err
	}
	if airgapped {
		detached, err := detachAllVMInterfaces(ctx, ae.Fleet.Virsh, vmName)
		if err != nil {
			return "", err
		}
		meta.Spec.Airgapped = true
		_ = libvirt.SaveVM(meta)
		ae.Hub.Publish(Event{Type: "fleet.update", VM: vmName})
		return fmt.Sprintf("Airgapped VM %q: detached %d NIC(s) at hypervisor level (virtio-serial vmfe-guest remains active).", vmName, detached), nil
	}
	mac := libvirt.MACFor(vmName, 0)
	if _, err := ae.Fleet.Virsh.Run(ctx, "attach-interface", vmName, "network", "default", "--model", "virtio", "--mac", mac, "--live", "--config"); err != nil {
		return "", err
	}
	meta.Spec.Airgapped = false
	_ = libvirt.SaveVM(meta)
	ae.Hub.Publish(Event{Type: "fleet.update", VM: vmName})
	return fmt.Sprintf("Attached network interface (%s) to VM %q.", mac, vmName), nil
}

func detachAllVMInterfaces(ctx context.Context, v *libvirt.Virsh, vmName string) (int, error) {
	out, err := v.Run(ctx, "domiflist", vmName)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, m := range macAddrRE.FindAllString(out, -1) {
		if _, err := v.Run(ctx, "detach-interface", vmName, "network", "--mac", m, "--live", "--config"); err != nil {
			_, _ = v.Run(ctx, "detach-interface", vmName, "network", "--mac", m, "--live")
		}
		count++
	}
	return count, nil
}

func (ae *AgentEngine) toolVMTransferFile(args map[string]any) (string, error) {
	fromVM := strArg(args, "from_vm", "")
	fromPath := strArg(args, "from_path", "")
	toVM := strArg(args, "to_vm", "")
	toPath := strArg(args, "to_path", "")
	if fromVM == "" || fromPath == "" || toVM == "" || toPath == "" {
		return "", fmt.Errorf("from_vm, from_path, to_vm, and to_path are required")
	}
	data, err := ae.readEndpointBytes(fromVM, fromPath)
	if err != nil {
		return "", fmt.Errorf("read %s:%s: %w", fromVM, fromPath, err)
	}
	if err := ae.writeEndpointBytes(toVM, toPath, data); err != nil {
		return "", fmt.Errorf("write %s:%s: %w", toVM, toPath, err)
	}
	return fmt.Sprintf("Transferred %d bytes from %s:%s to %s:%s", len(data), fromVM, fromPath, toVM, toPath), nil
}

func (ae *AgentEngine) readEndpointBytes(vmName, p string) ([]byte, error) {
	if strings.EqualFold(vmName, "host") {
		return os.ReadFile(libvirt.ExpandPath(p))
	}
	return ae.Fleet.ReadGuestFile(vmName, p)
}

func (ae *AgentEngine) writeEndpointBytes(vmName, p string, data []byte) error {
	if strings.EqualFold(vmName, "host") {
		dst := libvirt.ExpandPath(p)
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		return os.WriteFile(dst, data, 0o644)
	}
	return ae.Fleet.WriteGuestFile(vmName, p, data, 0o755)
}

func (ae *AgentEngine) toolVMMarkTemplate(ctx context.Context, vmName string, args map[string]any) (string, error) {
	tplName := strArg(args, "template", vmName+"-tpl")
	if ae.Fleet.Virsh.IsRunning(ctx, vmName) {
		_ = libvirt.StopVM(ctx, ae.Fleet.Virsh, vmName, false, 30*time.Second, true)
	}
	tpl, err := libvirt.MarkTemplate(ctx, ae.Fleet.Virsh, vmName, tplName)
	if err != nil {
		return "", err
	}
	ae.Hub.Publish(Event{Type: "fleet.update"})
	b, _ := json.Marshal(tpl)
	return string(b), nil
}

func (ae *AgentEngine) toolVMCloneTemplate(ctx context.Context, args map[string]any) (string, error) {
	tpl := strArg(args, "template", "")
	name := strArg(args, "name", "")
	if tpl == "" || name == "" {
		return "", fmt.Errorf("template and name are required")
	}
	meta, err := libvirt.CloneTemplate(ctx, ae.Fleet.Virsh, tpl, name, nil, nil)
	if err != nil {
		return "", err
	}
	if boolArg(args, "start", true) {
		c, err := libvirt.StartVM(ctx, ae.Fleet.Virsh, meta.Name, meta.Spec.EffectiveOS() == "linux", 2*time.Minute, true)
		if err != nil {
			return "", err
		}
		if c != nil {
			c.Close()
		}
	}
	ae.Hub.Publish(Event{Type: "fleet.update", VM: meta.Name})
	return fmt.Sprintf("Cloned template %q into VM %q", tpl, meta.Name), nil
}

func (ae *AgentEngine) toolVMOpenViewer(ctx context.Context, vmName string, args map[string]any) (string, error) {
	if vmName == "" {
		return "", fmt.Errorf("vm name is required")
	}
	info, err := ae.Fleet.Viewers.Launch(ctx, vmName, boolArg(args, "prefer_lg", true), ViewerGeometry{
		Fullscreen: boolArg(args, "fullscreen", false),
	})
	if err != nil {
		return "", err
	}
	ae.Hub.Publish(Event{Type: "fleet.update", VM: vmName})
	b, _ := json.Marshal(info)
	return string(b), nil
}

func (ae *AgentEngine) toolSwarmLaunch(args map[string]any) (string, error) {
	if ae.Swarm == nil {
		return "", fmt.Errorf("swarm orchestrator not initialized")
	}
	req := SwarmRequest{
		Goal:            strArg(args, "goal", ""),
		Strategy:        strArg(args, "strategy", "coordinator"),
		Mode:            strArg(args, "mode", "computer-use"),
		Targets:         stringSliceArg(args, "targets"),
		SpawnTemplate:   strArg(args, "spawn_template", ""),
		SpawnCount:      intArg(args, "spawn_count", 0),
		SwarmSize:       intArg(args, "swarm_size", 0),
		AutoBuildPreset: strArg(args, "auto_build_preset", "linux-microvm"),
		AutoCleanup:     boolArg(args, "auto_cleanup", true),
		AttachScreens:   boolArg(args, "attach_screens", true),
	}
	sw, err := ae.Swarm.Launch(context.Background(), req)
	if err != nil {
		return "", err
	}
	b, _ := json.Marshal(sw)
	return string(b), nil
}

func (ae *AgentEngine) toolSwarmStatus(args map[string]any) (string, error) {
	id := strArg(args, "swarm_id", "")
	if id == "" {
		list, err := ae.Store.ListSwarms(10)
		if err != nil {
			return "", err
		}
		b, _ := json.Marshal(list)
		return string(b), nil
	}
	sw, err := ae.Store.GetSwarm(id)
	if err != nil {
		return "", err
	}
	b, _ := json.Marshal(sw)
	return string(b), nil
}

func (ae *AgentEngine) toolHostScript(ctx context.Context, args map[string]any) (string, error) {
	script := strArg(args, "script", "")
	if strings.TrimSpace(script) == "" {
		return "", fmt.Errorf("script is required")
	}
	timeoutSec := clampInt(intArg(args, "timeout_sec", 180), 10, 1800)
	tctx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second)
	defer cancel()
	cmd := exec.CommandContext(tctx, "bash", "-lc", script)
	out, err := cmd.CombinedOutput()
	res := map[string]any{"output": truncateStr(string(out), 12000), "exit_code": 0}
	if err != nil {
		res["exit_code"] = 1
		res["error"] = err.Error()
	}
	b, _ := json.Marshal(res)
	return string(b), nil
}

func stringSliceArg(m map[string]any, key string) []string {
	if m == nil {
		return nil
	}
	raw, ok := m[key].([]any)
	if !ok {
		return nil
	}
	var out []string
	for _, it := range raw {
		if s, ok := it.(string); ok && strings.TrimSpace(s) != "" {
			out = append(out, s)
		}
	}
	return out
}

func lifecycleToolSpecs() []LLMToolSpec {
	return []LLMToolSpec{
		{Name: "vm_list_presets", Description: "List bundled VMfile presets (linux-microvm, linux-cuda, windows-desktop, windows-chrome, almalinux, docker-service, vfio-passthrough).", Parameters: objSchema(nil, nil)},
		{Name: "vm_list_templates", Description: "List stored read-only TemplateVMs available for fast cloning or disposable swarms.", Parameters: objSchema(nil, nil)},
		{Name: "vm_list_media", Description: "List local .iso, .qcow2, and .img files discovered on the host (including win10-eval.iso, win11-eval.iso, virtio-win.iso).", Parameters: objSchema(nil, nil)},
		{Name: "vm_build", Description: "Build, install, and start a new Linux or Windows VM from a preset or custom VMfile (auto-loads host vgsp when vgsp:* GPU requested; supports guest driver choice nvidia/nouveau/nvdriver/nvdriver-windows/none and Linux desktop xfce).", Parameters: objSchema(map[string]any{
			"name": strProp("New VM name"), "preset": strProp("Preset: linux-desktop, linux-microvm, linux-cuda, windows-desktop, almalinux, docker-service"),
			"vmfile": strProp("Optional custom VMfile content"), "cores": intProp("vCPU count"), "memory_mb": intProp("RAM in MiB"), "disk_gb": intProp("Disk size in GiB"),
			"gpu": strProp("GPU: vgsp:4g, vgsp:2g, vgsp:auto, none, passthrough:BDF"),
			"driver": strProp("Guest GPU driver: auto, nvidia, nouveau, nvdriver, nvdriver-windows, none"),
			"driver_version": strProp("Optional pinned driver version e.g. 572.83"),
			"desktop": strProp("Linux graphical desktop: xfce or none"),
			"iso": strProp("Windows/Linux installer ISO (auto-detected if omitted for Windows)"),
			"base_image": strProp("Optional local base qcow2/img path"), "install": boolProp("Run unattended ISO install (Windows)"),
			"airgapped": boolProp("Build VM with ZERO network interfaces (strictly airgapped; vmfe-guest still works via virtio-serial)"),
			"shares":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional virtio-fs shares e.g. /host/path:/mnt/share:ro"},
			"template_out": strProp("Optional TemplateVM name to save after build"), "start": boolProp("Start VM after build (default true)"), "force": boolProp("Overwrite existing VM"),
		}, nil)},
		{Name: "host_vgsp_ensure", Description: "Ensure Open-IOV vgsp.ko is loaded on the host with vgsp_host_video=1 so GPUs can be split across host and multiple VMs.", Parameters: objSchema(map[string]any{"host_driver": strProp("Host driver for virtual 8000:00:00.0 device: nvidia (default), nvdriver, nouveau, or none")}, nil)},
		{Name: "vm_wait_install", Description: "Wait for unattended Windows (or Linux) installation + virtio-win + vmfe-guest + Looking Glass B8 IDD provisioning to finish, eject ISOs, and boot the finished desktop.", Parameters: objSchema(map[string]any{
			"vm": strProp("Installing VM name"), "timeout_sec": intProp("Wait timeout in seconds (default 2400)"),
			"template_out": strProp("Optional TemplateVM name"), "start_after": boolProp("Boot provisioned VM to desktop (default true)"),
		}, []string{"vm"})},
		{Name: "vm_set_airgap", Description: "Dynamically detach (airgapped=true) or attach (airgapped=false) all network interfaces on a VM at the hypervisor level while keeping vmfe-guest active.", Parameters: objSchema(map[string]any{"vm": strProp("Target VM name"), "airgapped": boolProp("true to sever all NICs, false to reattach")}, []string{"vm", "airgapped"})},
		{Name: "vm_transfer_file", Description: "Transfer any binary or text file between 'host', Linux VMs (including airgapped VMs), and Windows VMs via vmfe-guest.", Parameters: objSchema(map[string]any{
			"from_vm": strProp("Source VM name or 'host'"), "from_path": strProp("Source file path"),
			"to_vm": strProp("Destination VM name or 'host'"), "to_path": strProp("Destination file path"),
		}, []string{"from_vm", "from_path", "to_vm", "to_path"})},
		{Name: "vm_mark_template", Description: "Convert a VM into an immutable read-only TemplateVM.", Parameters: objSchema(map[string]any{"vm": strProp("Source VM name"), "template": strProp("New TemplateVM name")}, []string{"vm", "template"})},
		{Name: "vm_clone_template", Description: "Clone a TemplateVM into a new persistent AppVM.", Parameters: objSchema(map[string]any{"template": strProp("TemplateVM name"), "name": strProp("New VM name"), "start": boolProp("Start after cloning")}, []string{"template", "name"})},
		{Name: "vm_delete", Description: "Stop, undefine, and cleanly delete a libvirt VM along with its disk, NVRAM, seed ISO, metadata, KVMFR, and TPM state to reclaim disk space.", Parameters: objSchema(map[string]any{"vm": strProp("VM name to delete")}, []string{"vm"})},
		{Name: "vm_open_viewer", Description: "Open native Looking Glass or SPICE viewer for a running VM.", Parameters: objSchema(map[string]any{"vm": strProp("Target VM name"), "prefer_lg": boolProp("Prefer Looking Glass"), "fullscreen": boolProp("Launch fullscreen")}, []string{"vm"})},
		{Name: "swarm_launch", Description: "Launch a multi-VM AI agent swarm across existing, spawned, or auto-built VMs (supports swarm_size 0=auto or 1..256).", Parameters: objSchema(map[string]any{
			"goal": strProp("Swarm task objective"), "strategy": strProp("coordinator | parallel | pipeline"),
			"swarm_size": intProp("VM count (0 for AI auto-size, or 1..256)"),
			"targets":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional existing VM names"},
			"spawn_template": strProp("Optional TemplateVM"), "spawn_count": intProp("Number of disposables to spawn"),
			"auto_build_preset": strProp("Preset to auto-build if needed"), "auto_cleanup": boolProp("Clean up disposables when done"),
		}, []string{"goal"})},
		{Name: "swarm_status", Description: "Inspect status, per-VM workers, and synthesized report of a swarm.", Parameters: objSchema(map[string]any{"swarm_id": strProp("Optional swarm ID")}, nil)},
		{Name: "host_script", Description: "Run a bounded bash helper script on the host (e.g. inspect local media/ISOs, host GPU state, or local files).", Parameters: objSchema(map[string]any{"script": strProp("Bash commands"), "timeout_sec": intProp("Timeout seconds (default 180, max 1800)")}, []string{"script"})},
	}
}
