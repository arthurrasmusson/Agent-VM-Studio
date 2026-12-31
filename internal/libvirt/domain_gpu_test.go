// SPDX-License-Identifier: Apache-2.0

package libvirt

import (
	"strings"
	"testing"
)

func TestBuildDomainXMLLinuxAndWindowsLookingGlass(t *testing.T) {
	spec := DefaultVMSpec()
	spec.Name = "linux-test"
	spec.Display = "spice"
	xmlText, err := BuildDomainXML(spec, "linux-test", DomainOptions{
		DiskPath:    "/var/lib/libvirt/images/vmfe/images/linux-test.qcow2",
		AgentSock:   "/run/vmfe/linux-test.agent.sock",
		QGASock:     "/run/vmfe/linux-test.qga.sock",
		NVRAMPath:   "/var/lib/libvirt/images/vmfe/images/linux-test-nvram.fd",
		ShareMounts: []ShareMount{{Tag: "vmfe", HostDir: "/tmp/share", GuestPath: "/mnt/vmfe"}},
	})
	if err != nil {
		t.Fatalf("BuildDomainXML linux: %v", err)
	}
	for _, want := range []string{
		"<vmfe:managed-by>vmfe</vmfe:managed-by>",
		"<smm state='on'/>",
		"<hyperv mode='custom'>",
		"<hidden state='on'/>",
		"<redirdev bus='usb' type='spicevmc'/>",
		"<sound model='ich9'><audio id='1'/></sound>",
		"<audio id='1' type='spice'/>",
		"<memballoon model='virtio'/>",
		"<tpm model='tpm-crb'>",
		"<driver type='virtiofs'/>",
		"org.vmfe.guest",
	} {
		if !strings.Contains(xmlText, want) {
			t.Fatalf("linux XML missing %q", want)
		}
	}
	if strings.Contains(xmlText, "<shmem") {
		t.Fatal("linux SPICE XML should not contain shmem")
	}
}

func TestBuildDomainXMLWindowsMdevAndLookingGlass(t *testing.T) {
	spec := DefaultVMSpec()
	spec.OS = "windows"
	spec.Display = "looking-glass"
	spec.USB = []USBDevice{{Vendor: 0x046d, Product: 0x181c}}
	mdevUUID := "11111111-2222-3333-4444-555555555555"
	xmlText, err := BuildDomainXML(spec, "win-gpu", DomainOptions{
		DiskPath:  "/tmp/win.qcow2",
		AgentSock: "/run/vmfe/win.sock",
		Attachments: []Attachment{{
			Kind: "mdev", BDF: "0000:01:00.0", Type: "nvidia-vgpu-turing-4g", UUID: mdevUUID,
		}},
		KVMFRName: "vmfe-kvmfr-win-gpu",
	})
	if err != nil {
		t.Fatalf("BuildDomainXML windows: %v", err)
	}
	for _, want := range []string{
		"<uuid>" + mdevUUID + "</uuid>",
		"<allocation mode='immediate'/>",
		"type='mdev' model='vfio-pci' display='off'",
		"model='pcie-root-port'",
		`name="vmfe-kvmfr-win-gpu"`,
		"<memballoon model='none'/>",
		"<model type='vga'",
		`<product id="0x181c"/>`,
	} {
		if !strings.Contains(xmlText, want) {
			t.Fatalf("windows XML missing %q", want)
		}
	}
}

func TestBuildDomainXMLVendorNeutralPCIPassthrough(t *testing.T) {
	spec := DefaultVMSpec()
	spec.Display = "spice"
	xmlText, err := BuildDomainXML(spec, "amd-vfio", DomainOptions{
		DiskPath:    "/tmp/amd.qcow2",
		AgentSock:   "/run/vmfe/amd.sock",
		Attachments: []Attachment{{Kind: "pci", BDF: "0000:03:00.0"}},
	})
	if err != nil {
		t.Fatalf("BuildDomainXML pci passthrough: %v", err)
	}
	for _, want := range []string{
		"type='pci' managed='yes'",
		"domain='0x0000' bus='0x03' slot='0x00' function='0x0'",
		"<memballoon model='none'/>",
	} {
		if !strings.Contains(xmlText, want) {
			t.Fatalf("passthrough XML missing %q", want)
		}
	}
}

func TestBuildDomainXMLBIOSTPMOffAndVNC(t *testing.T) {
	spec := DefaultVMSpec()
	spec.Firmware = "bios"
	spec.TPM = false
	spec.Display = "vnc"
	xmlText, err := BuildDomainXML(spec, "bios1", DomainOptions{
		DiskPath:  "/tmp/bios.qcow2",
		AgentSock: "/run/vmfe/bios.sock",
	})
	if err != nil {
		t.Fatalf("BuildDomainXML bios: %v", err)
	}
	if strings.Contains(xmlText, "<loader") || strings.Contains(xmlText, "<tpm ") {
		t.Fatal("BIOS XML should not contain OVMF loader or TPM")
	}
	if !strings.Contains(xmlText, "<graphics type='vnc'") {
		t.Fatal("expected VNC graphics element")
	}
}

func TestGPUSelectionVendorNamesAndModuleParams(t *testing.T) {
	assertEqual(t, vendorDisplayName("0x10de"), "NVIDIA")
	assertEqual(t, vendorDisplayName("0x1002"), "AMD")
	assertEqual(t, vendorDisplayName("0x8086"), "Intel")

	types := []MdevType{
		{Parent: "0000:01:00.0", TypeName: "pci-nvidia-vgpu-turing-1g", Available: 4, VRAMMB: 1024},
		{Parent: "0000:01:00.0", TypeName: "pci-nvidia-vgpu-turing-2g", Available: 2, VRAMMB: 2048},
		{Parent: "0000:01:00.0", TypeName: "pci-nvidia-vgpu-turing-4g", Available: 1, VRAMMB: 4096},
	}
	winChoice := ChooseMdevType(types, "auto", "windows")
	if winChoice == nil || winChoice.Profile() != "4g" {
		t.Fatalf("expected 4g for windows, got %+v", winChoice)
	}
	linChoice := ChooseMdevType(types, "auto", "linux")
	if linChoice == nil || linChoice.Profile() != "2g" {
		t.Fatalf("expected 2g for linux, got %+v", linChoice)
	}
	// Ensure GB10 / non-x86 mdev types are also selectable.
	gb10 := []MdevType{{Parent: "0000:00:00.0", TypeName: "nvidia-vgpu-gb10-16g", Available: 2, VRAMMB: 16384}}
	if got := ChooseMdevType(gb10, "auto", "linux"); got == nil || got.TypeName != "nvidia-vgpu-gb10-16g" {
		t.Fatalf("expected GB10 mdev to be selectable, got %+v", got)
	}

	assertEqual(t, DetectGPUArch(&GPUInfo{Device: "0x1e81"}), "tu102")
	assertEqual(t, DetectGPUArch(&GPUInfo{Device: "0x2204"}), "ga102")
	assertEqual(t, DetectGPUArch(&GPUInfo{Device: "0x2684"}), "ad102")
	assertEqual(t, DetectGPUArch(&GPUInfo{Device: "0x2b85"}), "gb202")

	pNone := VGSPModuleParams("none", "0000:01:00.0", 2048, nil)
	if !strings.Contains(pNone, "vgsp_host_video=0") || !strings.Contains(pNone, "gsp_phys_bdf=0000:01:00.0") {
		t.Fatalf("unexpected params for none: %s", pNone)
	}
	pNV := VGSPModuleParams("nvidia", "0000:01:00.0", 2048, nil)
	if !strings.Contains(pNV, "vgsp_host_video=1") || !strings.Contains(pNV, "vgsp_host_disp_passthrough=1") {
		t.Fatalf("unexpected params for nvidia: %s", pNV)
	}
}
