// SPDX-License-Identifier: Apache-2.0

package libvirt

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// VMMeta is the persisted JSON metadata for a libvirt VM.
type VMMeta struct {
	Version      int          `json:"version"`
	Name         string       `json:"name"`
	Spec         VMSpec       `json:"spec"`
	Disk         string       `json:"disk"`
	NVRAM        string       `json:"nvram"`
	SeedISO      string       `json:"seed_iso,omitempty"`
	OEMISO       string       `json:"oem_iso,omitempty"`
	InstallISO   string       `json:"install_iso,omitempty"`
	VirtioWinISO string       `json:"virtio_win_iso,omitempty"`
	AgentSock    string       `json:"agent_sock"`
	QGASock      string       `json:"qga_sock,omitempty"`
	SerialLog    string       `json:"serial_log,omitempty"`
	Shares       []ShareMount `json:"shares,omitempty"`
	Attachments  []Attachment `json:"attachments,omitempty"`
	MACs         []string     `json:"macs,omitempty"`
	KVMFRName    string       `json:"kvmfr_name,omitempty"`
	SPICEPort    int          `json:"spice_port,omitempty"`
	InstallMode  bool         `json:"install_mode"`
	Installed    bool         `json:"installed"`
	Template     string       `json:"template,omitempty"`
	Transient    bool         `json:"transient,omitempty"`
	CreatedAt    int64        `json:"created_at"`
}

// VMListItem summarizes one libvirt VM for list views.
type VMListItem struct {
	Name      string `json:"name"`
	OS        string `json:"os"`
	State     string `json:"state"`
	Template  string `json:"template,omitempty"`
	Installed bool   `json:"installed"`
	Disk      string `json:"disk"`
	MemoryMB  int    `json:"memory_mb"`
	VCPUs     int    `json:"vcpus"`
}

// VMStatus provides detailed runtime status for a single VM.
type VMStatus struct {
	Name        string         `json:"name"`
	State       string         `json:"state"`
	GuestOS     string         `json:"guest_os"`
	Installed   bool           `json:"installed"`
	InstallMode bool           `json:"install_mode"`
	Template    string         `json:"template,omitempty"`
	IP          string         `json:"ip,omitempty"`
	AgentReady  bool           `json:"agent_ready"`
	Agent       map[string]any `json:"agent,omitempty"`
	Disk        string         `json:"disk"`
	Shares      []ShareMount   `json:"shares"`
	Attachments []Attachment   `json:"attachments"`
	SPICEPort   int            `json:"spice_port,omitempty"`
	KVMFRName   string         `json:"kvmfr_name,omitempty"`
	XML         string         `json:"xml"`
}

// BuildOptions controls BuildVM execution.
type BuildOptions struct {
	Name           string
	BaseImage      string
	ISO            string
	VirtioWin      string
	TemplateOut    string
	Force          bool
	Install        bool
	FetchArtifacts bool
	Timeout        time.Duration
	CloudInit      CloudInitOptions
}

// MetaPath returns the metadata JSON file path for a VM.
func MetaPath(name string) string { return filepath.Join(VMsDir(), name+".json") }

// XMLPath returns the domain XML file path for a VM.
func XMLPath(name string) string { return filepath.Join(VMsDir(), name+".xml") }

// LoadVM loads persisted VM metadata by name.
func LoadVM(name string) (VMMeta, error) {
	var m VMMeta
	found, err := ReadJSON(MetaPath(name), &m)
	if err != nil {
		return VMMeta{}, err
	}
	if !found {
		return VMMeta{}, fmt.Errorf("no such VM: %s", name)
	}
	return m, nil
}

// SaveVM atomically persists VM metadata.
func SaveVM(meta VMMeta) error {
	return WriteJSON(MetaPath(meta.Name), meta)
}

// ListVMs returns all libvirt VMs tracked in VMsDir with their live libvirt states.
func ListVMs(ctx context.Context, v *Virsh) ([]VMListItem, error) {
	if v == nil {
		v = NewVirsh()
	}
	matches, _ := filepath.Glob(filepath.Join(VMsDir(), "*.json"))
	sort.Strings(matches)
	out := make([]VMListItem, 0, len(matches))
	for _, p := range matches {
		var m VMMeta
		if ok, err := ReadJSON(p, &m); err != nil || !ok {
			continue
		}
		state := firstNonEmpty(v.DomState(ctx, m.Name), "absent")
		out = append(out, VMListItem{
			Name:      m.Name,
			OS:        firstNonEmpty(m.Spec.OS, "linux"),
			State:     state,
			Template:  m.Template,
			Installed: m.Installed,
			Disk:      m.Disk,
			MemoryMB:  m.Spec.MemoryMB,
			VCPUs:     m.Spec.VCPUs(),
		})
	}
	return out, nil
}

// ResolveShares ensures host share directories exist and deduplicates share tags.
func ResolveShares(spec VMSpec, override []Share) ([]ShareMount, error) {
	src := spec.Shares
	if override != nil {
		src = override
	}
	seen := map[string]bool{}
	var out []ShareMount
	for _, sh := range src {
		host, err := filepath.Abs(ExpandPath(sh.Host))
		if err != nil {
			return nil, err
		}
		if err := os.MkdirAll(host, 0o755); err != nil {
			return nil, err
		}
		_ = os.Chmod(host, 0o755)
		tag := firstNonEmpty(sanitizeRE.ReplaceAllString(firstNonEmpty(sh.Tag, "vmfe"), "-"), "vmfe")
		if seen[tag] {
			continue
		}
		seen[tag] = true
		out = append(out, ShareMount{
			Tag:       tag,
			HostDir:   host,
			GuestPath: sh.GuestPath(spec.EffectiveOS()),
			ReadOnly:  sh.ReadOnly,
		})
	}
	return out, nil
}

func ensureNVRAM(path string, spec VMSpec, templateNVRAM string) error {
	if fileExists(path) || spec.Firmware == "bios" || spec.Firmware == "seabios" {
		return nil
	}
	src := templateNVRAM
	if src == "" || !fileExists(src) {
		_, tpl, err := OVMFPaths(spec.Firmware == "uefi-secure", "")
		if err != nil {
			return err
		}
		src = tpl
	}
	return copyFileSimple(src, path, 0o644)
}

func copyFileSimple(src, dst string, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

func ensureQCow2Base(basePath string) (string, error) {
	out, err := exec.Command("qemu-img", "info", "--output=json", basePath).Output()
	if err != nil {
		return "", fmt.Errorf("qemu-img info %s: %w", basePath, err)
	}
	var info struct {
		Format string `json:"format"`
	}
	_ = json.Unmarshal(out, &info)
	if info.Format == "qcow2" {
		return basePath, nil
	}
	if err := EnsureCache(); err != nil {
		return "", err
	}
	stem := strings.TrimSuffix(filepath.Base(basePath), filepath.Ext(basePath))
	converted := filepath.Join(CacheDir(), "base-"+stem+".qcow2")
	if !fileExists(converted) {
		if err := runSimple("qemu-img", "convert", "-O", "qcow2", basePath, converted); err != nil {
			return "", err
		}
	}
	return converted, nil
}

// CreateOverlay creates a thin CoW qcow2 overlay backed by backingPath.
func CreateOverlay(diskPath, backingPath string) error {
	if err := os.MkdirAll(filepath.Dir(diskPath), 0o755); err != nil {
		return err
	}
	_ = os.Remove(diskPath)
	if err := runSimple("qemu-img", "create", "-f", "qcow2", "-F", "qcow2", "-b", backingPath, diskPath); err != nil {
		return err
	}
	_ = os.Chmod(diskPath, 0o644)
	return nil
}

func newBaseMeta(name string, spec VMSpec, disk, nvram string) (VMMeta, error) {
	atts, err := ResolveGPUSpecs(spec)
	if err != nil {
		return VMMeta{}, err
	}
	for i := range atts {
		if atts[i].Kind == "mdev" && atts[i].UUID == "" {
			atts[i].UUID = uuid.NewString()
		}
	}
	shares, err := ResolveShares(spec, nil)
	if err != nil {
		return VMMeta{}, err
	}
	return VMMeta{
		Version:     2,
		Name:        name,
		Spec:        spec,
		Disk:        disk,
		NVRAM:       nvram,
		AgentSock:   filepath.Join(RunDir(), name+".agent.sock"),
		QGASock:     filepath.Join(RunDir(), name+".qga.sock"),
		SerialLog:   filepath.Join(LogsDir(), name+"-serial.log"),
		Shares:      shares,
		Attachments: atts,
		MACs:        resolveMACs(name, spec.NICs),
		KVMFRName:   resolveKVMFRName(name, ""),
		SPICEPort:   spec.SPICEPort,
		Installed:   true,
		CreatedAt:   time.Now().Unix(),
	}, nil
}

func resolveMACs(name string, nics []map[string]string) []string {
	n := max(1, len(nics))
	macs := make([]string, n)
	for i := range n {
		mac := ""
		if i < len(nics) {
			mac = strings.ToLower(strings.TrimSpace(nics[i]["mac"]))
		}
		if mac == "" {
			mac = MACFor(name, i)
		}
		macs[i] = mac
	}
	return macs
}

// BuildXMLFromMeta renders the domain XML for a VMMeta.
func BuildXMLFromMeta(meta VMMeta) (string, error) {
	im := meta.InstallMode
	win := meta.Spec.EffectiveOS() == "windows"
	opts := DomainOptions{
		DiskPath:    meta.Disk,
		AgentSock:   meta.AgentSock,
		QGASock:     meta.QGASock,
		ShareMounts: meta.Shares,
		MACs:        meta.MACs,
		Attachments: meta.Attachments,
		KVMFRName:   meta.KVMFRName,
		SPICEPort:   meta.SPICEPort,
		SerialLog:   meta.SerialLog,
	}
	if im {
		opts.InstallISO = meta.InstallISO
		opts.OEMISO = meta.OEMISO
		opts.VirtioWinISO = meta.VirtioWinISO
	}
	if !win {
		opts.SeedISO = meta.SeedISO
	}
	if meta.Spec.Firmware != "bios" && meta.Spec.Firmware != "seabios" {
		opts.NVRAMPath = meta.NVRAM
	}
	if win && meta.Installed && !meta.InstallMode && hasMdevAttachment(meta.Attachments) && !HasVgpuRSAttachment(meta.Attachments) && meta.Spec.Display == "looking-glass" && (meta.Spec.Video == "" || meta.Spec.Video == "auto") {
		opts.VideoNone = true
	}
	return BuildDomainXML(meta.Spec, meta.Name, opts)
}

func defineOrCreate(ctx context.Context, v *Virsh, meta VMMeta, transient bool) (string, error) {
	xmlText, err := BuildXMLFromMeta(meta)
	if err != nil {
		return "", err
	}
	xp := XMLPath(meta.Name)
	if err := AtomicWrite(xp, []byte(xmlText), 0o644); err != nil {
		return "", err
	}
	if transient {
		return xp, v.CreateTransient(ctx, xp)
	}
	if err := v.Define(ctx, xp); err != nil {
		if strings.Contains(err.Error(), "already exists with uuid") {
			v.Undefine(ctx, meta.Name, false)
			if err2 := v.Define(ctx, xp); err2 != nil {
				return xp, err2
			}
		} else {
			return xp, err
		}
	}
	if meta.Spec.Autostart {
		_ = v.Autostart(ctx, meta.Name, true)
	}
	return xp, nil
}

func cleanupSockets(meta VMMeta) {
	for _, p := range []string{meta.AgentSock, meta.QGASock} {
		if p != "" {
			_ = os.Remove(p)
		}
	}
}

func kickBootCD(ctx context.Context, v *Virsh, name string, d time.Duration) {
	end := time.Now().Add(d)
	for time.Now().Before(end) {
		if !v.IsRunning(ctx, name) {
			return
		}
		v.SendKey(ctx, name, "KEY_ENTER")
		if err := SleepContext(ctx, 500*time.Millisecond); err != nil {
			return
		}
	}
}

// StartDomain creates mdev attachments, boots the libvirt domain, waits for vmfe-guest, and runs hooks.
func StartDomain(ctx context.Context, v *Virsh, meta *VMMeta, transient, waitAgent bool, timeout time.Duration, runHooks bool) (*GuestClient, error) {
	if v == nil {
		v = NewVirsh()
	}
	cleanupSockets(*meta)
	if len(meta.Attachments) == 0 && len(meta.Spec.GPU) > 0 {
		resolved, err := ResolveGPUSpecs(meta.Spec)
		if err != nil {
			return nil, err
		}
		meta.Attachments = resolved
	}
	atts, err := CreateAttachmentDevices(meta.Attachments)
	if err != nil {
		return nil, err
	}
	meta.Attachments = atts
	client, err := bootAndWaitDomain(ctx, v, meta, transient, waitAgent, timeout, runHooks)
	if err != nil {
		// Ensure QEMU releases any open VFIO/mdev handles before removing mdevs from sysfs.
		v.Destroy(ctx, meta.Name)
		RemoveAttachmentDevices(meta.Attachments)
		cleanupSockets(*meta)
		return nil, err
	}
	return client, nil
}

func bootAndWaitDomain(ctx context.Context, v *Virsh, meta *VMMeta, transient, waitAgent bool, timeout time.Duration, runHooks bool) (*GuestClient, error) {
	if err := launchDomainInstance(ctx, v, *meta, transient, waitAgent); err != nil {
		return nil, err
	}
	if !waitAgent {
		return nil, nil
	}
	client, err := WaitForAgent(ctx, meta.AgentSock, timeout, func() bool { return v.IsRunning(ctx, meta.Name) })
	if err != nil {
		return nil, err
	}
	if runHooks {
		if err := runStartHooks(ctx, v, *meta, client); err != nil {
			client.Close()
			return nil, err
		}
	}
	return client, nil
}

func launchDomainInstance(ctx context.Context, v *Virsh, meta VMMeta, transient, waitAgent bool) error {
	if transient {
		v.Destroy(ctx, meta.Name)
		v.Undefine(ctx, meta.Name, true)
		_, err := defineOrCreate(ctx, v, meta, true)
		if err == nil {
			ensureKVMFRPermissions(meta.KVMFRName)
			registerVGSPGuestRAM(meta)
		}
		return err
	}
	if _, err := defineOrCreate(ctx, v, meta, false); err != nil {
		return err
	}
	if v.IsRunning(ctx, meta.Name) {
		v.Destroy(ctx, meta.Name)
	}
	if hasMdevAttachment(meta.Attachments) && dirExists("/sys/module/vgsp") {
		if _, err := v.Run(ctx, "start", "--paused", meta.Name); err != nil {
			return err
		}
		ensureKVMFRPermissions(meta.KVMFRName)
		registerVGSPGuestRAM(meta)
		if _, err := v.Run(ctx, "resume", meta.Name); err != nil {
			return err
		}
	} else {
		if err := v.Start(ctx, meta.Name); err != nil {
			return err
		}
		ensureKVMFRPermissions(meta.KVMFRName)
	}
	if !waitAgent && meta.InstallMode {
		kickBootCD(ctx, v, meta.Name, 9*time.Second)
	}
	return nil
}

func registerVGSPGuestRAM(meta VMMeta) {
	mdevUUID := firstMdevUUID(meta.Attachments)
	if mdevUUID == "" || !dirExists("/sys/module/vgsp") {
		return
	}
	memfdPath := ""
	for range 10 {
		if memfdPath = findQEMUMemfdPath(meta.Name); memfdPath != "" {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	if memfdPath == "" {
		return
	}
	totalBytes := uint64(max(meta.Spec.MemoryMB, 512)) << 20
	const lowSplit = uint64(0x80000000)
	lowSize := min(totalBytes, lowSplit)
	writeVGSPGuestRAMLine(fmt.Sprintf("%s %s 0x0 0x0 0x%x", mdevUUID, memfdPath, lowSize))
	if totalBytes > lowSplit {
		writeVGSPGuestRAMLine(fmt.Sprintf("%s %s 0x100000000 0x%x 0x%x", mdevUUID, memfdPath, lowSplit, totalBytes-lowSplit))
	}
}

func writeVGSPGuestRAMLine(line string) {
	if err := SudoWrite("/sys/kernel/debug/vgsp/gsp-phys-guest-ram", line); err != nil {
		_ = SudoWrite("/sys/module/vgsp/parameters/gsp_phys_guest_ram", line)
	}
}

func firstMdevUUID(atts []Attachment) string {
	for _, a := range atts {
		if a.Kind == "mdev" && a.UUID != "" {
			return a.UUID
		}
	}
	return ""
}

func findQEMUMemfdPath(vmName string) string {
	pattern := "guest=" + regexp.QuoteMeta(vmName) + "(,|[[:space:]]|$)"
	pidOut, err := exec.Command("pgrep", "-f", pattern).Output()
	if err != nil {
		return ""
	}
	pid := strings.TrimSpace(strings.Split(strings.TrimSpace(string(pidOut)), "\n")[0])
	if pid == "" {
		return ""
	}
	lsOut, err := exec.Command("sudo", "-n", "ls", "-l", fmt.Sprintf("/proc/%s/fd", pid)).Output()
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(lsOut), "\n") {
		if !strings.Contains(line, "memfd:memory-backend-memfd") {
			continue
		}
		fields := strings.Fields(line)
		for i, tok := range fields {
			if tok == "->" && i > 0 {
				return fmt.Sprintf("/proc/%s/fd/%s", pid, fields[i-1])
			}
		}
	}
	return ""
}

func ensureKVMFRPermissions(kvmfrName string) {
	if kvmfrName == "" {
		return
	}
	shm := filepath.Join("/dev/shm", kvmfrName)
	if _, err := os.Stat(shm); err != nil {
		return
	}
	if err := os.Chmod(shm, 0o666); err != nil {
		_ = runSimple("sudo", "-n", "chmod", "0666", shm)
	}
}

func runStartHooks(ctx context.Context, v *Virsh, meta VMMeta, client *GuestClient) error {
	if err := runGuestHooks(meta, meta.Spec.GuestStart, client); err != nil {
		return err
	}
	return runHostHooks(ctx, v, meta, meta.Spec.StartupCommands)
}

// StopDomain runs stop hooks, stops the libvirt domain, removes mdevs, and cleans sockets.
func StopDomain(ctx context.Context, v *Virsh, meta VMMeta, force bool, timeout time.Duration, runHooks, transient bool) {
	if v == nil {
		v = NewVirsh()
	}
	running := v.IsRunning(ctx, meta.Name)
	if running && runHooks {
		runStopHooksBestEffort(ctx, v, meta)
	}
	if running {
		if force {
			v.Destroy(ctx, meta.Name)
		} else {
			v.Shutdown(ctx, meta.Name, timeout, true)
		}
	}
	RemoveAttachmentDevices(meta.Attachments)
	cleanupSockets(meta)
	if transient {
		v.Undefine(ctx, meta.Name, true)
		_ = os.Remove(XMLPath(meta.Name))
	} else {
		_, _ = defineOrCreate(ctx, v, meta, false)
	}
}

func runStopHooksBestEffort(ctx context.Context, v *Virsh, meta VMMeta) {
	if meta.AgentSock != "" && fileExists(meta.AgentSock) {
		c := NewGuestClient(meta.AgentSock)
		if err := c.Connect(2 * time.Second); err == nil {
			_ = runGuestHooks(meta, meta.Spec.GuestStop, c)
			c.Close()
		}
	}
	_ = runHostHooks(ctx, v, meta, meta.Spec.TeardownCommands)
}

// ResolveVirtioWin returns a libvirt-readable virtio-win.iso path inside ISOsDir.
func ResolveVirtioWin(override string, fetch bool) (string, error) {
	dest := filepath.Join(ISOsDir(), "virtio-win.iso")
	src, err := pickVirtioWinSource(override, dest, fetch)
	if err != nil || src == "" {
		return "", err
	}
	absSrc, _ := filepath.Abs(src)
	absDst, _ := filepath.Abs(dest)
	if absSrc != absDst {
		_ = os.Remove(dest)
		if err := copyFileSimple(src, dest, 0o644); err != nil {
			return "", err
		}
	}
	_ = os.Chmod(dest, 0o644)
	return dest, nil
}

func pickVirtioWinSource(override, dest string, fetch bool) (string, error) {
	if override != "" {
		p := ExpandPath(override)
		if !fileExists(p) {
			return "", fmt.Errorf("virtio-win ISO not found: %s", p)
		}
		return p, nil
	}
	if fileExists(dest) {
		return dest, nil
	}
	cached := filepath.Join(CacheDir(), "virtio-win.iso")
	if fileExists(cached) {
		return cached, nil
	}
	if !fetch {
		return "", nil
	}
	p, err := VirtioWinISO()
	if err != nil {
		return "", nil
	}
	return p, nil
}

func removeFiles(paths ...string) {
	for _, p := range paths {
		if p != "" {
			_ = os.Remove(p)
		}
	}
}

// CreateWindowsVM prepares disk, OVMF NVRAM, OEM ISO, virtio-win ISO, and libvirt domain.
func CreateWindowsVM(ctx context.Context, v *Virsh, spec VMSpec, name, iso, virtioWin string, fetchArtifacts bool) (VMMeta, error) {
	if _, err := ValidateName(name); err != nil {
		return VMMeta{}, err
	}
	if err := EnsureLayout(); err != nil {
		return VMMeta{}, err
	}
	isoPath, err := resolveInstallerISO(iso, spec.ISO)
	if err != nil {
		return VMMeta{}, err
	}
	spec.Name = name
	spec.OS = "windows"
	spec.DiskGB = spec.EffectiveDiskGB()
	disk, nvram, oemISO, vwISO, err := prepareWindowsMedia(spec, name, virtioWin, fetchArtifacts)
	if err != nil {
		return VMMeta{}, err
	}
	meta, err := newBaseMeta(name, spec, disk, nvram)
	if err != nil {
		removeFiles(disk, nvram, oemISO)
		return VMMeta{}, err
	}
	meta.OEMISO, meta.InstallISO, meta.VirtioWinISO = oemISO, isoPath, vwISO
	meta.InstallMode, meta.Installed = true, false
	return finalizeCreatedVM(ctx, v, meta)
}

func resolveInstallerISO(override, specISO string) (string, error) {
	isoSrc := firstNonEmpty(override, specISO)
	if isoSrc == "" {
		return "", fmt.Errorf("no installer ISO specified (use --iso <path> or `# vmfe: iso <path>`)")
	}
	isoPath, err := filepath.Abs(ExpandPath(isoSrc))
	if err != nil || !fileExists(isoPath) {
		return "", fmt.Errorf("installer ISO not found: %s", isoSrc)
	}
	return isoPath, nil
}

func prepareWindowsMedia(spec VMSpec, name, virtioWin string, fetchArtifacts bool) (disk, nvram, oemISO, vwISO string, err error) {
	disk = filepath.Join(ImagesDir(), name+".qcow2")
	_ = os.Remove(disk)
	if err = runSimple("qemu-img", "create", "-f", "qcow2", disk, fmt.Sprintf("%dG", spec.DiskGB)); err != nil {
		return "", "", "", "", err
	}
	nvram = filepath.Join(ImagesDir(), name+"-nvram.fd")
	if err = ensureNVRAM(nvram, spec, ""); err != nil {
		removeFiles(disk)
		return "", "", "", "", err
	}
	oemISO, err = BuildWindowsOEMISO(spec, name, filepath.Join(SeedsDir(), name+"-oem.iso"), fetchArtifacts, "")
	if err != nil {
		removeFiles(disk, nvram)
		return "", "", "", "", err
	}
	vwISO, err = ResolveVirtioWin(virtioWin, fetchArtifacts)
	if err != nil {
		removeFiles(disk, nvram, oemISO)
		return "", "", "", "", err
	}
	return disk, nvram, oemISO, vwISO, nil
}

// CreateLinuxVM creates a qcow2 overlay, OVMF NVRAM, cloud-init seed ISO, and libvirt domain.
func CreateLinuxVM(ctx context.Context, v *Virsh, spec VMSpec, name, baseImage string, ciOpts CloudInitOptions) (VMMeta, error) {
	if _, err := ValidateName(name); err != nil {
		return VMMeta{}, err
	}
	if err := EnsureLayout(); err != nil {
		return VMMeta{}, err
	}
	spec.Name = name
	base, err := ResolveBaseImage(spec, baseImage)
	if err != nil {
		return VMMeta{}, err
	}
	qcowBase, err := ensureQCow2Base(base)
	if err != nil {
		return VMMeta{}, err
	}
	disk, nvram, seed, err := prepareLinuxMedia(spec, name, qcowBase, ciOpts)
	if err != nil {
		return VMMeta{}, err
	}
	meta, err := newBaseMeta(name, spec, disk, nvram)
	if err != nil {
		removeFiles(disk, nvram, seed)
		return VMMeta{}, err
	}
	meta.SeedISO = seed
	return finalizeCreatedVM(ctx, v, meta)
}

func prepareLinuxMedia(spec VMSpec, name, qcowBase string, ciOpts CloudInitOptions) (disk, nvram, seed string, err error) {
	disk = filepath.Join(ImagesDir(), name+".qcow2")
	if err = CreateOverlay(disk, qcowBase); err != nil {
		return "", "", "", err
	}
	nvram = filepath.Join(ImagesDir(), name+"-nvram.fd")
	if err = ensureNVRAM(nvram, spec, ""); err != nil {
		removeFiles(disk)
		return "", "", "", err
	}
	seed, err = BuildLinuxSeed(spec, name, filepath.Join(SeedsDir(), name+"-seed.iso"), ciOpts)
	if err != nil {
		removeFiles(disk, nvram)
		return "", "", "", err
	}
	return disk, nvram, seed, nil
}

func finalizeCreatedVM(ctx context.Context, v *Virsh, meta VMMeta) (VMMeta, error) {
	if v == nil {
		v = NewVirsh()
	}
	if err := SaveVM(meta); err != nil {
		return VMMeta{}, err
	}
	if _, err := defineOrCreate(ctx, v, meta, false); err != nil {
		return VMMeta{}, err
	}
	return meta, nil
}

// BuildVM builds and provisions a Linux or Windows VM (or TemplateVM) from spec.
func BuildVM(ctx context.Context, v *Virsh, spec VMSpec, opts BuildOptions) (VMMeta, error) {
	if v == nil {
		v = NewVirsh()
	}
	name, err := ValidateName(firstNonEmpty(opts.Name, spec.Name))
	if err != nil {
		return VMMeta{}, err
	}
	spec.Name = name
	if err := prepareBuildTarget(ctx, v, name, opts.Force); err != nil {
		return VMMeta{}, err
	}
	if spec.Template != "" && opts.ISO == "" && spec.ISO == "" && spec.Image == "" && len(spec.DockerImages) == 0 {
		return CloneTemplate(ctx, v, spec.Template, name, &spec, nil)
	}
	if spec.EffectiveOS() == "windows" || opts.ISO != "" || spec.ISO != "" {
		return buildWindowsPath(ctx, v, spec, name, opts)
	}
	return buildLinuxPath(ctx, v, spec, name, opts)
}

func prepareBuildTarget(ctx context.Context, v *Virsh, name string, force bool) error {
	if !fileExists(MetaPath(name)) {
		return nil
	}
	if !force {
		return fmt.Errorf("VM %q already exists (use --force to recreate)", name)
	}
	return DeleteVM(ctx, v, name)
}

func buildWindowsPath(ctx context.Context, v *Virsh, spec VMSpec, name string, opts BuildOptions) (VMMeta, error) {
	meta, err := CreateWindowsVM(ctx, v, spec, name, opts.ISO, opts.VirtioWin, opts.FetchArtifacts)
	if err != nil {
		return VMMeta{}, err
	}
	if opts.Install {
		if _, err := StartDomain(ctx, v, &meta, false, false, 180*time.Second, false); err != nil {
			return VMMeta{}, err
		}
		_ = SaveVM(meta)
	}
	return meta, nil
}

func buildLinuxPath(ctx context.Context, v *Virsh, spec VMSpec, name string, opts BuildOptions) (VMMeta, error) {
	meta, err := CreateLinuxVM(ctx, v, spec, name, opts.BaseImage, opts.CloudInit)
	if err != nil {
		return VMMeta{}, err
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 20 * time.Minute
	}
	client, err := StartDomain(ctx, v, &meta, false, true, 4*time.Minute, false)
	if err != nil {
		return VMMeta{}, err
	}
	if err := runLinuxBuildInsideGuest(ctx, v, meta, client, spec, timeout); err != nil {
		client.Close()
		StopDomain(ctx, v, meta, true, 30*time.Second, false, false)
		return VMMeta{}, err
	}
	client.Close()
	StopDomain(ctx, v, meta, false, 90*time.Second, true, false)
	if opts.TemplateOut != "" {
		if _, err := MarkTemplate(ctx, v, name, opts.TemplateOut); err != nil {
			return VMMeta{}, err
		}
		return meta, nil
	}
	return LoadVM(name)
}

func runLinuxBuildInsideGuest(ctx context.Context, v *Virsh, meta VMMeta, client *GuestClient, spec VMSpec, timeout time.Duration) error {
	if _, err := WaitLinuxProvision(ctx, client, timeout, func() bool { return v.IsRunning(ctx, meta.Name) }); err != nil {
		return err
	}
	if err := runGuestHooks(meta, spec.GuestStart, client); err != nil {
		return err
	}
	if err := ApplyBuildSteps(meta, client, spec); err != nil {
		return err
	}
	return runHostHooks(ctx, v, meta, spec.StartupCommands)
}

// WaitInstallVM waits for Windows unattended provisioning to complete, switches off
// install_mode, stops the VM, and optionally marks it as a TemplateVM.
func WaitInstallVM(ctx context.Context, v *Virsh, name, templateOut string, timeout time.Duration) (VMMeta, error) {
	if v == nil {
		v = NewVirsh()
	}
	if timeout <= 0 {
		timeout = 30 * time.Minute
	}
	meta, err := LoadVM(name)
	if err != nil {
		return VMMeta{}, err
	}
	client, err := WaitForAgent(ctx, meta.AgentSock, timeout, func() bool { return v.IsRunning(ctx, name) })
	if err != nil {
		return VMMeta{}, err
	}
	defer client.Close()
	if meta.Spec.EffectiveOS() == "windows" {
		if err := pollWindowsProvisionStatus(ctx, client, timeout); err != nil {
			return VMMeta{}, err
		}
	}
	return finishInstalledVM(ctx, v, meta, templateOut)
}

func finishInstalledVM(ctx context.Context, v *Virsh, meta VMMeta, templateOut string) (VMMeta, error) {
	meta.InstallMode, meta.Installed = false, true
	if err := SaveVM(meta); err != nil {
		return VMMeta{}, err
	}
	StopDomain(ctx, v, meta, false, 60*time.Second, false, false)
	if templateOut != "" {
		if _, err := MarkTemplate(ctx, v, meta.Name, templateOut); err != nil {
			return VMMeta{}, err
		}
	}
	return meta, nil
}

func pollWindowsProvisionStatus(ctx context.Context, client *GuestClient, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		done, err := checkWindowsProvisionOnce(client)
		if done {
			return err
		}
		if err != nil {
			lastErr = err
		}
		if err := SleepContext(ctx, 2*time.Second); err != nil {
			return err
		}
	}
	return fmt.Errorf("windows guest provisioning did not finish within %s (%v)", timeout, lastErr)
}

func checkWindowsProvisionOnce(client *GuestClient) (bool, error) {
	raw, err := client.ReadFile(`C:\ProgramData\vmfe\provision.status`)
	if err != nil {
		return false, err
	}
	st := strings.TrimSpace(string(raw))
	if strings.HasPrefix(st, "ok") {
		return true, nil
	}
	if strings.HasPrefix(st, "failed") && !strings.HasPrefix(st, "failed:starting") {
		return true, fmt.Errorf("windows guest provisioning failed: %s", st)
	}
	return false, nil
}

// StartVM boots a persistent VM and optionally waits for vmfe-guest.
func StartVM(ctx context.Context, v *Virsh, name string, waitAgent bool, timeout time.Duration, runHooks bool) (*GuestClient, error) {
	if v == nil {
		v = NewVirsh()
	}
	meta, err := LoadVM(name)
	if err != nil {
		return nil, err
	}
	if v.IsRunning(ctx, name) {
		if waitAgent {
			return WaitForAgent(ctx, meta.AgentSock, timeout, nil)
		}
		return nil, nil
	}
	client, err := StartDomain(ctx, v, &meta, false, waitAgent && !meta.InstallMode, timeout, runHooks)
	if err != nil {
		return nil, err
	}
	_ = SaveVM(meta)
	return client, nil
}

// StopVM stops a persistent VM and updates saved metadata.
func StopVM(ctx context.Context, v *Virsh, name string, force bool, timeout time.Duration, runHooks bool) error {
	if v == nil {
		v = NewVirsh()
	}
	meta, err := LoadVM(name)
	if err != nil {
		return err
	}
	StopDomain(ctx, v, meta, force, timeout, runHooks, false)
	return SaveVM(meta)
}

func removeSWTPMState(domUUID string) {
	if domUUID == "" {
		return
	}
	for _, p := range []string{
		filepath.Join("/var/lib/libvirt/swtpm", domUUID),
		filepath.Join("/var/lib/libvirt/qemu/nvram", domUUID+"_VARS.fd"),
	} {
		if _, err := os.Stat(p); err == nil {
			_ = runSimple("sudo", "-n", "rm", "-rf", p)
		}
	}
}

// DeleteVM stops, undefines, and deletes all disks, NVRAM, ISOs, shares, KVMFR, and TPM state for a VM.
func DeleteVM(ctx context.Context, v *Virsh, name string) error {
	if v == nil {
		v = NewVirsh()
	}
	if !fileExists(MetaPath(name)) {
		return nil
	}
	meta, err := LoadVM(name)
	if err != nil {
		return err
	}
	domUUID, _ := v.DomUUID(ctx, name)
	StopDomain(ctx, v, meta, true, 30*time.Second, false, false)
	v.Undefine(ctx, name, true)
	removeFiles(meta.Disk, meta.NVRAM, meta.SeedISO, meta.OEMISO, meta.SerialLog, XMLPath(name), MetaPath(name))
	_ = os.RemoveAll(filepath.Join(SharesDir(), name))
	if meta.KVMFRName != "" {
		_ = os.Remove(filepath.Join("/dev/shm", meta.KVMFRName))
	}
	removeSWTPMState(domUUID)
	return nil
}

// StatusVM returns detailed live status (state, IP, vmfe-guest ping, SPICE port, shares, GPUs).
func StatusVM(ctx context.Context, v *Virsh, name string) (VMStatus, error) {
	if v == nil {
		v = NewVirsh()
	}
	meta, err := LoadVM(name)
	if err != nil {
		return VMStatus{}, err
	}
	state := firstNonEmpty(v.DomState(ctx, name), "absent")
	ip, spice := "", meta.SPICEPort
	var agentInfo map[string]any
	agentOK := false
	if state == "running" {
		ip = v.DomIfAddr(ctx, name)
		if p := v.SPICEPort(ctx, name); p > 0 {
			spice = p
		}
		agentInfo, agentOK = probeAgent(meta.AgentSock)
	}
	return VMStatus{
		Name:        name,
		State:       state,
		GuestOS:     firstNonEmpty(meta.Spec.OS, "linux"),
		Installed:   meta.Installed,
		InstallMode: meta.InstallMode,
		Template:    meta.Template,
		IP:          ip,
		AgentReady:  agentOK,
		Agent:       agentInfo,
		Disk:        meta.Disk,
		Shares:      meta.Shares,
		Attachments: meta.Attachments,
		SPICEPort:   spice,
		KVMFRName:   meta.KVMFRName,
		XML:         XMLPath(name),
	}, nil
}

func probeAgent(sock string) (map[string]any, bool) {
	if sock == "" || !fileExists(sock) {
		return nil, false
	}
	c := NewGuestClient(sock)
	defer c.Close()
	if err := c.Connect(2 * time.Second); err != nil {
		return nil, false
	}
	res, err := c.Ping(2 * time.Second)
	if err != nil {
		return nil, false
	}
	return res, boolFromAny(res["pong"])
}

func runHostHooks(ctx context.Context, v *Virsh, meta VMMeta, hooks []CommandHook) error {
	for _, h := range hooks {
		cmdStr := h.ShellString()
		if cmdStr == "" {
			continue
		}
		cmdStr = substituteHookVars(ctx, v, meta, cmdStr)
		args := []string{"bash", "-c", cmdStr}
		if h.IsRoot {
			args = append([]string{"sudo", "-n"}, args...)
		}
		if err := runSimpleContext(ctx, args[0], args[1:]...); err != nil {
			return fmt.Errorf("host hook failed: %w", err)
		}
	}
	return nil
}

func substituteHookVars(ctx context.Context, v *Virsh, meta VMMeta, cmdStr string) string {
	domUUID, err := v.DomUUID(ctx, meta.Name)
	if err != nil || domUUID == "" {
		domUUID = DomainUUID(meta.Name, meta.Attachments)
	}
	ip := ""
	if v.IsRunning(ctx, meta.Name) {
		ip = v.DomIfAddr(ctx, meta.Name)
	}
	port := meta.Spec.SSHPort
	if port <= 0 {
		port = 22
	}
	r := strings.NewReplacer(
		"#uuid#", domUUID,
		"#ssh#", strconv.Itoa(port),
		"#ip#", ip,
		"#name#", meta.Name,
		"#guest#", meta.Name,
	)
	return r.Replace(cmdStr)
}

func runGuestHooks(meta VMMeta, cmds []string, client *GuestClient) error {
	if client == nil {
		return nil
	}
	win := meta.Spec.EffectiveOS() == "windows"
	for _, cmd := range cmds {
		if strings.TrimSpace(cmd) == "" {
			continue
		}
		argv := guestShellArgv(win, cmd)
		res, err := client.Exec(ExecOptions{Argv: argv, TimeoutMS: 1800000})
		if err != nil {
			return fmt.Errorf("guest hook %q: %w", cmd, err)
		}
		if res.ExitCode != 0 {
			return fmt.Errorf("guest hook failed (%d): %s\n%s%s", res.ExitCode, cmd, res.Stdout, res.Stderr)
		}
	}
	return nil
}

func guestShellArgv(win bool, cmd string) []string {
	if win {
		return []string{"powershell", "-NoProfile", "-Command", cmd}
	}
	return []string{"/bin/sh", "-c", cmd}
}

// ApplyBuildSteps executes guest_install hooks, COPY/ADD, RUN, docker_images, and guest_run hooks.
func ApplyBuildSteps(meta VMMeta, client *GuestClient, spec VMSpec) error {
	if err := runGuestHooks(meta, spec.GuestInstall, client); err != nil {
		return err
	}
	if err := applyCopySteps(client, spec); err != nil {
		return err
	}
	if err := applyRunSteps(client, spec); err != nil {
		return err
	}
	if len(spec.DockerImages) > 0 && spec.EffectiveOS() == "linux" {
		for _, img := range spec.DockerImages {
			if err := EnsureImageInGuest(client, meta, img); err != nil {
				return err
			}
		}
	}
	return runGuestHooks(meta, spec.GuestRun, client)
}

func applyCopySteps(client *GuestClient, spec VMSpec) error {
	baseDir := "."
	if spec.SourcePath != "" {
		baseDir = filepath.Dir(spec.SourcePath)
	}
	win := spec.EffectiveOS() == "windows"
	for _, step := range spec.CopySteps {
		toks := parseCopyTokens(step.Args)
		if len(toks) < 2 {
			return fmt.Errorf("invalid %s: %s", step.Instruction, step.Args)
		}
		dest := toks[len(toks)-1]
		for _, s := range toks[:len(toks)-1] {
			if err := copyStepSource(client, baseDir, s, dest, win); err != nil {
				return err
			}
		}
	}
	return nil
}

func parseCopyTokens(raw string) []string {
	a := strings.TrimSpace(raw)
	var toks []string
	if strings.HasPrefix(a, "[") {
		_ = json.Unmarshal([]byte(a), &toks)
	} else {
		toks = splitShellWords(a)
	}
	var out []string
	for _, t := range toks {
		if !strings.HasPrefix(t, "--") {
			out = append(out, t)
		}
	}
	return out
}

func copyStepSource(client *GuestClient, baseDir, srcRef, dest string, win bool) error {
	if strings.HasPrefix(srcRef, "http://") || strings.HasPrefix(srcRef, "https://") {
		tmp, err := os.CreateTemp("", "vmfe-add-*")
		if err != nil {
			return err
		}
		tmpName := tmp.Name()
		_ = tmp.Close()
		defer func() { _ = os.Remove(tmpName) }()
		if _, err := DownloadFile(srcRef, tmpName, ""); err != nil {
			return err
		}
		return copyOneToGuest(client, tmpName, dest, win)
	}
	full := srcRef
	if !filepath.IsAbs(full) {
		full = filepath.Join(baseDir, full)
	}
	return copyOneToGuest(client, full, dest, win)
}

func copyOneToGuest(client *GuestClient, srcPath, dest string, win bool) error {
	info, err := os.Stat(srcPath)
	if err != nil {
		return fmt.Errorf("COPY source does not exist: %s", srcPath)
	}
	if !info.IsDir() {
		target := dest
		if strings.HasSuffix(dest, "/") || strings.HasSuffix(dest, `\`) {
			target = dest + filepath.Base(srcPath)
		}
		data, err := os.ReadFile(srcPath)
		if err != nil {
			return err
		}
		mode := 0o644
		if info.Mode()&0o111 != 0 {
			mode = 0o755
		}
		return client.WriteFile(target, data, mode)
	}
	return copyDirToGuest(client, srcPath, dest, win)
}

func copyDirToGuest(client *GuestClient, srcDir, dest string, win bool) error {
	archive, err := tarGzDirectory(srcDir)
	if err != nil {
		return err
	}
	id := uuid.NewString()[:8]
	if win {
		gtmp := fmt.Sprintf("C:/Windows/Temp/vmfe-copy-%s.tar.gz", id)
		if err := client.WriteFile(gtmp, archive, 0); err != nil {
			return err
		}
		qDest := PowerShellQuote(dest)
		qTmp := PowerShellQuote(gtmp)
		cmd := fmt.Sprintf("New-Item -ItemType Directory -Force -Path %s | Out-Null; tar.exe -xzf %s -C %s; Remove-Item -Force -ErrorAction SilentlyContinue %s", qDest, qTmp, qDest, qTmp)
		res, err := client.Exec(ExecOptions{Argv: []string{"powershell", "-NoProfile", "-Command", cmd}})
		if err != nil || res.ExitCode != 0 {
			return fmt.Errorf("COPY directory failed: %v %s", err, res.Stderr)
		}
		return nil
	}
	gtmp := fmt.Sprintf("/tmp/vmfe-copy-%s.tar.gz", id)
	if err := client.WriteFile(gtmp, archive, 0o644); err != nil {
		return err
	}
	cmd := fmt.Sprintf("mkdir -p %s && tar -xzf %s -C %s && rm -f %s", ShellQuote(dest), gtmp, ShellQuote(dest), gtmp)
	res, err := client.Exec(ExecOptions{Argv: []string{"/bin/sh", "-c", cmd}})
	if err != nil || res.ExitCode != 0 {
		return fmt.Errorf("COPY directory failed: %v %s", err, res.Stderr)
	}
	return nil
}

func tarGzDirectory(srcDir string) ([]byte, error) {
	tmp, err := os.CreateTemp("", "vmfe-copy-*.tar.gz")
	if err != nil {
		return nil, err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	gz := gzip.NewWriter(tmp)
	tw := tar.NewWriter(gz)
	walkErr := filepath.WalkDir(srcDir, func(p string, d fs.DirEntry, err error) error {
		return writeTarEntry(tw, srcDir, p, d, err)
	})
	closeErr := tw.Close()
	gzErr := gz.Close()
	fileErr := tmp.Close()
	if walkErr != nil {
		return nil, walkErr
	}
	if closeErr != nil || gzErr != nil || fileErr != nil {
		return nil, fmt.Errorf("archive directory %s failed", srcDir)
	}
	return os.ReadFile(tmpName)
}

func writeTarEntry(tw *tar.Writer, root, p string, d fs.DirEntry, walkErr error) error {
	if walkErr != nil {
		return walkErr
	}
	rel, err := filepath.Rel(root, p)
	if err != nil || rel == "." {
		return err
	}
	info, err := d.Info()
	if err != nil {
		return err
	}
	hdr, err := tar.FileInfoHeader(info, "")
	if err != nil {
		return err
	}
	hdr.Name = filepath.ToSlash(rel)
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	if info.IsDir() || !info.Mode().IsRegular() {
		return nil
	}
	f, err := os.Open(p)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	_, err = io.Copy(tw, f)
	return err
}

func applyRunSteps(client *GuestClient, spec VMSpec) error {
	win := spec.EffectiveOS() == "windows"
	for _, step := range spec.RunSteps {
		res, err := client.Exec(ExecOptions{
			Argv:      guestShellArgv(win, step.Command),
			Env:       step.Env,
			Cwd:       step.Workdir,
			TimeoutMS: 3600000,
		})
		if err != nil {
			return fmt.Errorf("RUN %q: %w", step.Command, err)
		}
		if res.ExitCode != 0 {
			return fmt.Errorf("RUN failed (exit %d): %s\n%s%s", res.ExitCode, step.Command, res.Stdout, res.Stderr)
		}
	}
	return nil
}
