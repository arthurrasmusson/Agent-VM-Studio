// SPDX-License-Identifier: Apache-2.0

package libvirt

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/google/uuid"
)

// TemplateMeta is persisted for a read-only Qubes-style TemplateVM.
type TemplateMeta struct {
	Name      string `json:"name"`
	OS        string `json:"os"`
	Spec      VMSpec `json:"spec"`
	Disk      string `json:"disk"`
	NVRAM     string `json:"nvram"`
	CreatedAt int64  `json:"created_at"`
	SourceVM  string `json:"source_vm,omitempty"`
}

// TemplateListItem summarizes one TemplateVM.
type TemplateListItem struct {
	Name      string `json:"name"`
	OS        string `json:"os"`
	Disk      string `json:"disk"`
	SizeBytes int64  `json:"size_bytes"`
	CreatedAt int64  `json:"created_at"`
	SourceVM  string `json:"source_vm,omitempty"`
	Driver    string `json:"driver,omitempty"`
	MicroVM   bool   `json:"microvm,omitempty"`
}

// DisposableHandle tracks a running transient disposable VM clone.
type DisposableHandle struct {
	Name     string
	Template string
	Meta     VMMeta
	Client   *GuestClient
}

// TemplateDir returns the directory for template name.
func TemplateDir(name string) string { return filepath.Join(TemplatesDir(), name) }

// LoadTemplate loads a TemplateVM's metadata.
func LoadTemplate(name string) (TemplateMeta, error) {
	var t TemplateMeta
	ok, err := ReadJSON(filepath.Join(TemplateDir(name), "meta.json"), &t)
	if err != nil {
		return TemplateMeta{}, err
	}
	if !ok {
		return TemplateMeta{}, fmt.Errorf("no such template: %s", name)
	}
	return t, nil
}

// ListTemplates returns all stored TemplateVMs.
func ListTemplates() []TemplateListItem {
	entries, err := os.ReadDir(TemplatesDir())
	if err != nil {
		return nil
	}
	var out []TemplateListItem
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		var m TemplateMeta
		if ok, err := ReadJSON(filepath.Join(TemplatesDir(), e.Name(), "meta.json"), &m); err != nil || !ok {
			continue
		}
		disk := filepath.Join(TemplatesDir(), e.Name(), "disk.qcow2")
		var size int64
		if st, err := os.Stat(disk); err == nil {
			size = st.Size()
		}
		out = append(out, TemplateListItem{
			Name:      firstNonEmpty(m.Name, e.Name()),
			OS:        firstNonEmpty(m.OS, "linux"),
			Disk:      disk,
			SizeBytes: size,
			CreatedAt: m.CreatedAt,
			SourceVM:  m.SourceVM,
			Driver:    m.Spec.Driver,
			MicroVM:   m.Spec.MicroVM,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// MarkTemplate converts a stopped VM into an immutable read-only TemplateVM.
func MarkTemplate(ctx context.Context, v *Virsh, vmName, templateName string) (TemplateMeta, error) {
	if v == nil {
		v = NewVirsh()
	}
	if _, err := ValidateName(templateName); err != nil {
		return TemplateMeta{}, fmt.Errorf("invalid template name: %s", templateName)
	}
	meta, err := LoadVM(vmName)
	if err != nil {
		return TemplateMeta{}, err
	}
	if v.IsRunning(ctx, vmName) {
		return TemplateMeta{}, fmt.Errorf("cannot mark running VM %q as a template; stop it first", vmName)
	}
	tdir := TemplateDir(templateName)
	if _, err := os.Stat(tdir); err == nil {
		return TemplateMeta{}, fmt.Errorf("template %q already exists (delete it first)", templateName)
	}
	if !fileExists(meta.Disk) {
		return TemplateMeta{}, fmt.Errorf("VM disk missing: %s", meta.Disk)
	}
	tpl, err := moveVMIntoTemplate(tdir, templateName, vmName, meta)
	if err != nil {
		return TemplateMeta{}, err
	}
	cleanupSourceVMAfterMark(ctx, v, vmName, meta)
	return tpl, nil
}

func moveVMIntoTemplate(tdir, templateName, vmName string, meta VMMeta) (TemplateMeta, error) {
	if err := os.MkdirAll(tdir, 0o755); err != nil {
		return TemplateMeta{}, err
	}
	tplDisk := filepath.Join(tdir, "disk.qcow2")
	tplNVRAM := filepath.Join(tdir, "nvram.fd")
	if err := os.Rename(meta.Disk, tplDisk); err != nil {
		return TemplateMeta{}, err
	}
	_ = os.Chmod(tplDisk, 0o444)
	if meta.NVRAM != "" && fileExists(meta.NVRAM) {
		_ = os.Rename(meta.NVRAM, tplNVRAM)
	}
	tpl := TemplateMeta{
		Name:      templateName,
		OS:        firstNonEmpty(meta.Spec.OS, "linux"),
		Spec:      meta.Spec,
		Disk:      tplDisk,
		NVRAM:     tplNVRAM,
		CreatedAt: time.Now().Unix(),
		SourceVM:  vmName,
	}
	if err := WriteJSON(filepath.Join(tdir, "meta.json"), tpl); err != nil {
		return TemplateMeta{}, err
	}
	return tpl, nil
}

func cleanupSourceVMAfterMark(ctx context.Context, v *Virsh, vmName string, meta VMMeta) {
	domUUID, _ := v.DomUUID(ctx, vmName)
	v.Undefine(ctx, vmName, true)
	for _, p := range []string{XMLPath(vmName), MetaPath(vmName), meta.SeedISO, meta.OEMISO, meta.SerialLog} {
		if p != "" {
			_ = os.Remove(p)
		}
	}
	_ = os.RemoveAll(filepath.Join(SharesDir(), vmName))
	removeSWTPMState(domUUID)
}

// DeleteTemplate deletes a stored TemplateVM (refusing if in use unless force is true).
func DeleteTemplate(ctx context.Context, v *Virsh, name string, force bool) error {
	if _, err := LoadTemplate(name); err != nil {
		return err
	}
	if !force {
		vms, _ := ListVMs(ctx, v)
		for _, item := range vms {
			if item.Template == name {
				return fmt.Errorf("template %q is used by VM %q (use --force)", name, item.Name)
			}
		}
	}
	tdir := TemplateDir(name)
	entries, _ := os.ReadDir(tdir)
	for _, e := range entries {
		_ = os.Chmod(filepath.Join(tdir, e.Name()), 0o644)
	}
	return os.RemoveAll(tdir)
}

func mergeTemplateSpec(base VMSpec, override *VMSpec, newName string) VMSpec {
	spec := base.Clone()
	spec.Name = newName
	if override == nil {
		return spec
	}
	spec.MemoryMB, spec.Cores, spec.Threads, spec.Sockets = override.MemoryMB, override.Cores, override.Threads, override.Sockets
	spec.Display, spec.Video, spec.MicroVM = override.Display, override.Video, override.MicroVM
	if len(override.USB) > 0 {
		spec.USB = override.USB
	}
	if len(override.NICs) > 0 {
		spec.NICs = override.NICs
	}
	if len(override.GPU) > 0 {
		spec.GPU = override.GPU
	}
	if override.SPICEPort > 0 {
		spec.SPICEPort = override.SPICEPort
	}
	if len(override.Shares) > 0 {
		spec.Shares = override.Shares
	}
	return spec
}

// CloneTemplate creates a persistent AppVM CoW clone from a TemplateVM.
func CloneTemplate(ctx context.Context, v *Virsh, template, name string, override *VMSpec, shares []Share) (VMMeta, error) {
	if _, err := ValidateName(name); err != nil {
		return VMMeta{}, err
	}
	if fileExists(MetaPath(name)) {
		return VMMeta{}, fmt.Errorf("VM %q already exists", name)
	}
	tpl, err := LoadTemplate(template)
	if err != nil {
		return VMMeta{}, err
	}
	spec := mergeTemplateSpec(tpl.Spec, override, name)
	if shares != nil {
		spec.Shares = shares
	}
	meta, err := buildCloneMeta(name, template, spec, tpl, false)
	if err != nil {
		return VMMeta{}, err
	}
	return finalizeCreatedVM(ctx, v, meta)
}

func buildCloneMeta(name, template string, spec VMSpec, tpl TemplateMeta, transient bool) (VMMeta, error) {
	if err := EnsureLayout(); err != nil {
		return VMMeta{}, err
	}
	disk := filepath.Join(ImagesDir(), name+".qcow2")
	if err := CreateOverlay(disk, tpl.Disk); err != nil {
		return VMMeta{}, err
	}
	nvram := filepath.Join(ImagesDir(), name+"-nvram.fd")
	if err := ensureNVRAM(nvram, spec, tpl.NVRAM); err != nil {
		_ = os.Remove(disk)
		return VMMeta{}, err
	}
	meta, err := newBaseMeta(name, spec, disk, nvram)
	if err != nil {
		_ = os.Remove(disk)
		_ = os.Remove(nvram)
		return VMMeta{}, err
	}
	meta.InstallMode, meta.Installed = false, true
	meta.Template, meta.Transient = template, transient
	return meta, nil
}

// DisposableOptions configures an ephemeral TemplateVM clone.
type DisposableOptions struct {
	ShareDirs []string
	NoShare   bool
	Name      string
	Start     bool
	Timeout   time.Duration
}

func makeDisposableName(template, explicit string) (string, error) {
	if explicit != "" {
		return ValidateName(explicit)
	}
	safe := sanitizeRE.ReplaceAllString(template, "-")
	if len(safe) > 28 {
		safe = safe[:28]
	}
	return ValidateName(fmt.Sprintf("disp-%s-%s", safe, uuid.NewString()[:8]))
}

// CreateDisposable creates (and optionally starts) a transient CoW clone from a TemplateVM.
func CreateDisposable(ctx context.Context, v *Virsh, template string, opts DisposableOptions) (*DisposableHandle, error) {
	if v == nil {
		v = NewVirsh()
	}
	tpl, err := LoadTemplate(template)
	if err != nil {
		return nil, err
	}
	dispName, err := makeDisposableName(template, opts.Name)
	if err != nil {
		return nil, err
	}
	spec, err := configureDisposableSpec(tpl.Spec.Clone(), dispName, template, opts)
	if err != nil {
		return nil, err
	}
	meta, err := buildCloneMeta(dispName, template, spec, tpl, true)
	if err != nil {
		return nil, err
	}
	if opts.NoShare || len(opts.ShareDirs) == 0 {
		meta.Shares = nil
	}
	handle := &DisposableHandle{Name: dispName, Template: template, Meta: meta}
	if opts.Start {
		if err := startDisposableHandle(ctx, v, handle, opts.Timeout); err != nil {
			return nil, err
		}
	}
	return handle, nil
}

func startDisposableHandle(ctx context.Context, v *Virsh, handle *DisposableHandle, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = 3 * time.Minute
	}
	client, err := StartDomain(ctx, v, &handle.Meta, true, true, timeout, false)
	if err != nil {
		CleanupDisposable(ctx, v, handle, true)
		return err
	}
	handle.Client = client
	return nil
}

func configureDisposableSpec(spec VMSpec, dispName, template string, opts DisposableOptions) (VMSpec, error) {
	spec.Name = dispName
	spec.Template = template
	if opts.NoShare || len(opts.ShareDirs) == 0 {
		spec.Shares = nil
		return spec, nil
	}
	shares := make([]Share, 0, len(opts.ShareDirs))
	for _, d := range opts.ShareDirs {
		abs, err := filepath.Abs(ExpandPath(d))
		if err != nil || !dirExists(abs) {
			return spec, fmt.Errorf("share directory does not exist: %s", d)
		}
		shares = append(shares, Share{Host: abs, Tag: "vmfe"})
	}
	spec.Shares = shares
	return spec, nil
}

// CleanupDisposable destroys the transient domain and removes every ephemeral artifact.
func CleanupDisposable(ctx context.Context, v *Virsh, handle *DisposableHandle, force bool) {
	if handle == nil {
		return
	}
	if v == nil {
		v = NewVirsh()
	}
	meta := handle.Meta
	domUUID, _ := v.DomUUID(ctx, meta.Name)
	if handle.Client != nil {
		handle.Client.Close()
		handle.Client = nil
	}
	StopDomain(ctx, v, meta, force, 30*time.Second, false, true)
	for _, p := range []string{meta.Disk, meta.NVRAM, meta.SerialLog, XMLPath(meta.Name), MetaPath(meta.Name)} {
		if p != "" {
			_ = os.Remove(p)
		}
	}
	removeSWTPMState(domUUID)
	if meta.KVMFRName != "" {
		_ = os.Remove(filepath.Join("/dev/shm", meta.KVMFRName))
	}
}
