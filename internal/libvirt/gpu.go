// SPDX-License-Identifier: Apache-2.0

package libvirt

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/google/uuid"
)

const (
	nvidiaVendorID = "0x10de"
	amdVendorID    = "0x1002"
	intelVendorID  = "0x8086"
)

var (
	HostDrivers = []string{"nvidia", "nvdriver", "nouveau", "none"}

	gpuClassPrefixes = []string{"0x0300", "0x0302", "0x0380"}
	profileSuffixRE  = regexp.MustCompile(`-(\d+[gm])$`)
	vramMiBRE        = regexp.MustCompile(`(\d+)\s*MiB`)
	vramGiBRE        = regexp.MustCompile(`(?i)(\d+)\s*GiB`)
	vramTypeGiBRE    = regexp.MustCompile(`-(\d+)g$`)
	vramTypeMiBRE    = regexp.MustCompile(`-(\d+)m$`)
)

// GPUInfo describes a host PCI GPU (vendor-neutral: NVIDIA, AMD, Intel, etc.).
type GPUInfo struct {
	BDF        string `json:"bdf"`
	Vendor     string `json:"vendor"`
	VendorName string `json:"vendor_name,omitempty"`
	Device     string `json:"device"`
	Driver     string `json:"driver"`
	Name       string `json:"name,omitempty"`
	VRAMMB     int    `json:"vram_mb,omitempty"`
}

// MdevType describes one VFIO mediated device profile exposed on a host GPU.
type MdevType struct {
	Parent      string `json:"parent"`
	TypeName    string `json:"type"`
	TypeDir     string `json:"type_dir,omitempty"`
	Available   int    `json:"available"`
	Description string `json:"description,omitempty"`
	VRAMMB      int    `json:"vram_mb,omitempty"`
}

// Profile extracts the trailing VRAM profile suffix (e.g. "2g") from TypeName.
func (t MdevType) Profile() string {
	if m := profileSuffixRE.FindStringSubmatch(t.TypeName); m != nil {
		return m[1]
	}
	return t.TypeName
}

// Attachment describes a resolved GPU attachment (mdev, PCI passthrough, or SR-IOV VF).
type Attachment struct {
	Kind    string `json:"kind" yaml:"kind"`
	BDF     string `json:"bdf,omitempty" yaml:"bdf,omitempty"`
	Type    string `json:"type,omitempty" yaml:"type,omitempty"`
	Profile string `json:"profile,omitempty" yaml:"profile,omitempty"`
	VRAMMB  int    `json:"vram_mb,omitempty" yaml:"vram_mb,omitempty"`
	UUID    string `json:"uuid,omitempty" yaml:"uuid,omitempty"`
	SRIOV   bool   `json:"sriov,omitempty" yaml:"sriov,omitempty"`
}

func readSysfs(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

func isGPUClass(classHex string) bool {
	low := strings.ToLower(classHex)
	for _, p := range gpuClassPrefixes {
		if strings.HasPrefix(low, p) {
			return true
		}
	}
	return false
}

func vendorDisplayName(vendorHex string) string {
	switch strings.ToLower(vendorHex) {
	case nvidiaVendorID:
		return "NVIDIA"
	case amdVendorID:
		return "AMD"
	case intelVendorID:
		return "Intel"
	default:
		return vendorHex
	}
}

// DetectGPUs discovers all display/3D PCI GPUs in sysfs across all vendors.
func DetectGPUs() []GPUInfo {
	devs, err := filepath.Glob("/sys/bus/pci/devices/*")
	if err != nil {
		return nil
	}
	sort.Strings(devs)
	var out []GPUInfo
	for _, dev := range devs {
		if !isGPUClass(readSysfs(filepath.Join(dev, "class"))) {
			continue
		}
		vendor := strings.ToLower(readSysfs(filepath.Join(dev, "vendor")))
		bdf := filepath.Base(dev)
		out = append(out, GPUInfo{
			BDF:        bdf,
			Vendor:     vendor,
			VendorName: vendorDisplayName(vendor),
			Device:     strings.ToLower(readSysfs(filepath.Join(dev, "device"))),
			Driver:     pciDriverName(dev),
			Name:       lspciName(bdf),
		})
	}
	return out
}

// DetectNVIDIAGPUs discovers NVIDIA display/3D PCI devices in sysfs.
func DetectNVIDIAGPUs() []GPUInfo {
	var out []GPUInfo
	for _, g := range DetectGPUs() {
		if strings.EqualFold(g.Vendor, nvidiaVendorID) {
			out = append(out, g)
		}
	}
	return out
}

func pciDriverName(dev string) string {
	target, err := os.Readlink(filepath.Join(dev, "driver"))
	if err != nil {
		return ""
	}
	return filepath.Base(target)
}

func lspciName(bdf string) string {
	bin, err := exec.LookPath("lspci")
	if err != nil {
		return ""
	}
	out, err := exec.Command(bin, "-Dnn", "-s", bdf).Output()
	if err != nil {
		return ""
	}
	_, desc, ok := strings.Cut(strings.TrimSpace(string(out)), " ")
	if !ok {
		return ""
	}
	return strings.TrimSpace(desc)
}

// SelectGPU selects an NVIDIA GPU by BDF or prefers 0000:01:00.0 / first NVIDIA GPU.
func SelectGPU(bdf string) (*GPUInfo, error) {
	gpus := DetectNVIDIAGPUs()
	if len(gpus) == 0 {
		return nil, nil
	}
	if bdf != "" {
		for i := range gpus {
			if strings.EqualFold(gpus[i].BDF, bdf) {
				return &gpus[i], nil
			}
		}
		return nil, fmt.Errorf("GPU not found at %s", bdf)
	}
	for i := range gpus {
		if gpus[i].BDF == "0000:01:00.0" {
			return &gpus[i], nil
		}
	}
	return &gpus[0], nil
}

func mdevTypeDirs(bdf string) []string {
	bases := []string{
		filepath.Join("/sys/bus/pci/devices", bdf, "mdev_supported_types"),
		filepath.Join("/sys/class/mdev_bus", bdf, "mdev_supported_types"),
	}
	for _, base := range bases {
		entries, err := os.ReadDir(base)
		if err != nil {
			continue
		}
		dirs := make([]string, 0, len(entries))
		for _, e := range entries {
			dirs = append(dirs, filepath.Join(base, e.Name()))
		}
		sort.Strings(dirs)
		return dirs
	}
	return nil
}

// ListMdevTypes enumerates available mediated device types on a PCI GPU.
func ListMdevTypes(bdf string) []MdevType {
	var out []MdevType
	for _, d := range mdevTypeDirs(bdf) {
		tname := filepath.Base(d)
		avail, _ := strconv.Atoi(readSysfs(filepath.Join(d, "available_instances")))
		display := readSysfs(filepath.Join(d, "name"))
		desc := readSysfs(filepath.Join(d, "description"))
		vram := parseMdevVRAM(tname, display, desc)
		out = append(out, MdevType{
			Parent:      bdf,
			TypeName:    tname,
			TypeDir:     d,
			Available:   avail,
			Description: firstNonEmpty(desc, display),
			VRAMMB:      vram,
		})
	}
	return out
}

func parseMdevVRAM(tname, display, desc string) int {
	text := tname + " " + display + " " + desc
	if m := vramMiBRE.FindStringSubmatch(text); m != nil {
		n, _ := strconv.Atoi(m[1])
		return n
	}
	if m := vramGiBRE.FindStringSubmatch(text); m != nil {
		n, _ := strconv.Atoi(m[1])
		return n * 1024
	}
	if m := vramTypeGiBRE.FindStringSubmatch(tname); m != nil {
		n, _ := strconv.Atoi(m[1])
		return n * 1024
	}
	if m := vramTypeMiBRE.FindStringSubmatch(tname); m != nil {
		n, _ := strconv.Atoi(m[1])
		return n
	}
	return 0
}

// AllMdevTypes returns all mdev types across the given (or all detected) GPUs.
func AllMdevTypes(gpus []GPUInfo) []MdevType {
	if gpus == nil {
		gpus = DetectGPUs()
	}
	var out []MdevType
	for _, g := range gpus {
		out = append(out, ListMdevTypes(g.BDF)...)
	}
	return out
}

// ListMdevs returns sorted UUIDs of currently created mediated devices.
func ListMdevs() []string {
	entries, err := os.ReadDir("/sys/bus/mdev/devices")
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.Name())
	}
	sort.Strings(out)
	return out
}

// CreateMdev allocates a mediated device of typeName on parent BDF.
func CreateMdev(bdf, typeName, mdevUUID string) (string, error) {
	types := map[string]MdevType{}
	names := make([]string, 0)
	for _, t := range ListMdevTypes(bdf) {
		types[t.TypeName] = t
		names = append(names, t.TypeName)
	}
	t, ok := types[typeName]
	if !ok {
		sort.Strings(names)
		return "", fmt.Errorf("mdev type %q not found on %s (available: %s)", typeName, bdf, firstNonEmpty(strings.Join(names, ", "), "none"))
	}
	if t.Available <= 0 {
		return "", fmt.Errorf("mdev type %q on %s has no available instances", typeName, bdf)
	}
	if mdevUUID == "" {
		mdevUUID = uuid.NewString()
	}
	if err := SudoWrite(filepath.Join(t.TypeDir, "create"), mdevUUID); err != nil {
		return "", err
	}
	if _, err := os.Stat(filepath.Join("/sys/bus/mdev/devices", mdevUUID)); err != nil {
		return "", fmt.Errorf("mdev %s was not created at %s/create", mdevUUID, t.TypeDir)
	}
	return mdevUUID, nil
}

// RemoveMdev removes a mediated device UUID if it exists.
func RemoveMdev(mdevUUID string) error {
	devDir := filepath.Join("/sys/bus/mdev/devices", mdevUUID)
	if _, err := os.Stat(devDir); err != nil {
		return nil
	}
	return SudoWrite(filepath.Join(devDir, "remove"), "1")
}

// ChooseMdevType selects the best matching mediated device type for profile and guest OS.
func ChooseMdevType(types []MdevType, profile, guestOS string) *MdevType {
	if len(types) == 0 {
		return nil
	}
	if profile != "" && profile != "auto" {
		return chooseNamedProfile(types, profile)
	}
	prefs := []string{"2g", "1g", "4g"}
	if guestOS == "windows" {
		prefs = []string{"4g", "2g", "1g"}
	}
	for _, p := range prefs {
		if match := findAvailableSuffix(types, "-"+p); match != nil {
			return match
		}
	}
	for i := range types {
		if types[i].Available > 0 {
			return &types[i]
		}
	}
	return nil
}

func chooseNamedProfile(types []MdevType, profile string) *MdevType {
	var matched []MdevType
	for _, t := range types {
		if strings.HasSuffix(t.TypeName, "-"+profile) || t.TypeName == profile || strings.Contains(t.TypeName, profile) {
			matched = append(matched, t)
		}
	}
	for i := range matched {
		if matched[i].Available > 0 {
			return &matched[i]
		}
	}
	if len(matched) > 0 {
		return &matched[0]
	}
	return nil
}

func findAvailableSuffix(types []MdevType, suffix string) *MdevType {
	for i := range types {
		if strings.HasSuffix(types[i].TypeName, suffix) && types[i].Available > 0 {
			return &types[i]
		}
	}
	return nil
}

// ResolveGPUSpecs converts VMSpec.GPU strings into concrete GPU Attachments.
func ResolveGPUSpecs(spec VMSpec) ([]Attachment, error) {
	gpus := DetectGPUs()
	var out []Attachment
	for _, item := range spec.GPU {
		att, ok, err := resolveOneGPUSpec(spec, gpus, item)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, att)
		}
	}
	return out, nil
}

func resolveOneGPUSpec(spec VMSpec, gpus []GPUInfo, item string) (Attachment, bool, error) {
	kind, val, hasColon := strings.Cut(item, ":")
	kind = strings.ToLower(strings.TrimSpace(kind))
	val = strings.TrimSpace(val)
	if !hasColon {
		val = ""
	}
	switch kind {
	case "", "none":
		return Attachment{}, false, nil
	case "vgsp", "vgpu", "vgpu_rs", "openiov", "mdev":
		return resolveMdevSpec(spec, gpus, item, kind, val)
	case "passthrough", "vfio", "pci":
		if val == "" {
			return Attachment{}, false, fmt.Errorf("gpu spec %q requires a PCI address after ':' (e.g. passthrough:0000:01:00.0)", item)
		}
		return Attachment{Kind: "pci", BDF: strings.ToLower(val)}, true, nil
	case "sriov":
		return resolveSRIOVSpec(gpus, spec.BlacklistPCI, item)
	default:
		return Attachment{}, false, fmt.Errorf("unsupported gpu specification %q (use passthrough:<bdf>, sriov:auto, mdev:<type>, or vgsp:<profile>)", item)
	}
}

func resolveMdevSpec(spec VMSpec, gpus []GPUInfo, item, kind, val string) (Attachment, bool, error) {
	claimedVgpuRS := VgpuRSClaimedBDFs()
	restrictToVgpuRS := kind == "vgpu_rs" || kind == "openiov"
	excludeVgpuRS := kind == "vgsp"
	if restrictToVgpuRS {
		if !IsVgpuRSLoaded() {
			return Attachment{}, false, fmt.Errorf("gpu spec %q requires open-iov-rs (vgpu_rs.ko) to be loaded on host", item)
		}
		if len(claimedVgpuRS) == 0 {
			return Attachment{}, false, fmt.Errorf("gpu spec %q: vgpu_rs.ko is loaded but reports no claimed PCI BDFs in /sys/module/vgpu_rs/parameters/bdf", item)
		}
	}
	for _, g := range gpus {
		if isBlacklistedPCI(g.BDF, spec.BlacklistPCI) {
			continue
		}
		isClaimed := claimedVgpuRS[strings.ToLower(g.BDF)]
		if restrictToVgpuRS && !isClaimed {
			continue
		}
		if excludeVgpuRS && isClaimed {
			continue
		}
		types := ListMdevTypes(g.BDF)
		chosen := pickMdevForGPU(types, kind, val, spec.EffectiveOS())
		if chosen != nil {
			return Attachment{
				Kind:    "mdev",
				BDF:     g.BDF,
				Type:    chosen.TypeName,
				Profile: chosen.Profile(),
				VRAMMB:  chosen.VRAMMB,
			}, true, nil
		}
	}
	var avail []string
	allTypes := AllMdevTypes(gpus)
	if restrictToVgpuRS {
		allTypes = FilterVgpuRSMdevTypes(allTypes)
	}
	for _, t := range allTypes {
		avail = append(avail, t.TypeName)
	}
	return Attachment{}, false, fmt.Errorf("no mdev type matches %q on available GPUs (available: %s)", item, firstNonEmpty(strings.Join(avail, ", "), "none"))
}

func pickMdevForGPU(types []MdevType, kind, val, guestOS string) *MdevType {
	if kind == "mdev" && val != "" {
		for i := range types {
			if strings.Contains(types[i].TypeName, val) && types[i].Available > 0 {
				return &types[i]
			}
		}
		return nil
	}
	return ChooseMdevType(types, firstNonEmpty(val, "auto"), guestOS)
}

func isBlacklistedPCI(bdf string, blacklist []string) bool {
	low := strings.ToLower(bdf)
	for _, b := range blacklist {
		if strings.Contains(low, strings.ToLower(b)) {
			return true
		}
	}
	return false
}

func resolveSRIOVSpec(gpus []GPUInfo, blacklist []string, item string) (Attachment, bool, error) {
	for _, g := range gpus {
		if isBlacklistedPCI(g.BDF, blacklist) {
			continue
		}
		if vf, ok := firstAvailableVF(g.BDF); ok {
			return Attachment{Kind: "pci", BDF: vf, SRIOV: true}, true, nil
		}
	}
	return Attachment{}, false, fmt.Errorf("no SR-IOV VF available for %q", item)
}

func firstAvailableVF(parentBDF string) (string, bool) {
	if _, err := os.Stat(filepath.Join("/sys/bus/pci/devices", parentBDF, "sriov_numvfs")); err != nil {
		return "", false
	}
	vfs, _ := filepath.Glob(filepath.Join("/sys/bus/pci/devices", parentBDF, "virtfn*"))
	sort.Strings(vfs)
	for _, vf := range vfs {
		realPath, err := filepath.EvalSymlinks(vf)
		if err != nil {
			continue
		}
		vfBDF := filepath.Base(realPath)
		if _, err := os.Stat(filepath.Join("/sys/bus/pci/devices", vfBDF, "driver")); err == nil {
			return vfBDF, true
		}
	}
	return "", false
}

// CreateAttachmentDevices instantiates any mdev attachments not yet present in sysfs.
// If any attachment fails to create, all newly created mdevs in this call are rolled back.
func CreateAttachmentDevices(attachments []Attachment) ([]Attachment, error) {
	out := make([]Attachment, 0, len(attachments))
	var created []Attachment
	for _, att := range attachments {
		a, newlyCreated, err := ensureOneAttachment(att)
		if err != nil {
			RemoveAttachmentDevices(created)
			return nil, err
		}
		if newlyCreated {
			created = append(created, a)
		}
		out = append(out, a)
	}
	return out, nil
}

func ensureOneAttachment(a Attachment) (Attachment, bool, error) {
	if a.Kind != "mdev" {
		return a, false, nil
	}
	if a.UUID != "" && dirExists(filepath.Join("/sys/bus/mdev/devices", a.UUID)) {
		return a, false, nil
	}
	id, err := CreateMdev(a.BDF, a.Type, a.UUID)
	if err != nil {
		return Attachment{}, false, err
	}
	a.UUID = id
	return a, true, nil
}

// RemoveAttachmentDevices removes all mdev attachments.
func RemoveAttachmentDevices(attachments []Attachment) {
	for _, a := range attachments {
		if a.Kind == "mdev" && a.UUID != "" {
			_ = RemoveMdev(a.UUID)
		}
	}
}

func dirExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// HostDriverModules returns the kernel module names for an NVIDIA host accelerator driver.
func HostDriverModules(driver string) []string {
	switch driver {
	case "nvidia":
		return []string{"nvidia", "nvidia_modeset", "nvidia_drm", "nvidia_uvm"}
	case "nvdriver":
		return []string{"nvidia_rs", "nvidia_rs_modeset", "nvidia_rs_drm"}
	case "nouveau":
		return []string{"nouveau"}
	default:
		return nil
	}
}

// DetectGPUArch maps an NVIDIA PCI device ID to its GSP architecture family.
func DetectGPUArch(gpu *GPUInfo) string {
	if gpu == nil {
		gpu, _ = SelectGPU("")
	}
	if gpu == nil {
		return "tu102"
	}
	devHex := strings.TrimPrefix(strings.ToLower(gpu.Device), "0x")
	d, err := strconv.ParseInt(devHex, 16, 32)
	if err != nil {
		return "tu102"
	}
	switch {
	case d >= 0x1600 && d <= 0x1FFF:
		return "tu102"
	case d >= 0x2000 && d <= 0x25FF:
		return "ga102"
	case d >= 0x2600 && d <= 0x2AFF:
		return "ad102"
	case d >= 0x2E00 && d <= 0x2EFF:
		return "gb10"
	case d >= 0x2B00 && d <= 0x2FFF:
		return "gb202"
	default:
		return "tu102"
	}
}

// IsVgpuRSLoaded reports whether the open-iov-rs kernel module (vgpu_rs.ko) is active.
func IsVgpuRSLoaded() bool {
	return dirExists("/sys/module/vgpu_rs")
}

// VgpuRSClaimedBDFs parses the canonical PCI BDF(s) claimed by vgpu_rs.ko from sysfs.
// Returns an empty map if the module is not loaded or the bdf parameter is missing/empty.
func VgpuRSClaimedBDFs() map[string]bool {
	claimed := make(map[string]bool)
	raw, err := os.ReadFile("/sys/module/vgpu_rs/parameters/bdf")
	if err != nil {
		return claimed
	}
	for _, tok := range strings.Split(strings.TrimSpace(string(raw)), ",") {
		t := strings.ToLower(strings.TrimSpace(tok))
		if t == "" {
			continue
		}
		if strings.Count(t, ":") == 1 {
			t = "0000:" + t
		}
		claimed[t] = true
	}
	return claimed
}

// HasVgpuRSAttachment reports whether any mdev attachment belongs to a GPU claimed by vgpu_rs.ko.
func HasVgpuRSAttachment(atts []Attachment) bool {
	claimed := VgpuRSClaimedBDFs()
	if len(claimed) == 0 {
		return false
	}
	for _, a := range atts {
		if a.Kind == "mdev" && claimed[strings.ToLower(a.BDF)] {
			return true
		}
	}
	return false
}

// FilterVgpuRSMdevTypes restricts mdev types to PCI parents claimed by vgpu_rs.ko.
func FilterVgpuRSMdevTypes(all []MdevType) []MdevType {
	claimed := VgpuRSClaimedBDFs()
	if len(claimed) == 0 {
		return nil
	}
	var out []MdevType
	for _, mt := range all {
		if claimed[strings.ToLower(mt.Parent)] {
			out = append(out, mt)
		}
	}
	return out
}

// FirmwarePathForArch locates a GSP firmware file under /lib/firmware.
func FirmwarePathForArch(arch, version string) string {
	if version == "" {
		version = "570.144"
	}
	candidates := []string{
		fmt.Sprintf("nvidia/%s/gsp/gsp-%s.bin", arch, version),
		fmt.Sprintf("nvidia/%s/gsp/gsp-570.144.bin", arch),
	}
	for _, c := range candidates {
		if _, err := os.Stat(filepath.Join("/lib/firmware", c)); err == nil {
			return c
		}
	}
	matches, _ := filepath.Glob(fmt.Sprintf("/lib/firmware/nvidia/%s*/gsp/gsp-*.bin", arch))
	sort.Strings(matches)
	if len(matches) > 0 {
		return strings.TrimPrefix(matches[0], "/lib/firmware/")
	}
	return ""
}

// VGSPModuleParams builds the optional modprobe parameter string for Open-IOV vgsp.ko.
func VGSPModuleParams(hostDriver, gpuBDF string, hostVRAMMB int, hostVideo *bool) string {
	if hostDriver == "" {
		hostDriver = "nvidia"
	}
	if hostVRAMMB <= 0 {
		hostVRAMMB = 2048
	}
	selected, _ := SelectGPU(gpuBDF)
	arch := DetectGPUArch(selected)
	fw := firstNonEmpty(FirmwarePathForArch(arch, "570.144"), fmt.Sprintf("nvidia/%s/gsp/gsp-570.144.bin", arch))
	params := []string{
		"gsp_phys_gpu=1", "gsp_phys_hazard_ack=1", "gsp_phys_boot=1", "gsp_phys_nocat=1", "gsp_phys_fw=" + fw,
		"gsp_phys_guest_mem=1", "gsp_phys_gr_forward=1", "cuda_bridge=0",
		"gsp_phys_rmcall_engine=1", "gsp_phys_rmcall_golden=1", "gsp_phys_rmcall_gr_promote=35",
		"gsp_phys_rmcall_fwclient_mask=0xE3F", "gsp_phys_rmcall_vas_shared=1", "gsp_phys_rmcall_srv_ctxcommit=0",
		"gsp_phys_rmcall_gr_qmdwin=1", "gsp_phys_rmcall_gr_shadow_win0=1", "gsp_phys_rmcall_gr_lmem_en=1",
		"gsp_phys_rmcall_gr_skedrec=1", "gsp_phys_rmcall_gr_inst_sys=1", "gsp_phys_rmcall_gr_r1_first=1",
		"gsp_phys_gddr6_vram=1", "gsp_phys_perf_boost=1", "gsp_phys_verbatim_gl=2",
		"gsp_phys_verbatim_ce=1", "gsp_phys_verbatim_cuda=1", "gsp_phys_verbatim_grwd=3", "bar1_mmu=1",
	}
	if arch == "tu102" {
		params = append(params, "vdisp_display_fuse=1", "vdisp_pci_dev=0x1e81", "vdisp_pci_subdev=0x13a0")
	}
	if gpuBDF != "" {
		params = append(params, "gsp_phys_bdf="+gpuBDF)
	}
	enableVideo := hostDriver != "none"
	if hostVideo != nil {
		enableVideo = *hostVideo
	}
	if enableVideo {
		params = append(params, "vgsp_host_video=1", fmt.Sprintf("vgsp_host_vram_mb=%d", hostVRAMMB), "vgsp_host_disp_passthrough=1")
	} else {
		params = append(params, "vgsp_host_video=0")
	}
	return strings.Join(params, " ")
}
