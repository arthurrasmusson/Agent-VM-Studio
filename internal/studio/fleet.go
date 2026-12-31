// SPDX-License-Identifier: Apache-2.0

package studio

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/NVIDIA/NOCA/internal/config"
	"github.com/NVIDIA/NOCA/internal/libvirt"
	"github.com/NVIDIA/NOCA/internal/router"
	"github.com/NVIDIA/NOCA/internal/sandbox"
	"github.com/NVIDIA/NOCA/internal/vm"
)

// StudioVM summarizes one VM across libvirt/vmfe and NOCA stores.
type StudioVM struct {
	Name          string               `json:"name"`
	Provider      string               `json:"provider"` // libvirt | byovm
	OS            string               `json:"os"`
	State         string               `json:"state"`
	IP            string               `json:"ip,omitempty"`
	MemoryMB      int                  `json:"memory_mb,omitempty"`
	VCPUs         int                  `json:"vcpus,omitempty"`
	Display       string               `json:"display,omitempty"`
	KVMFRName     string               `json:"kvmfr_name,omitempty"`
	KVMFRReady    bool                 `json:"kvmfr_ready,omitempty"`
	SPICEPort     int                  `json:"spice_port,omitempty"`
	AgentReady    bool                 `json:"agent_ready"`
	Template      string               `json:"template,omitempty"`
	Transient     bool                 `json:"transient,omitempty"`
	Attachments   []libvirt.Attachment `json:"attachments,omitempty"`
	Shares        []libvirt.ShareMount `json:"shares,omitempty"`
	LinkedSandbox string               `json:"linked_sandbox,omitempty"`
}

// HostMediaItem describes a local ISO or VM disk image discovered on the host.
type HostMediaItem struct {
	Name      string `json:"name"`
	Path      string `json:"path"`
	Kind      string `json:"kind"` // iso | image
	SizeBytes int64  `json:"size_bytes"`
}

// HostOverview aggregates host GPUs, tools, NOCA router, sandboxes, and OpenCode readiness.
type HostOverview struct {
	GPUs               []libvirt.GPUInfo          `json:"gpus"`
	Mdevs              []libvirt.MdevType         `json:"mdev_types"`
	VGSPInstalled      bool                       `json:"vgsp_installed"`
	VGSPLoaded         bool                       `json:"vgsp_loaded"`
	Tools              map[string]bool            `json:"tools"`
	LookingGlass   string                     `json:"looking_glass_bin,omitempty"`
	OpenCodeBin    string                     `json:"opencode_bin,omitempty"`
	NOCARouterUp   bool                       `json:"noca_router_up"`
	NOCARouterAddr string                     `json:"noca_router_addr,omitempty"`
	Templates      []libvirt.TemplateListItem `json:"templates"`
	Media          []HostMediaItem            `json:"media"`
	Sandboxes          []SandboxSummary           `json:"sandboxes"`
	VMs                []StudioVM                 `json:"vms"`
	ActiveViewers      []ActiveViewer             `json:"active_viewers"`
	BootstrapSessionID string                     `json:"bootstrap_session_id,omitempty"`
}

// SandboxSummary describes a NOCA sandbox entry from ~/.noca/sandboxes.yaml.
type SandboxSummary struct {
	ID           string `json:"id"`
	State        string `json:"state"`
	LinkedVM     string `json:"linked_vm,omitempty"`
	AgentRuntime string `json:"agent_runtime,omitempty"`
	ActiveTaskID string `json:"active_task_id,omitempty"`
}

// GuestFileEntry represents one directory item inside a guest VM.
type GuestFileEntry struct {
	Name  string `json:"name"`
	Path  string `json:"path"`
	IsDir bool   `json:"is_dir"`
	Size  int64  `json:"size"`
	Mode  string `json:"mode,omitempty"`
}

// VMfilePreset describes a bundled VMfile example template.
type VMfilePreset struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	Content string `json:"content"`
}

// Fleet provides unified read/control operations across libvirt VMs, NOCA VMs, and sandboxes.
type Fleet struct {
	Virsh   *libvirt.Virsh
	Viewers *ViewerManager
}

// NewFleet builds a Fleet service.
func NewFleet(v *libvirt.Virsh, viewers *ViewerManager) *Fleet {
	if v == nil {
		v = libvirt.NewVirsh()
	}
	if viewers == nil {
		viewers = NewViewerManager(v)
	}
	return &Fleet{Virsh: v, Viewers: viewers}
}

// Overview collects the full host, GPU, VM, template, sandbox, and tool snapshot.
func (f *Fleet) Overview(ctx context.Context) HostOverview {
	gpus := libvirt.DetectGPUs()
	vms := f.ListVMs(ctx)
	routerUp, routerAddr := checkNOCARouterHealth()
	lgBin, _ := exec.LookPath(firstNonEmptyStr(os.Getenv("VMFE_LOOKING_GLASS_BIN"), "looking-glass-client"))
	ocBin, _ := exec.LookPath("opencode")
	vgspInfo := InspectVGSPHost()
	return HostOverview{
		GPUs:           gpus,
		Mdevs:          vgspInfo.MdevTypes,
		VGSPInstalled:  vgspInfo.Installed,
		VGSPLoaded:     vgspInfo.Loaded,
		Tools:          libvirt.HostToolStatus(),
		LookingGlass:   lgBin,
		OpenCodeBin:    ocBin,
		NOCARouterUp:   routerUp,
		NOCARouterAddr: routerAddr,
		Templates:      libvirt.ListTemplates(),
		Media:          ListHostMedia(),
		Sandboxes:      listNOCASandboxes(),
		VMs:            vms,
		ActiveViewers:  f.Viewers.ListActive(),
	}
}

// ListVMs lists libvirt/vmfe VMs plus any external NOCA BYOVMs.
func (f *Fleet) ListVMs(ctx context.Context) []StudioVM {
	sandboxByVM := map[string]string{}
	for _, sb := range listNOCASandboxes() {
		if sb.LinkedVM != "" {
			sandboxByVM[sb.LinkedVM] = sb.ID
		}
	}
	items, _ := libvirt.ListVMs(ctx, f.Virsh)
	seen := map[string]bool{}
	out := make([]StudioVM, 0, len(items))
	for _, it := range items {
		seen[it.Name] = true
		out = append(out, f.enrichLibvirtVM(ctx, it, sandboxByVM[it.Name]))
	}
	for _, domName := range f.listExtraLibvirtDomains(ctx, seen) {
		seen[domName] = true
		state := firstNonEmptyStr(f.Virsh.DomState(ctx, domName), "unknown")
		svm := StudioVM{
			Name:          domName,
			Provider:      "libvirt",
			OS:            "linux",
			State:         state,
			Display:       "spice",
			LinkedSandbox: sandboxByVM[domName],
		}
		if state == "running" {
			svm.IP = f.Virsh.DomIfAddr(ctx, domName)
			svm.SPICEPort = f.Virsh.SPICEPort(ctx, domName)
		}
		out = append(out, svm)
	}
	for _, rec := range listNOCABYOVMs() {
		if seen[rec.ID] {
			continue
		}
		out = append(out, StudioVM{
			Name:          rec.ID,
			Provider:      "byovm",
			OS:            firstNonEmptyStr(rec.OS, "linux"),
			State:         firstNonEmptyStr(string(rec.Status), "unknown"),
			IP:            rec.Address,
			LinkedSandbox: sandboxByVM[rec.ID],
		})
	}
	return out
}

func (f *Fleet) listExtraLibvirtDomains(ctx context.Context, seen map[string]bool) []string {
	out, err := f.Virsh.Run(ctx, "list", "--all", "--name")
	if err != nil {
		return nil
	}
	var extra []string
	for _, line := range strings.Split(out, "\n") {
		name := strings.TrimSpace(line)
		if name == "" || seen[name] {
			continue
		}
		extra = append(extra, name)
	}
	return extra
}

func (f *Fleet) enrichLibvirtVM(ctx context.Context, it libvirt.VMListItem, linkedSandbox string) StudioVM {
	svm := StudioVM{
		Name:          it.Name,
		Provider:      "libvirt",
		OS:            it.OS,
		State:         it.State,
		MemoryMB:      it.MemoryMB,
		VCPUs:         it.VCPUs,
		Template:      it.Template,
		LinkedSandbox: linkedSandbox,
	}
	meta, err := libvirt.LoadVM(it.Name)
	if err != nil {
		return svm
	}
	svm.Display = firstNonEmptyStr(meta.Spec.Display, "spice")
	svm.KVMFRName = meta.KVMFRName
	svm.KVMFRReady = meta.KVMFRName != "" && fileExistsPath(filepath.Join("/dev/shm", meta.KVMFRName))
	svm.SPICEPort = meta.SPICEPort
	svm.Transient = meta.Transient
	svm.Attachments = meta.Attachments
	svm.Shares = meta.Shares
	if it.State == "running" {
		svm.IP = f.Virsh.DomIfAddr(ctx, it.Name)
		if svm.SPICEPort <= 0 {
			svm.SPICEPort = f.Virsh.SPICEPort(ctx, it.Name)
		}
		if meta.AgentSock != "" && fileExistsPath(meta.AgentSock) {
			c := libvirt.NewGuestClient(meta.AgentSock)
			defer c.Close()
			if _, err := c.Ping(500 * time.Millisecond); err == nil {
				svm.AgentReady = true
			}
		}
	}
	return svm
}

// ExecGuest runs a shell command inside a running libvirt VM via vmfe-guest.
func (f *Fleet) ExecGuest(ctx context.Context, vmName, command, cwd string, timeout time.Duration) (libvirt.ExecResult, error) {
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	return f.ExecGuestOpts(ctx, vmName, libvirt.ExecOptions{
		Command:     command,
		Cwd:         cwd,
		TimeoutMS:   int(timeout.Milliseconds()),
		SockTimeout: timeout + 15*time.Second,
	})
}

// ExecGuestOpts runs a command inside a running libvirt VM with full ExecOptions (GUI, Detach, custom timeout).
func (f *Fleet) ExecGuestOpts(ctx context.Context, vmName string, opts libvirt.ExecOptions) (libvirt.ExecResult, error) {
	meta, err := libvirt.LoadVM(vmName)
	if err != nil {
		return libvirt.ExecResult{}, err
	}
	if !f.Virsh.IsRunning(ctx, vmName) {
		return libvirt.ExecResult{}, fmt.Errorf("VM %q is not running", vmName)
	}
	c := libvirt.NewGuestClient(meta.AgentSock)
	defer c.Close()
	if err := c.Connect(5 * time.Second); err != nil {
		return libvirt.ExecResult{}, err
	}
	return c.Exec(opts)
}

// ReadGuestFile reads a file from inside a libvirt VM via vmfe-guest.
func (f *Fleet) ReadGuestFile(vmName, guestPath string) ([]byte, error) {
	meta, err := libvirt.LoadVM(vmName)
	if err != nil {
		return nil, err
	}
	c := libvirt.NewGuestClient(meta.AgentSock)
	defer c.Close()
	if err := c.Connect(5 * time.Second); err != nil {
		return nil, err
	}
	return c.ReadFile(guestPath)
}

// WriteGuestFile writes bytes into a libvirt VM via vmfe-guest.
func (f *Fleet) WriteGuestFile(vmName, guestPath string, data []byte, mode int) error {
	meta, err := libvirt.LoadVM(vmName)
	if err != nil {
		return err
	}
	c := libvirt.NewGuestClient(meta.AgentSock)
	defer c.Close()
	if err := c.Connect(5 * time.Second); err != nil {
		return err
	}
	return c.WriteFile(guestPath, data, mode)
}

// ListGuestDir lists entries of dir inside a Linux or Windows guest via vmfe-guest.
func (f *Fleet) ListGuestDir(ctx context.Context, vmName, dir string) ([]GuestFileEntry, error) {
	meta, err := libvirt.LoadVM(vmName)
	if err != nil {
		return nil, err
	}
	win := meta.Spec.EffectiveOS() == "windows"
	if strings.TrimSpace(dir) == "" {
		if win {
			dir = `C:\vmfe`
		} else {
			dir = "/"
		}
	}
	cmd := buildGuestListCommand(dir, win)
	res, err := f.ExecGuest(ctx, vmName, cmd, "", 15*time.Second)
	if err != nil {
		return nil, err
	}
	if res.ExitCode != 0 {
		return nil, fmt.Errorf("list %s: %s", dir, firstNonEmptyStr(strings.TrimSpace(res.Stderr), strings.TrimSpace(res.Stdout)))
	}
	var entries []GuestFileEntry
	if err := json.Unmarshal([]byte(strings.TrimSpace(res.Stdout)), &entries); err != nil {
		return nil, fmt.Errorf("parse guest dir listing: %w", err)
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].IsDir != entries[j].IsDir {
			return entries[i].IsDir
		}
		return entries[i].Name < entries[j].Name
	})
	return entries, nil
}

func buildGuestListCommand(dir string, win bool) string {
	if win {
		q := libvirt.PowerShellQuote(dir)
		return fmt.Sprintf(`powershell -NoProfile -Command "$items = Get-ChildItem -Force -LiteralPath %s | ForEach-Object { @{ name=$_.Name; path=$_.FullName; is_dir=$_.PSIsContainer; size=[int64]($_.Length -as [int64]); mode=$_.Mode } }; ConvertTo-Json -Compress -InputObject @($items)"`, q)
	}
	return fmt.Sprintf(`python3 -c 'import json,os,stat,sys; p=sys.argv[1]; out=[]
for e in sorted(os.scandir(p), key=lambda x: x.name):
    try: st=e.stat(follow_symlinks=False)
    except OSError: continue
    out.append({"name":e.name,"path":e.path,"is_dir":e.is_dir(follow_symlinks=False),"size":st.st_size,"mode":stat.filemode(st.st_mode)})
print(json.dumps(out))' %s`, libvirt.ShellQuote(dir))
}

// ListHostMedia scans standard host image/ISO directories for .iso, .qcow2, and .img files.
func ListHostMedia() []HostMediaItem {
	home, _ := os.UserHomeDir()
	dirs := []string{
		"/var/lib/libvirt/images",
		libvirt.ISOsDir(),
		libvirt.CacheDir(),
	}
	if home != "" {
		dirs = append(dirs,
			filepath.Join(home, "Downloads"),
			filepath.Join(home, "ISOs"),
		)
	}
	seen := map[string]bool{}
	var out []HostMediaItem
	for _, d := range dirs {
		scanMediaDir(d, seen, &out)
	}
	// /var/lib/libvirt/images is often mode 0711 (traversable, not listable by non-root);
	// probe well-known cloud base images directly by path.
	for _, p := range []string{
		"/var/lib/libvirt/images/ubuntu-24.04-cloudimg.qcow2",
		"/var/lib/libvirt/images/ubuntu-24.04-cloudimg-fresh.qcow2",
		"/var/lib/libvirt/images/ubuntu-22.04.qcow2",
	} {
		probeMediaFile(p, seen, &out)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].Name < out[j].Name
	})
	return out
}

func scanMediaDir(dir string, seen map[string]bool, out *[]HostMediaItem) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		ext := strings.ToLower(filepath.Ext(e.Name()))
		if ext != ".iso" && ext != ".qcow2" && ext != ".img" {
			continue
		}
		full := filepath.Join(dir, e.Name())
		if seen[full] {
			continue
		}
		seen[full] = true
		info, err := e.Info()
		if err != nil || info.Size() < 1024*1024 {
			continue
		}
		kind := "image"
		if ext == ".iso" {
			kind = "iso"
		}
		*out = append(*out, HostMediaItem{Name: e.Name(), Path: full, Kind: kind, SizeBytes: info.Size()})
	}
}

func probeMediaFile(full string, seen map[string]bool, out *[]HostMediaItem) {
	if seen[full] {
		return
	}
	info, err := os.Stat(full)
	if err != nil || info.IsDir() || info.Size() < 1024*1024 {
		return
	}
	seen[full] = true
	kind := "image"
	if strings.EqualFold(filepath.Ext(full), ".iso") {
		kind = "iso"
	}
	*out = append(*out, HostMediaItem{Name: filepath.Base(full), Path: full, Kind: kind, SizeBytes: info.Size()})
}

// FindLocalUbuntuCloudImage locates a cached Ubuntu 24.04 cloud image if available on the host.
func FindLocalUbuntuCloudImage() string {
	candidates := []string{
		"/var/lib/libvirt/images/ubuntu-24.04-cloudimg.qcow2",
		"/var/lib/libvirt/images/ubuntu-24.04-cloudimg-fresh.qcow2",
		filepath.Join(libvirt.CacheDir(), "ubuntu-24.04-server-cloudimg-amd64.img"),
	}
	for _, p := range candidates {
		if fileExistsPath(p) {
			return p
		}
	}
	return ""
}

// FindLocalWindowsISO locates a cached Windows 10 or Windows 11 installer ISO on the host.
func FindLocalWindowsISO() string {
	candidates := []string{
		filepath.Join(libvirt.ISOsDir(), "win10-eval.iso"),
		filepath.Join(libvirt.ISOsDir(), "win11-eval.iso"),
	}
	for _, p := range candidates {
		if fileExistsPath(p) {
			return p
		}
	}
	for _, item := range ListHostMedia() {
		low := strings.ToLower(item.Name)
		if item.Kind == "iso" && (strings.Contains(low, "win10") || strings.Contains(low, "win11") || strings.Contains(low, "windows")) {
			return item.Path
		}
	}
	return ""
}

// ListVMfilePresets returns the bundled example VMfile presets from examples/vmfe/.
func ListVMfilePresets() []VMfilePreset {
	root := libvirt.AssetsRoot()
	matches, _ := filepath.Glob(filepath.Join(root, "examples", "vmfe", "VMfile.*"))
	if len(matches) == 0 {
		matches, _ = filepath.Glob(filepath.Join(root, "examples", "VMfile.*"))
	}
	sort.Strings(matches)
	out := make([]VMfilePreset, 0, len(matches))
	for _, p := range matches {
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		out = append(out, VMfilePreset{
			Name:    strings.TrimPrefix(filepath.Base(p), "VMfile."),
			Path:    p,
			Content: string(raw),
		})
	}
	return out
}

func checkNOCARouterHealth() (bool, string) {
	cfg, err := router.LoadConfig(config.RouterConfigPath())
	if err != nil {
		return false, ""
	}
	addr := cfg.Listen
	if addr == "" {
		addr = "127.0.0.1:8090"
	}
	client := &http.Client{Timeout: 400 * time.Millisecond}
	resp, err := client.Get("http://" + addr + "/health")
	if err != nil {
		return false, addr
	}
	_ = resp.Body.Close()
	return resp.StatusCode >= 200 && resp.StatusCode < 300, addr
}

func listNOCASandboxes() []SandboxSummary {
	records, err := sandbox.NewStore(config.SandboxesPath()).ListSandboxes()
	if err != nil {
		return []SandboxSummary{}
	}
	out := make([]SandboxSummary, 0, len(records))
	for _, s := range records {
		out = append(out, SandboxSummary{
			ID:           s.ID,
			State:        string(s.State),
			LinkedVM:     s.LinkedVM,
			AgentRuntime: s.AgentRuntime,
			ActiveTaskID: s.ActiveTaskID,
		})
	}
	return out
}

func listNOCABYOVMs() []vm.Record {
	records, err := vm.NewFileStore(config.VMsPath()).List()
	if err != nil {
		return nil
	}
	var out []vm.Record
	for _, r := range records {
		if r.Kind != vm.KindLibvirt {
			out = append(out, r)
		}
	}
	return out
}
