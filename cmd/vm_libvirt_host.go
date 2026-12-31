// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/NVIDIA/NOCA/internal/buildinfo"
	"github.com/NVIDIA/NOCA/internal/libvirt"
)

// NewLibvirtExportDockerfileCommand prints a strictly standard Dockerfile for a VMfile.
func NewLibvirtExportDockerfileCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "export-dockerfile <VMfile>",
		Short: "Print a strictly standard Dockerfile for a VMfile",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			spec, err := libvirt.ParseVMfile(args[0])
			if err != nil {
				return err
			}
			_, err = fmt.Fprint(cmd.OutOrStdout(), spec.ToDockerfile())
			return err
		},
	}
}

type hostInfoGPU struct {
	BDF        string             `json:"bdf"`
	Vendor     string             `json:"vendor"`
	VendorName string             `json:"vendor_name,omitempty"`
	Device     string             `json:"device"`
	Driver     string             `json:"driver"`
	Name       string             `json:"name,omitempty"`
	MdevTypes  []libvirt.MdevType `json:"mdev_types"`
}

type hostInfoSnapshot struct {
	Version     string          `json:"version"`
	DataDir     string          `json:"data_dir"`
	RunDir      string          `json:"run_dir"`
	CacheDir    string          `json:"cache_dir"`
	OVMF        string          `json:"ovmf"`
	GPUs        []hostInfoGPU   `json:"gpus"`
	Tools       map[string]bool `json:"tools"`
	Templates   []string        `json:"templates"`
	VMs         []string        `json:"vms"`
	MdevDevices []string        `json:"mdev_devices"`
}

func collectHostInfo(ctx context.Context) hostInfoSnapshot {
	v := libvirt.NewVirsh()
	gpus := make([]hostInfoGPU, 0)
	for _, g := range libvirt.DetectGPUs() {
		types := libvirt.ListMdevTypes(g.BDF)
		if types == nil {
			types = []libvirt.MdevType{}
		}
		gpus = append(gpus, hostInfoGPU{
			BDF: g.BDF, Vendor: g.Vendor, VendorName: g.VendorName,
			Device: g.Device, Driver: g.Driver, Name: g.Name, MdevTypes: types,
		})
	}
	ovmf := ""
	if code, tpl, err := libvirt.OVMFPaths(false, ""); err == nil {
		ovmf = fmt.Sprintf("%s (%s)", code, tpl)
	}
	tplNames := []string{}
	for _, t := range libvirt.ListTemplates() {
		tplNames = append(tplNames, t.Name)
	}
	vmNames := []string{}
	if items, err := libvirt.ListVMs(ctx, v); err == nil {
		for _, item := range items {
			vmNames = append(vmNames, item.Name)
		}
	}
	mdevs := libvirt.ListMdevs()
	if mdevs == nil {
		mdevs = []string{}
	}
	return hostInfoSnapshot{
		Version: buildinfo.Version, DataDir: libvirt.DataDir(),
		RunDir: libvirt.RunDir(), CacheDir: libvirt.CacheDir(),
		OVMF: ovmf, GPUs: gpus, Tools: libvirt.HostToolStatus(),
		Templates: tplNames, VMs: vmNames, MdevDevices: mdevs,
	}
}

func renderHostInfoHuman(out io.Writer, info hostInfoSnapshot) {
	_, _ = fmt.Fprintf(out, "vmfe %s\n", info.Version)
	_, _ = fmt.Fprintf(out, "  data_dir:   %s\n", info.DataDir)
	_, _ = fmt.Fprintf(out, "  run_dir:    %s\n", info.RunDir)
	_, _ = fmt.Fprintf(out, "  cache_dir:  %s\n", info.CacheDir)
	_, _ = fmt.Fprintf(out, "  ovmf:       %s\n", dashIfEmpty(info.OVMF))
	_, _ = fmt.Fprintf(out, "  tools:      %s\n", formatToolSummary(info.Tools))
	renderHostInfoGPUs(out, info.GPUs)
	_, _ = fmt.Fprintf(out, "  mdevs:      %d active\n", len(info.MdevDevices))
	_, _ = fmt.Fprintf(out, "  templates:  %s\n", joinOrNone(info.Templates))
	_, _ = fmt.Fprintf(out, "  vms:        %s\n", joinOrNone(info.VMs))
}

func renderHostInfoGPUs(out io.Writer, gpus []hostInfoGPU) {
	if len(gpus) == 0 {
		_, _ = fmt.Fprintln(out, "  gpus:       none")
		return
	}
	_, _ = fmt.Fprintln(out, "  gpus:")
	for _, g := range gpus {
		_, _ = fmt.Fprintf(out, "    - %s [%s %s:%s] driver=%s %s\n",
			g.BDF, g.VendorName, g.Vendor, g.Device, dashIfEmpty(g.Driver), g.Name)
		if len(g.MdevTypes) > 0 {
			var parts []string
			for _, t := range g.MdevTypes {
				parts = append(parts, fmt.Sprintf("%s(avail=%d)", t.TypeName, t.Available))
			}
			_, _ = fmt.Fprintf(out, "      mdev: %s\n", strings.Join(parts, ", "))
		}
	}
}

func formatToolSummary(tools map[string]bool) string {
	keys := make([]string, 0, len(tools))
	for k := range tools {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		mark := "missing"
		if tools[k] {
			mark = "ok"
		}
		parts = append(parts, k+"="+mark)
	}
	return strings.Join(parts, " ")
}

func joinOrNone(items []string) string {
	if len(items) == 0 {
		return "none"
	}
	return strings.Join(items, ", ")
}

// NewLibvirtInfoCommand prints host GPUs, mediated device profiles, tools, templates, and VMs.
func NewLibvirtInfoCommand() *cobra.Command {
	c := &cobra.Command{
		Use:   "info",
		Short: "Show host GPUs, mediated device profiles, tools, templates, and libvirt VMs",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			data := collectHostInfo(cmd.Context())
			if wantJSONOrFlag(cmd) {
				return writeJSONIndented(cmd.OutOrStdout(), data)
			}
			renderHostInfoHuman(cmd.OutOrStdout(), data)
			return nil
		},
	}
	c.Flags().Bool("json", false, "Output JSON")
	return c
}

type doctorCheck struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
	Hint   string `json:"hint,omitempty"`
}

// NewLibvirtDoctorCommand verifies host libvirt/KVM/OVMF/TPM/virtiofsd prerequisites.
func NewLibvirtDoctorCommand() *cobra.Command {
	c := &cobra.Command{
		Use:   "doctor",
		Short: "Verify host libvirt, KVM, OVMF, swtpm, virtiofsd, and GPU prerequisites",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			checks, ok := collectDoctorChecks(cmd.Context())
			if wantJSONOrFlag(cmd) {
				if err := writeJSONIndented(cmd.OutOrStdout(), map[string]any{"ok": ok, "checks": checks}); err != nil {
					return err
				}
			} else {
				renderDoctorHuman(cmd.OutOrStdout(), checks, ok)
			}
			if !ok {
				return &ExitCodeError{Code: 1}
			}
			return nil
		},
	}
	c.Flags().Bool("json", false, "Output JSON")
	return c
}

func collectDoctorChecks(ctx context.Context) ([]doctorCheck, bool) {
	var checks []doctorCheck
	ok := true
	tools := libvirt.HostToolStatus()
	for _, req := range []string{"virsh", "qemu-img", "xorriso", "virtiofsd", "swtpm"} {
		if tools[req] {
			checks = append(checks, doctorCheck{Name: "tool:" + req, Status: "ok"})
		} else {
			ok = false
			checks = append(checks, doctorCheck{Name: "tool:" + req, Status: "missing", Hint: "run `vmfe host-setup`"})
		}
	}
	checks, ok = appendSystemDoctorChecks(ctx, checks, ok)
	checks = appendOptionalDoctorChecks(checks, tools)
	return checks, ok
}

func appendSystemDoctorChecks(ctx context.Context, checks []doctorCheck, ok bool) ([]doctorCheck, bool) {
	if code, _, err := libvirt.OVMFPaths(false, ""); err == nil {
		checks = append(checks, doctorCheck{Name: "ovmf", Status: "ok", Detail: code})
	} else {
		ok = false
		checks = append(checks, doctorCheck{Name: "ovmf", Status: "missing", Hint: "install ovmf (Debian/Ubuntu) or edk2-ovmf (EL/Fedora)"})
	}
	if _, err := os.Stat("/dev/kvm"); err == nil {
		checks = append(checks, doctorCheck{Name: "kvm", Status: "ok", Detail: "/dev/kvm"})
	} else {
		ok = false
		checks = append(checks, doctorCheck{Name: "kvm", Status: "missing", Hint: "enable VT-x/AMD-V in BIOS and load kvm module"})
	}
	v := libvirt.NewVirsh()
	if _, err := v.Run(ctx, "list"); err == nil {
		checks = append(checks, doctorCheck{Name: "libvirt", Status: "ok", Detail: v.URI})
	} else {
		ok = false
		checks = append(checks, doctorCheck{Name: "libvirt", Status: "error", Detail: err.Error(), Hint: "ensure libvirtd is running and your user is in the libvirt group"})
	}
	return checks, ok
}

func appendOptionalDoctorChecks(checks []doctorCheck, tools map[string]bool) []doctorCheck {
	gpus := libvirt.DetectGPUs()
	if len(gpus) > 0 {
		checks = append(checks, doctorCheck{Name: "gpus", Status: "ok", Detail: fmt.Sprintf("%d detected", len(gpus))})
	} else {
		checks = append(checks, doctorCheck{Name: "gpus", Status: "warn", Detail: "no PCI GPU detected (CPU/microVMs still work)"})
	}
	if tools["looking-glass-client"] || tools["virt-viewer"] {
		checks = append(checks, doctorCheck{Name: "viewer", Status: "ok"})
	} else {
		checks = append(checks, doctorCheck{Name: "viewer", Status: "warn", Detail: "no desktop viewer installed", Hint: "install virt-viewer and/or looking-glass-client for GUI viewing"})
	}
	return checks
}

func renderDoctorHuman(out io.Writer, checks []doctorCheck, ok bool) {
	for _, ch := range checks {
		line := fmt.Sprintf("[%-7s] %-16s", strings.ToUpper(ch.Status), ch.Name)
		if ch.Detail != "" {
			line += " " + ch.Detail
		}
		if ch.Hint != "" {
			line += " (" + ch.Hint + ")"
		}
		_, _ = fmt.Fprintln(out, line)
	}
	if ok {
		_, _ = fmt.Fprintln(out, "doctor: OK")
		return
	}
	_, _ = fmt.Fprintln(out, "doctor: FAILED")
}

// NewLibvirtHostSetupCommand delegates to scripts/vmfe-host-setup.sh.
func NewLibvirtHostSetupCommand() *cobra.Command {
	c := &cobra.Command{
		Use:   "host-setup",
		Short: "Install libvirt/KVM/OVMF/TPM/virtiofsd deps, vmfe assets, and optional vGSP host setup",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			script := filepath.Join(libvirt.AssetsRoot(), "scripts", "vmfe-host-setup.sh")
			argv := buildHostSetupArgs(cmd, script)
			proc := exec.CommandContext(cmd.Context(), "bash", argv...)
			proc.Stdin, proc.Stdout, proc.Stderr = cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr()
			return proc.Run()
		},
	}
	c.Flags().Bool("with-vgsp", false, "Opt in to installing Open-IOV vgsp-dkms and enabling vmfe-vgsp.service")
	c.Flags().Bool("load-vgsp", false, "Implies --with-vgsp and loads vgsp.ko immediately without rebooting")
	c.Flags().String("host-driver", "", "Host GPU driver when using --with-vgsp (nvidia|nvdriver|nouveau|none)")
	c.Flags().String("vgsp-version", "", "Pin a specific vgsp-dkms release version (implies --with-vgsp)")
	c.Flags().String("bdf", "", "Pin physical GPU PCI BDF (e.g. 0000:01:00.0)")
	c.Flags().Bool("dry-run", false, "Print actions without modifying the host")
	c.Flags().Bool("skip-packages", false, "Skip distro package installation")
	c.Flags().Bool("no-host-video", false, "Disable virtual host display function when using --with-vgsp")
	return c
}

func buildHostSetupArgs(cmd *cobra.Command, script string) []string {
	argv := []string{script}
	if hd := strings.TrimSpace(mustGetString(cmd, "host-driver")); hd != "" {
		argv = append(argv, "--host-driver", hd)
	}
	if ver := strings.TrimSpace(mustGetString(cmd, "vgsp-version")); ver != "" {
		argv = append(argv, "--vgsp-version", ver)
	}
	if bdf := strings.TrimSpace(mustGetString(cmd, "bdf")); bdf != "" {
		argv = append(argv, "--bdf", bdf)
	}
	for _, flag := range []string{"with-vgsp", "load-vgsp", "dry-run", "skip-packages", "no-host-video"} {
		if b, _ := cmd.Flags().GetBool(flag); b {
			argv = append(argv, "--"+flag)
		}
	}
	return argv
}

// NewVMFERootCommand builds the standalone `vmfe` CLI sharing 100% of its
// libvirt orchestration implementation with `noca vm ...`.
func NewVMFERootCommand() *cobra.Command {
	c := &cobra.Command{
		Use:   "vmfe",
		Short: "VM Front End: boring, unopinionated glue for desktop libvirt VMs and agent/human interop",
		Long: "vmfe (VM Front End) is boring, easy-to-use glue on top of standard libvirt/QEMU.\n" +
			"It is not a replacement for libvirt or virsh: every VM is plain domain XML.\n" +
			"Use vmfe for fast Linux/Windows VM setup, Looking Glass/SPICE shortcuts, templates,\n" +
			"disposable clones, virtio-fs workflows, and NOCA/agent interoperability.",
		SilenceUsage: true,
		CompletionOptions: cobra.CompletionOptions{
			HiddenDefaultCmd: true,
		},
	}
	verCmd := &cobra.Command{
		Use:   "version",
		Short: "Print vmfe version",
		Run: func(cmd *cobra.Command, args []string) {
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "vmfe %s\n", buildinfo.Version)
		},
	}
	c.AddCommand(
		NewLibvirtHostSetupCommand(),
		NewLibvirtDoctorCommand(),
		NewLibvirtInfoCommand(),
		NewLibvirtBuildCommand(),
		NewLibvirtStartCommand(),
		NewLibvirtStopCommand(),
		NewLibvirtRestartCommand(),
		NewLibvirtDeleteCommand(),
		NewLibvirtListCommand(),
		NewLibvirtStatusCommand(),
		NewLibvirtRunCommand(),
		NewLibvirtDispCommand(),
		NewLibvirtShellCommand(),
		NewLibvirtViewCommand(),
		NewLibvirtWaitCommand(),
		NewLibvirtInstallCommand(),
		NewLibvirtTemplateCommand(),
		NewLibvirtDockerCommand(),
		NewLibvirtExportDockerfileCommand(),
		verCmd,
	)
	return c
}

// ExecuteVMFE runs the standalone `vmfe` CLI entrypoint.
func ExecuteVMFE() {
	exitOnCmdError(NewVMFERootCommand().Execute())
}

func exitOnCmdError(err error) {
	if err == nil {
		return
	}
	var ec *ExitCodeError
	if errors.As(err, &ec) {
		os.Exit(ec.Code)
	}
	os.Exit(1)
}
