// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/NVIDIA/NOCA/internal/libvirt"
	"github.com/NVIDIA/NOCA/internal/vm"
)

func TestRenderVMListIncludesLibvirtGroup(t *testing.T) {
	var buf bytes.Buffer
	records := []vm.Record{
		{ID: "mp1", Kind: vm.KindMultipass, DisplayName: "mp1", Address: "10.0.0.2", Username: "ubuntu", Status: vm.StatusReady},
		{ID: "lv1", Kind: vm.KindLibvirt, DisplayName: "lv1", Address: "192.168.122.10", Username: "vmfe", Status: vm.StatusReady},
	}
	if err := renderVMList(&buf, records, map[string]string{"lv1": "sb-gpu"}); err != nil {
		t.Fatalf("renderVMList: %v", err)
	}
	out := buf.String()
	for _, want := range []string{"Multipass", "Libvirt", "lv1", "sb-gpu"} {
		if !strings.Contains(out, want) {
			t.Fatalf("renderVMList missing %q:\n%s", want, out)
		}
	}
}

func TestVMFEExportDockerfileAndHostSetupDryRun(t *testing.T) {
	root := libvirt.AssetsRoot()
	vf := filepath.Join(root, "examples", "vmfe", "VMfile.almalinux")
	var out bytes.Buffer
	rootCmd := NewVMFERootCommand()
	rootCmd.SetOut(&out)
	rootCmd.SetArgs([]string{"export-dockerfile", vf})
	if err := rootCmd.Execute(); err != nil {
		t.Fatalf("vmfe export-dockerfile: %v", err)
	}
	if !strings.Contains(out.String(), "FROM ") || strings.Contains(out.String(), "# vmfe:") {
		t.Fatalf("unexpected exported Dockerfile:\n%s", out.String())
	}

	// Default host-setup is unopinionated (does NOT install vgsp unless --with-vgsp is requested).
	out.Reset()
	rootCmd = NewVMFERootCommand()
	rootCmd.SetOut(&out)
	rootCmd.SetArgs([]string{"host-setup", "--dry-run"})
	if err := rootCmd.Execute(); err != nil {
		t.Fatalf("vmfe host-setup --dry-run: %v", err)
	}
	if !strings.Contains(out.String(), "DRY RUN") || !strings.Contains(out.String(), "not requested") {
		t.Fatalf("expected unopinionated default host-setup without vgsp:\n%s", out.String())
	}

	// Opt-in --with-vgsp prints vgsp-dkms and host driver setup.
	out.Reset()
	rootCmd = NewVMFERootCommand()
	rootCmd.SetOut(&out)
	rootCmd.SetArgs([]string{"host-setup", "--dry-run", "--with-vgsp", "--host-driver", "nvdriver"})
	if err := rootCmd.Execute(); err != nil {
		t.Fatalf("vmfe host-setup --with-vgsp --dry-run: %v", err)
	}
	if !strings.Contains(out.String(), "nvdriver") || !strings.Contains(out.String(), "vgsp-dkms") {
		t.Fatalf("unexpected --with-vgsp dry-run output:\n%s", out.String())
	}
}

func TestVMFEDispFlagValidationAndGPUOverride(t *testing.T) {
	rootCmd := NewVMFERootCommand()
	rootCmd.SetArgs([]string{"disp", "tpl", "--share", "/tmp", "--no-share", "--", "echo", "hi"})
	if err := rootCmd.Execute(); err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
		t.Fatalf("expected share mutual exclusion error, got: %v", err)
	}

	spec := libvirt.DefaultVMSpec()
	spec.GPU = []string{"vgsp:4g"}
	applyGPUFlagOverrides(&spec, []string{"none"})
	if len(spec.GPU) != 0 {
		t.Fatalf("expected --gpu none to clear GPUs, got %v", spec.GPU)
	}
	applyGPUFlagOverrides(&spec, []string{"passthrough:0000:01:00.0"})
	if len(spec.GPU) != 1 || spec.GPU[0] != "passthrough:0000:01:00.0" {
		t.Fatalf("unexpected GPUs after override: %v", spec.GPU)
	}
}
