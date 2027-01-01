// SPDX-License-Identifier: Apache-2.0

package libvirt

import (
	"encoding/xml"
	"fmt"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"

	"github.com/google/uuid"
)

var bdfRE = regexp.MustCompile(`^(?:([0-9a-fA-F]{4}):)?([0-9a-fA-F]{2}):([0-9a-fA-F]{2})\.([0-7])$`)

// ShareMount represents a resolved host-to-guest virtio-fs mount entry.
type ShareMount struct {
	Tag       string `json:"tag" yaml:"tag"`
	HostDir   string `json:"host_dir" yaml:"host_dir"`
	GuestPath string `json:"guest_path" yaml:"guest_path"`
	ReadOnly  bool   `json:"readonly,omitempty" yaml:"readonly,omitempty"`
}

// DomainOptions configures libvirt QEMU domain XML generation.
type DomainOptions struct {
	DiskPath     string
	AgentSock    string
	QGASock      string
	InstallISO   string
	SeedISO      string
	OEMISO       string
	VirtioWinISO string
	ShareMounts  []ShareMount
	MACs         []string
	Attachments  []Attachment
	NVRAMPath    string
	KVMFRName    string
	SPICEPort    int
	SerialLog    string
	Arch         string
	VideoNone    bool
}

func parseBDFParts(bdf string) (int, int, int, int, error) {
	m := bdfRE.FindStringSubmatch(strings.TrimSpace(bdf))
	if m == nil {
		return 0, 0, 0, 0, fmt.Errorf("invalid PCI address: %s", bdf)
	}
	domHex := firstNonEmpty(m[1], "0000")
	d, _ := strconv.ParseInt(domHex, 16, 32)
	b, _ := strconv.ParseInt(m[2], 16, 32)
	s, _ := strconv.ParseInt(m[3], 16, 32)
	f, _ := strconv.ParseInt(m[4], 16, 32)
	return int(d), int(b), int(s), int(f), nil
}

// DomainUUID derives the domain UUID (matching the first mdev UUID when mediated devices are attached).
func DomainUUID(name string, attachments []Attachment) string {
	for _, a := range attachments {
		if a.Kind == "mdev" && a.UUID != "" {
			return a.UUID
		}
	}
	return uuid.NewSHA1(uuid.NameSpaceDNS, []byte("vmfe.vm."+name)).String()
}

// MACFor derives a deterministic locally administered QEMU MAC address.
func MACFor(name string, index int) string {
	raw := uuid.NewSHA1(uuid.NameSpaceDNS, []byte(fmt.Sprintf("vmfe.mac.%s.%d", name, index)))
	return fmt.Sprintf("52:54:00:%02x:%02x:%02x", raw[3], raw[4], raw[5])
}

func xmlEsc(s string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

func xmlAttr(s string) string {
	return `"` + xmlEsc(s) + `"`
}

// ResolveQEMUEmulator locates the host QEMU binary across Debian/Ubuntu and RHEL/Fedora distros.
func ResolveQEMUEmulator(archName string) string {
	candidates := []string{
		"/usr/bin/qemu-system-" + archName,
		"/usr/libexec/qemu-kvm",
		"/usr/bin/qemu-kvm",
	}
	for _, p := range candidates {
		if fileExists(p) {
			return p
		}
	}
	if p, err := exec.LookPath("qemu-system-" + archName); err == nil {
		return p
	}
	return "/usr/bin/qemu-system-" + archName
}

// BuildDomainXML generates standard libvirt QEMU domain XML with OVMF, TPM 2.0,
// Hyper-V enlightenments, virtio-fs, virtio-serial, SPICE/Looking Glass, and GPU attachments.
func BuildDomainXML(spec VMSpec, name string, opts DomainOptions) (string, error) {
	gos := spec.EffectiveOS()
	archName, machine := resolveArchMachine(opts.Arch)
	display := effectiveDisplay(spec.Display, gos)
	uefi := spec.Firmware == "uefi" || spec.Firmware == "uefi-secure"
	tpm := spec.TPM && spec.Firmware != "bios" && spec.Firmware != "seabios"

	var b strings.Builder
	writeDomainHeader(&b, spec, name, gos, opts.Attachments)
	if err := writeDomainOSAndCPU(&b, spec, gos, archName, machine, uefi, opts.NVRAMPath); err != nil {
		return "", err
	}
	if err := writeDomainDevices(&b, spec, name, gos, archName, display, tpm, opts); err != nil {
		return "", err
	}
	b.WriteString("</domain>\n")
	return b.String(), nil
}

func resolveArchMachine(arch string) (string, string) {
	if arch == "" {
		arch = runtime.GOARCH
	}
	if arch == "aarch64" || arch == "arm64" {
		return "aarch64", "virt"
	}
	return "x86_64", "q35"
}

func effectiveDisplay(display, _ string) string {
	if display == "" {
		return "spice"
	}
	return display
}

func hasMdevAttachment(atts []Attachment) bool {
	for _, a := range atts {
		if a.Kind == "mdev" {
			return true
		}
	}
	return false
}

func writeDomainHeader(b *strings.Builder, spec VMSpec, name, gos string, atts []Attachment) {
	alloc := ""
	if hasMdevAttachment(atts) {
		alloc = "<allocation mode='immediate'/>"
	}
	fmt.Fprintf(b, "<domain type='kvm' xmlns:qemu='http://libvirt.org/schemas/domain/qemu/1.0'>\n")
	fmt.Fprintf(b, "  <name>%s</name>\n", xmlEsc(name))
	fmt.Fprintf(b, "  <uuid>%s</uuid>\n", DomainUUID(name, atts))
	fmt.Fprintf(b, "  <metadata><vmfe:vm xmlns:vmfe='https://open-iov.org/ns/vmfe/1.0'>\n")
	fmt.Fprintf(b, "    <vmfe:managed-by>vmfe</vmfe:managed-by><vmfe:guest-os>%s</vmfe:guest-os>\n", gos)
	fmt.Fprintf(b, "  </vmfe:vm></metadata>\n")
	fmt.Fprintf(b, "  <memory unit='MiB'>%d</memory>\n", spec.MemoryMB)
	fmt.Fprintf(b, "  <currentMemory unit='MiB'>%d</currentMemory>\n", spec.MemoryMB)
	fmt.Fprintf(b, "  <memoryBacking><source type='memfd'/><access mode='shared'/>%s</memoryBacking>\n", alloc)
	fmt.Fprintf(b, "  <vcpu placement='static'>%d</vcpu>\n", spec.VCPUs())
}

func writeDomainOSAndCPU(b *strings.Builder, spec VMSpec, gos, archName, machine string, uefi bool, nvramPath string) error {
	fmt.Fprintf(b, "  <os>\n    <type arch='%s' machine='%s'>hvm</type>\n", archName, machine)
	if uefi {
		code, tpl, err := OVMFPaths(spec.Firmware == "uefi-secure", archName)
		if err != nil {
			return err
		}
		nv := firstNonEmpty(nvramPath, tpl)
		fmt.Fprintf(b, "    <loader readonly='yes' type='pflash'>%s</loader>\n", xmlEsc(code))
		fmt.Fprintf(b, "    <nvram template=%s>%s</nvram>\n", xmlAttr(tpl), xmlEsc(nv))
	}
	smm := ""
	if uefi {
		smm = "<smm state='on'/>"
	}
	fmt.Fprintf(b, "  </os>\n  <features><acpi/><apic/>%s<hyperv mode='custom'>\n", smm)
	for _, tag := range []string{"relaxed", "vapic", "vpindex", "runtime", "synic", "stimer", "reset", "frequencies"} {
		fmt.Fprintf(b, "    <%s state='on'/>\n", tag)
	}
	fmt.Fprintf(b, "    <spinlocks state='on' retries='8191'/><vendor_id state='on' value='nv43fix'/>\n")
	fmt.Fprintf(b, "  </hyperv><kvm><hidden state='on'/><hint-dedicated state='on'/></kvm><vmport state='off'/></features>\n")
	fmt.Fprintf(b, "  <cpu mode='host-passthrough' check='none' migratable='off'>\n")
	fmt.Fprintf(b, "    <topology sockets='%d' dies='1' cores='%d' threads='%d'/>\n", spec.Sockets, spec.Cores, spec.Threads)
	fmt.Fprintf(b, "    <feature policy='optional' name='topoext'/><feature policy='optional' name='invtsc'/></cpu>\n")
	offset := "utc"
	if gos == "windows" {
		offset = "localtime"
	}
	fmt.Fprintf(b, "  <clock offset='%s'>\n", offset)
	fmt.Fprintf(b, "    <timer name='rtc' tickpolicy='catchup'/><timer name='pit' tickpolicy='delay'/>\n")
	fmt.Fprintf(b, "    <timer name='hpet' present='no'/><timer name='hypervclock' present='yes'/></clock>\n")
	fmt.Fprintf(b, "  <on_poweroff>destroy</on_poweroff><on_reboot>restart</on_reboot><on_crash>destroy</on_crash>\n")
	fmt.Fprintf(b, "  <pm><suspend-to-mem enabled='no'/><suspend-to-disk enabled='no'/></pm>\n")
	return nil
}

func writeDomainDevices(b *strings.Builder, spec VMSpec, name, gos, archName, display string, tpm bool, opts DomainOptions) error {
	fmt.Fprintf(b, "  <devices>\n    <emulator>%s</emulator>\n", xmlEsc(ResolveQEMUEmulator(archName)))
	writeControllers(b, len(opts.Attachments))
	writeDisksAndCDROMs(b, spec, gos, opts)
	writeNetworkAndChannels(b, spec, name, display, opts)
	writeShares(b, opts.ShareMounts)
	if err := writeHostdevs(b, opts.Attachments, spec.USB); err != nil {
		return err
	}
	if archName == "aarch64" && hasMdevAttachment(opts.Attachments) {
		// Required by open-iov-rs on DGX Spark GB10 (0FB unified-sysmem SMMUv3 pinning).
		b.WriteString("    <iommu model='virtio'/>\n")
	}
	writeGraphicsAndMisc(b, spec, name, gos, display, tpm, opts)
	b.WriteString("  </devices>\n")
	return nil
}

func writeControllers(b *strings.Builder, attCount int) {
	b.WriteString("    <controller type='pci' index='0' model='pcie-root'/>\n")
	// Always keep at least one pcie-root-port ready so 0-GPU VMs can hotplug open-iov-rs mdevs live.
	portCount := max(1, attCount)
	for i := range portCount {
		fmt.Fprintf(b, "    <controller type='pci' index='%d' model='pcie-root-port'><model name='pcie-root-port'/>"+
			"<target chassis='%d' port='0x%x'/><address type='pci' domain='0x0000' bus='0x00' slot='0x%02x' function='0x0'/></controller>\n",
			i+1, i+1, 0x10+i, i+1)
	}
	b.WriteString("    <controller type='sata' index='0'/>\n")
	b.WriteString("    <controller type='usb' index='0' model='qemu-xhci' ports='15'/>\n")
	b.WriteString("    <controller type='virtio-serial' index='0'/>\n")
	b.WriteString("    <controller type='scsi' index='0' model='virtio-scsi'/>\n")
}

func writeDisksAndCDROMs(b *strings.Builder, spec VMSpec, gos string, opts DomainOptions) {
	bus := resolveDiskBus(spec.DiskBus, gos)
	devPrefix, cd0 := "vd", 0
	if bus == "sata" || bus == "scsi" {
		devPrefix, cd0 = "sd", 1
	}
	diskOrder := 1
	if opts.InstallISO != "" {
		diskOrder = 2
	}
	fmt.Fprintf(b, "    <disk type='file' device='disk'>\n")
	fmt.Fprintf(b, "      <driver name='qemu' type='qcow2' cache='none' io='threads' discard='unmap'/>\n")
	fmt.Fprintf(b, "      <source file=%s/><target dev='%sa' bus='%s'/>\n", xmlAttr(opts.DiskPath), devPrefix, bus)
	fmt.Fprintf(b, "      <boot order='%d'/></disk>\n", diskOrder)

	isos := nonEmptyStrings(opts.InstallISO, opts.SeedISO, opts.OEMISO, opts.VirtioWinISO)
	for i, iso := range isos {
		bootTag := ""
		if opts.InstallISO != "" && iso == opts.InstallISO {
			bootTag = "<boot order='1'/>"
		}
		letter := byte('a' + cd0 + i)
		fmt.Fprintf(b, "    <disk type='file' device='cdrom'><driver name='qemu' type='raw'/>"+
			"<source file=%s/><target dev='sd%c' bus='sata'/>%s<readonly/></disk>\n", xmlAttr(iso), letter, bootTag)
	}
}

func resolveDiskBus(bus, gos string) string {
	if bus != "" && bus != "auto" {
		return bus
	}
	if gos == "windows" {
		return "sata"
	}
	return "virtio"
}

func nonEmptyStrings(vals ...string) []string {
	var out []string
	for _, v := range vals {
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

func writeNetworkAndChannels(b *strings.Builder, spec VMSpec, name, display string, opts DomainOptions) {
	if !spec.Airgapped {
		macs := opts.MACs
		if len(macs) == 0 {
			n := max(1, len(spec.NICs))
			for i := range n {
				macs = append(macs, MACFor(name, i))
			}
		}
		for _, mac := range macs {
			fmt.Fprintf(b, "    <interface type='network'><source network='default'/><mac address=%s/><model type='virtio'/></interface>\n", xmlAttr(mac))
		}
	}
	fmt.Fprintf(b, "    <channel type='unix'><source mode='bind' path=%s/><target type='virtio' name='org.vmfe.guest'/></channel>\n", xmlAttr(opts.AgentSock))
	if opts.QGASock != "" {
		fmt.Fprintf(b, "    <channel type='unix'><source mode='bind' path=%s/><target type='virtio' name='org.qemu.guest_agent.0'/></channel>\n", xmlAttr(opts.QGASock))
	}
	if display == "spice" || display == "looking-glass" {
		b.WriteString("    <channel type='spicevmc'><target type='virtio' name='com.redhat.spice.0'/></channel>\n")
		b.WriteString("    <redirdev bus='usb' type='spicevmc'/>\n")
		b.WriteString("    <sound model='ich9'><audio id='1'/></sound>\n")
		b.WriteString("    <audio id='1' type='spice'/>\n")
	}
}

func writeShares(b *strings.Builder, shares []ShareMount) {
	for _, sh := range shares {
		roTag := ""
		if sh.ReadOnly {
			roTag = "<readonly/>"
		}
		fmt.Fprintf(b, "    <filesystem type='mount' accessmode='passthrough'><driver type='virtiofs'/>"+
			"<source dir=%s/><target dir=%s/>%s</filesystem>\n", xmlAttr(sh.HostDir), xmlAttr(sh.Tag), roTag)
	}
}

func writeHostdevs(b *strings.Builder, atts []Attachment, usb []USBDevice) error {
	for i, a := range atts {
		bh := fmt.Sprintf("0x%02x", i+1)
		switch a.Kind {
		case "mdev":
			fmt.Fprintf(b, "    <hostdev mode='subsystem' type='mdev' model='vfio-pci' display='off'>"+
				"<source><address uuid=%s/></source>"+
				"<address type='pci' domain='0x0000' bus='%s' slot='0x00' function='0x0'/></hostdev>\n", xmlAttr(a.UUID), bh)
		case "pci", "passthrough":
			d, bus, slot, fn, err := parseBDFParts(a.BDF)
			if err != nil {
				return err
			}
			fmt.Fprintf(b, "    <hostdev mode='subsystem' type='pci' managed='yes'><source>"+
				"<address domain='0x%04x' bus='0x%02x' slot='0x%02x' function='0x%x'/></source>"+
				"<address type='pci' domain='0x0000' bus='%s' slot='0x00' function='0x0'/></hostdev>\n", d, bus, slot, fn, bh)
		}
	}
	for _, u := range usb {
		fmt.Fprintf(b, "    <hostdev mode='subsystem' type='usb' managed='yes'><source>"+
			"<vendor id=%s/><product id=%s/></source></hostdev>\n",
			xmlAttr(fmt.Sprintf("0x%04x", u.Vendor)), xmlAttr(fmt.Sprintf("0x%04x", u.Product)))
	}
	return nil
}

func writeGraphicsAndMisc(b *strings.Builder, spec VMSpec, name, gos, display string, tpm bool, opts DomainOptions) {
	writeGraphicsElement(b, display, opts.SPICEPort)
	vmode := spec.Video
	if opts.VideoNone {
		vmode = "none"
	}
	fmt.Fprintf(b, "    <video>%s</video>\n", videoModelXML(vmode, gos, display))
	if display == "looking-glass" {
		// Looking Glass SPICE input sends relative deltas in server mode; usb-tablet steals
		// QEMU's active mouse slot and drops relative motion.
		b.WriteString("    <input type='mouse' bus='ps2'/><input type='keyboard' bus='ps2'/>\n")
	} else {
		b.WriteString("    <input type='tablet' bus='usb'/><input type='mouse' bus='ps2'/><input type='keyboard' bus='ps2'/>\n")
	}
	if display == "looking-glass" {
		kvmfr := resolveKVMFRName(name, opts.KVMFRName)
		fmt.Fprintf(b, "    <shmem name=%s><model type='ivshmem-plain'/><size unit='MiB'>128</size></shmem>\n", xmlAttr(kvmfr))
	}
	writeMiscDevices(b, len(opts.Attachments) > 0 || display == "looking-glass", tpm, opts.SerialLog)
}

func writeGraphicsElement(b *strings.Builder, display string, spicePort int) {
	switch display {
	case "spice", "looking-glass":
		port, auto := -1, "yes"
		if spicePort > 0 {
			port, auto = spicePort, "no"
		}
		fmt.Fprintf(b, "    <graphics type='spice' port='%d' autoport='%s' listen='127.0.0.1'><listen type='address' address='127.0.0.1'/></graphics>\n", port, auto)
	case "vnc":
		b.WriteString("    <graphics type='vnc' port='-1' autoport='yes' listen='127.0.0.1'><listen type='address' address='127.0.0.1'/></graphics>\n")
	}
}

func resolveKVMFRName(name, override string) string {
	if override != "" {
		return override
	}
	clean := sanitizeRE.ReplaceAllString(name, "-")
	if len(clean) > 40 {
		clean = clean[:40]
	}
	return "vmfe-kvmfr-" + clean
}

func writeMiscDevices(b *strings.Builder, disableBalloon, tpm bool, serialLog string) {
	balloon := "<memballoon model='virtio'/>"
	if disableBalloon {
		balloon = "<memballoon model='none'/>"
	}
	fmt.Fprintf(b, "    <rng model='virtio'><backend model='random'>/dev/urandom</backend></rng>%s\n", balloon)
	if tpm {
		b.WriteString("    <tpm model='tpm-crb'><backend type='emulator' version='2.0'/></tpm>\n")
	}
	logTag := ""
	if serialLog != "" {
		logTag = fmt.Sprintf("<log file=%s append='off'/>", xmlAttr(serialLog))
	}
	fmt.Fprintf(b, "    <serial type='pty'>%s<target port='0'/></serial>\n", logTag)
	b.WriteString("    <console type='pty'><target type='serial' port='0'/></console>\n")
}

func videoModelXML(video, gos, display string) string {
	vmode := video
	if display == "none" || vmode == "none" {
		vmode = "none"
	} else if gos == "windows" {
		vmode = "vga"
	} else if vmode == "" || vmode == "auto" {
		vmode = "virtio"
	}
	switch vmode {
	case "none":
		return "<model type='none'/>"
	case "vga":
		return "<model type='vga' vram='16384' heads='1' primary='yes'/>"
	case "qxl":
		return "<model type='qxl' ram='65536' vram='65536' vgamem='16384' heads='1'/>"
	default:
		return "<model type='virtio' heads='1' primary='yes'/>"
	}
}
