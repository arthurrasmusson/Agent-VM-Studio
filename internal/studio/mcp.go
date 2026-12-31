// SPDX-License-Identifier: Apache-2.0

package studio

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// NewMCPServer builds an MCP server exposing all NOCA Studio VM, Looking Glass
// screen capture, QMP input, guest shell/file, and swarm orchestration tools.
func NewMCPServer(agent *AgentEngine, swarm *SwarmOrchestrator) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{
		Name:    "noca-studio",
		Version: "0.1.0",
	}, nil)

	registerMCPTools(s, agent, swarm)
	return s
}

// ServeMCPStdio runs the NOCA Studio MCP server over stdin/stdout for OpenCode/Claude/Codex.
func ServeMCPStdio(ctx context.Context, agent *AgentEngine, swarm *SwarmOrchestrator) error {
	return NewMCPServer(agent, swarm).Run(ctx, &mcp.StdioTransport{})
}

type mcpVMNameIn struct {
	VM string `json:"vm" jsonschema:"Target VM name"`
}

type mcpClickIn struct {
	VM     string `json:"vm" jsonschema:"Target VM name"`
	X      int    `json:"x" jsonschema:"Pixel X coordinate"`
	Y      int    `json:"y" jsonschema:"Pixel Y coordinate"`
	Button string `json:"button,omitempty" jsonschema:"Mouse button: left, middle, right"`
	Double bool   `json:"double,omitempty" jsonschema:"Double-click when true"`
}

type mcpTypeIn struct {
	VM   string `json:"vm" jsonschema:"Target VM name"`
	Text string `json:"text" jsonschema:"Text to type into the VM"`
}

type mcpKeyIn struct {
	VM   string `json:"vm" jsonschema:"Target VM name"`
	Keys string `json:"keys" jsonschema:"Key or combo, e.g. Return, ctrl+c, alt+f4, super"`
}

type mcpExecIn struct {
	VM         string `json:"vm" jsonschema:"Target VM name"`
	Command    string `json:"command" jsonschema:"Shell command to run via vmfe-guest"`
	Cwd        string `json:"cwd,omitempty" jsonschema:"Optional working directory"`
	GUI        bool   `json:"gui,omitempty" jsonschema:"Launch on interactive desktop session"`
	Detach     bool   `json:"detach,omitempty" jsonschema:"Detach immediately and return PID"`
	TimeoutSec int    `json:"timeout_sec,omitempty" jsonschema:"Timeout in seconds (max 1800)"`
}

type mcpWaitInstallIn struct {
	VM          string `json:"vm" jsonschema:"Installing VM name"`
	TimeoutSec  int    `json:"timeout_sec,omitempty" jsonschema:"Wait timeout seconds (default 2400)"`
	TemplateOut string `json:"template_out,omitempty" jsonschema:"Optional TemplateVM name"`
	StartAfter  bool   `json:"start_after,omitempty" jsonschema:"Boot provisioned desktop after install"`
}

type mcpAirgapIn struct {
	VM        string `json:"vm" jsonschema:"Target VM name"`
	Airgapped bool   `json:"airgapped" jsonschema:"true to detach all NICs, false to reattach"`
}

type mcpTransferIn struct {
	FromVM   string `json:"from_vm" jsonschema:"Source VM name or 'host'"`
	FromPath string `json:"from_path" jsonschema:"Source file path"`
	ToVM     string `json:"to_vm" jsonschema:"Destination VM name or 'host'"`
	ToPath   string `json:"to_path" jsonschema:"Destination file path"`
}

type mcpReadFileIn struct {
	VM   string `json:"vm" jsonschema:"Target VM name"`
	Path string `json:"path" jsonschema:"Path inside the guest VM"`
}

type mcpWriteFileIn struct {
	VM      string `json:"vm" jsonschema:"Target VM name"`
	Path    string `json:"path" jsonschema:"Path inside the guest VM"`
	Content string `json:"content" jsonschema:"UTF-8 file contents"`
}

type mcpSpawnIn struct {
	Template string `json:"template" jsonschema:"TemplateVM name"`
	Count    int    `json:"count,omitempty" jsonschema:"Number of disposable VMs to spawn (1..9)"`
}

type mcpBuildIn struct {
	Name          string   `json:"name,omitempty" jsonschema:"New VM name"`
	Preset        string   `json:"preset,omitempty" jsonschema:"VMfile preset e.g. linux-desktop, linux-microvm, linux-cuda, windows-desktop, almalinux"`
	VMfile        string   `json:"vmfile,omitempty" jsonschema:"Optional raw VMfile text"`
	Cores         int      `json:"cores,omitempty" jsonschema:"vCPU count"`
	MemoryMB      int      `json:"memory_mb,omitempty" jsonschema:"Guest RAM in MiB"`
	DiskGB        int      `json:"disk_gb,omitempty" jsonschema:"Primary qcow2 disk size in GiB"`
	GPU           string   `json:"gpu,omitempty" jsonschema:"GPU spec: vgsp:4g, vgsp:2g, vgsp:auto, none, passthrough:BDF"`
	Driver        string   `json:"driver,omitempty" jsonschema:"Guest GPU driver: auto, nvidia, nouveau, nvdriver, nvdriver-windows, none"`
	DriverVersion string   `json:"driver_version,omitempty" jsonschema:"Optional pinned driver version e.g. 572.83"`
	Desktop       string   `json:"desktop,omitempty" jsonschema:"Linux graphical desktop: xfce or none"`
	ISO           string   `json:"iso,omitempty" jsonschema:"Optional Windows/Linux installer ISO path"`
	BaseImage     string   `json:"base_image,omitempty" jsonschema:"Optional local base qcow2/img path"`
	Install       bool     `json:"install,omitempty" jsonschema:"Run unattended ISO install"`
	Airgapped     bool     `json:"airgapped,omitempty" jsonschema:"Build VM with zero network interfaces (strictly airgapped)"`
	Shares        []string `json:"shares,omitempty" jsonschema:"Optional virtio-fs shares e.g. /host/path:/mnt/share:ro"`
	TemplateOut   string   `json:"template_out,omitempty" jsonschema:"Optional TemplateVM name to save after build"`
	Start         bool     `json:"start,omitempty" jsonschema:"Start VM after build"`
	Force         bool     `json:"force,omitempty" jsonschema:"Overwrite existing VM"`
}

type mcpVGSPIn struct {
	HostDriver string `json:"host_driver,omitempty" jsonschema:"Host driver: nvidia (default), nvdriver, nouveau, or none"`
}

type mcpSwarmLaunchIn struct {
	Goal            string   `json:"goal" jsonschema:"High-level swarm objective"`
	Targets         []string `json:"targets,omitempty" jsonschema:"Existing VM names to target"`
	Strategy        string   `json:"strategy,omitempty" jsonschema:"parallel, coordinator, or pipeline"`
	SwarmSize       int      `json:"swarm_size,omitempty" jsonschema:"Desired VM count (1..9, or 0 for auto-size)"`
	SpawnTemplate   string   `json:"spawn_template,omitempty" jsonschema:"Optional TemplateVM to auto-spawn disposables from"`
	SpawnCount      int      `json:"spawn_count,omitempty" jsonschema:"Number of disposable VMs to spawn"`
	AutoBuildPreset string   `json:"auto_build_preset,omitempty" jsonschema:"Preset to auto-build if no VM/template exists"`
}

func registerMCPTools(s *mcp.Server, agent *AgentEngine, swarm *SwarmOrchestrator) {
	mcp.AddTool(s, &mcp.Tool{Name: "vm_list", Description: "List all libvirt/vmfe and NOCA VMs"},
		func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
			txt, _, err := agent.DispatchTool(ctx, "vm_list", nil, "")
			return textMCPResult(txt, err), nil, nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "vm_screenshot", Description: "Capture live Looking Glass / QEMU screenshot of a VM"},
		func(ctx context.Context, _ *mcp.CallToolRequest, in mcpVMNameIn) (*mcp.CallToolResult, any, error) {
			txt, uri, err := agent.DispatchTool(ctx, "vm_screenshot", map[string]any{"vm": in.VM}, in.VM)
			return imageMCPResult(txt, uri, err), nil, nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "vm_click", Description: "Click at pixel (x, y) on a VM display"},
		func(ctx context.Context, _ *mcp.CallToolRequest, in mcpClickIn) (*mcp.CallToolResult, any, error) {
			txt, _, err := agent.DispatchTool(ctx, "vm_click", map[string]any{"vm": in.VM, "x": in.X, "y": in.Y, "button": in.Button, "double": in.Double}, in.VM)
			return textMCPResult(txt, err), nil, nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "vm_type", Description: "Type text into a VM via QMP keyboard events"},
		func(ctx context.Context, _ *mcp.CallToolRequest, in mcpTypeIn) (*mcp.CallToolResult, any, error) {
			txt, _, err := agent.DispatchTool(ctx, "vm_type", map[string]any{"vm": in.VM, "text": in.Text}, in.VM)
			return textMCPResult(txt, err), nil, nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "vm_key", Description: "Send a key or modifier combo to a VM"},
		func(ctx context.Context, _ *mcp.CallToolRequest, in mcpKeyIn) (*mcp.CallToolResult, any, error) {
			txt, _, err := agent.DispatchTool(ctx, "vm_key", map[string]any{"vm": in.VM, "keys": in.Keys}, in.VM)
			return textMCPResult(txt, err), nil, nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "vm_exec", Description: "Run a shell/GUI command inside a VM via vmfe-guest"},
		func(ctx context.Context, _ *mcp.CallToolRequest, in mcpExecIn) (*mcp.CallToolResult, any, error) {
			txt, _, err := agent.DispatchTool(ctx, "vm_exec", map[string]any{
				"vm": in.VM, "command": in.Command, "cwd": in.Cwd,
				"gui": in.GUI, "detach": in.Detach, "timeout_sec": in.TimeoutSec,
			}, in.VM)
			return textMCPResult(txt, err), nil, nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "vm_wait_install", Description: "Wait for unattended Windows/Linux install + Looking Glass provisioning to finish"},
		func(ctx context.Context, _ *mcp.CallToolRequest, in mcpWaitInstallIn) (*mcp.CallToolResult, any, error) {
			txt, _, err := agent.DispatchTool(ctx, "vm_wait_install", map[string]any{
				"vm": in.VM, "timeout_sec": in.TimeoutSec, "template_out": in.TemplateOut, "start_after": in.StartAfter,
			}, in.VM)
			return textMCPResult(txt, err), nil, nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "vm_set_airgap", Description: "Detach or attach all VM network interfaces at the hypervisor level"},
		func(ctx context.Context, _ *mcp.CallToolRequest, in mcpAirgapIn) (*mcp.CallToolResult, any, error) {
			txt, _, err := agent.DispatchTool(ctx, "vm_set_airgap", map[string]any{"vm": in.VM, "airgapped": in.Airgapped}, in.VM)
			return textMCPResult(txt, err), nil, nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "vm_transfer_file", Description: "Copy binary or text files between 'host', Linux VMs (even airgapped), and Windows VMs"},
		func(ctx context.Context, _ *mcp.CallToolRequest, in mcpTransferIn) (*mcp.CallToolResult, any, error) {
			txt, _, err := agent.DispatchTool(ctx, "vm_transfer_file", map[string]any{
				"from_vm": in.FromVM, "from_path": in.FromPath, "to_vm": in.ToVM, "to_path": in.ToPath,
			}, "")
			return textMCPResult(txt, err), nil, nil
		})
	registerMCPFileAndSwarmTools(s, agent, swarm)
}

func registerMCPFileAndSwarmTools(s *mcp.Server, agent *AgentEngine, swarm *SwarmOrchestrator) {
	mcp.AddTool(s, &mcp.Tool{Name: "vm_read_file", Description: "Read a file inside a VM via vmfe-guest"},
		func(ctx context.Context, _ *mcp.CallToolRequest, in mcpReadFileIn) (*mcp.CallToolResult, any, error) {
			txt, _, err := agent.DispatchTool(ctx, "vm_read_file", map[string]any{"vm": in.VM, "path": in.Path}, in.VM)
			return textMCPResult(txt, err), nil, nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "vm_write_file", Description: "Write a file inside a VM via vmfe-guest"},
		func(ctx context.Context, _ *mcp.CallToolRequest, in mcpWriteFileIn) (*mcp.CallToolResult, any, error) {
			txt, _, err := agent.DispatchTool(ctx, "vm_write_file", map[string]any{"vm": in.VM, "path": in.Path, "content": in.Content}, in.VM)
			return textMCPResult(txt, err), nil, nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "vm_start", Description: "Start a stopped VM"},
		func(ctx context.Context, _ *mcp.CallToolRequest, in mcpVMNameIn) (*mcp.CallToolResult, any, error) {
			txt, _, err := agent.DispatchTool(ctx, "vm_start", map[string]any{"vm": in.VM}, in.VM)
			return textMCPResult(txt, err), nil, nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "vm_stop", Description: "Stop a running VM"},
		func(ctx context.Context, _ *mcp.CallToolRequest, in mcpVMNameIn) (*mcp.CallToolResult, any, error) {
			txt, _, err := agent.DispatchTool(ctx, "vm_stop", map[string]any{"vm": in.VM}, in.VM)
			return textMCPResult(txt, err), nil, nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "vm_delete", Description: "Stop, undefine, and delete a libvirt VM and all of its disks/state"},
		func(ctx context.Context, _ *mcp.CallToolRequest, in mcpVMNameIn) (*mcp.CallToolResult, any, error) {
			txt, _, err := agent.DispatchTool(ctx, "vm_delete", map[string]any{"vm": in.VM}, in.VM)
			return textMCPResult(txt, err), nil, nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "vm_spawn_disposable", Description: "Spawn 1..9 fresh disposable VMs from a TemplateVM"},
		func(ctx context.Context, _ *mcp.CallToolRequest, in mcpSpawnIn) (*mcp.CallToolResult, any, error) {
			txt, _, err := agent.DispatchTool(ctx, "vm_spawn_disposable", map[string]any{"template": in.Template, "count": in.Count}, "")
			return textMCPResult(txt, err), nil, nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "vm_list_presets", Description: "List bundled VMfile presets"},
		func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
			txt, _, err := agent.DispatchTool(ctx, "vm_list_presets", nil, "")
			return textMCPResult(txt, err), nil, nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "vm_list_templates", Description: "List stored read-only TemplateVMs"},
		func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
			txt, _, err := agent.DispatchTool(ctx, "vm_list_templates", nil, "")
			return textMCPResult(txt, err), nil, nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "vm_list_media", Description: "List local ISO and VM disk images on the host"},
		func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
			txt, _, err := agent.DispatchTool(ctx, "vm_list_media", nil, "")
			return textMCPResult(txt, err), nil, nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "vm_build", Description: "Build, install, and optionally start a Linux or Windows VM with chosen guest GPU driver"},
		func(ctx context.Context, _ *mcp.CallToolRequest, in mcpBuildIn) (*mcp.CallToolResult, any, error) {
			shares := make([]any, 0, len(in.Shares))
			for _, sh := range in.Shares {
				shares = append(shares, sh)
			}
			args := map[string]any{
				"name": in.Name, "preset": in.Preset, "vmfile": in.VMfile,
				"cores": in.Cores, "memory_mb": in.MemoryMB, "disk_gb": in.DiskGB,
				"gpu": in.GPU, "driver": in.Driver, "driver_version": in.DriverVersion,
				"desktop": in.Desktop, "iso": in.ISO, "base_image": in.BaseImage,
				"airgapped": in.Airgapped, "shares": shares,
				"template_out": in.TemplateOut, "start": in.Start, "force": in.Force,
			}
			if in.Install {
				args["install"] = true
			}
			txt, _, err := agent.DispatchTool(ctx, "vm_build", args, "")
			return textMCPResult(txt, err), nil, nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "host_vgsp_ensure", Description: "Load Open-IOV vgsp.ko on the host with host video coexistence"},
		func(ctx context.Context, _ *mcp.CallToolRequest, in mcpVGSPIn) (*mcp.CallToolResult, any, error) {
			txt, _, err := agent.DispatchTool(ctx, "host_vgsp_ensure", map[string]any{"host_driver": in.HostDriver}, "")
			return textMCPResult(txt, err), nil, nil
		})
	if swarm != nil {
		mcp.AddTool(s, &mcp.Tool{Name: "swarm_launch", Description: "Launch a multi-VM AI agent swarm across selected, spawned, or auto-built VMs"},
			func(ctx context.Context, _ *mcp.CallToolRequest, in mcpSwarmLaunchIn) (*mcp.CallToolResult, any, error) {
				sw, err := swarm.Launch(context.Background(), SwarmRequest{
					Goal:            in.Goal,
					Targets:         in.Targets,
					Strategy:        in.Strategy,
					SwarmSize:       in.SwarmSize,
					SpawnTemplate:   in.SpawnTemplate,
					SpawnCount:      in.SpawnCount,
					AutoBuildPreset: in.AutoBuildPreset,
					AutoCleanup:     true,
					AttachScreens:   true,
				})
				if err != nil {
					return textMCPResult("", err), nil, nil
				}
				b, _ := json.Marshal(sw)
				return textMCPResult(string(b), nil), nil, nil
			})
	}
}

func textMCPResult(text string, err error) *mcp.CallToolResult {
	if err != nil {
		return &mcp.CallToolResult{
			IsError: true,
			Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}},
		}
	}
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: text}},
	}
}

func imageMCPResult(caption, dataURI string, err error) *mcp.CallToolResult {
	if err != nil {
		return textMCPResult("", err)
	}
	media, b64 := parseDataURI(dataURI)
	raw, decErr := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	if decErr != nil || len(raw) == 0 {
		return textMCPResult(caption, nil)
	}
	return &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: caption},
			&mcp.ImageContent{Data: raw, MIMEType: media},
		},
	}
}
