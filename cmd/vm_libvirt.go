// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/NVIDIA/NOCA/internal/libvirt"
	"github.com/NVIDIA/NOCA/internal/vm"
)

func addLibvirtCreateFlags(c *cobra.Command) {
	c.Flags().String("provider", "multipass", "VM provider (multipass|libvirt)")
	addLibvirtBuildCommonFlags(c)
}

func addLibvirtBuildCommonFlags(c *cobra.Command) {
	c.Flags().StringP("file", "f", "", "Path to a VMfile, Dockerfile, or directory containing one")
	c.Flags().String("name", "", "Override VM name")
	c.Flags().String("base-image", "", "Local cloud image path or URL for Linux builds")
	c.Flags().String("iso", "", "Windows or installer ISO path")
	c.Flags().String("virtio-win", "", "Path to virtio-win.iso for Windows guests")
	c.Flags().String("template", "", "Store the built VM as a read-only TemplateVM with this name")
	c.Flags().Bool("install", false, "Start unattended Windows install immediately after creating media")
	c.Flags().Bool("start", false, "Start the VM after build completes")
	c.Flags().Bool("force", false, "Replace an existing VM with the same name")
	c.Flags().String("memory", "", "Override guest RAM (e.g. 4096M, 8G)")
	c.Flags().Int("cpus", 0, "Override guest CPU core count")
	c.Flags().String("driver", "", "Override guest GPU driver (auto|nvidia|nvdriver|nvdriver-windows|nouveau|none)")
	c.Flags().StringArray("gpu", nil, "Attach GPU spec (e.g. passthrough:0000:01:00.0, sriov:auto, mdev:<type>, vgsp:2g, none)")
	c.Flags().Float64("timeout", 1200, "Provisioning timeout in seconds")
	c.Flags().Bool("register", true, "Register the libvirt VM in the NOCA VM registry (~/.noca/vms.yaml)")
	c.Flags().Bool("ssh-pwauth", false, "Enable SSH password authentication in Linux cloud-init")
	c.Flags().Bool("json", false, "Output JSON")
}

func shouldUseLibvirtProvider(cmd *cobra.Command) bool {
	if strings.EqualFold(strings.TrimSpace(mustGetString(cmd, "provider")), "libvirt") {
		return true
	}
	for _, flagName := range []string{"file", "iso", "base-image", "template", "gpu"} {
		if f := cmd.Flags().Lookup(flagName); f != nil && f.Changed {
			return true
		}
	}
	return false
}

func runLibvirtCreateFromFlags(cmd *cobra.Command, args []string) error {
	return runLibvirtBuild(cmd, args)
}

func loadVMSpecFromFlags(cmd *cobra.Command, args []string) (libvirt.VMSpec, error) {
	vf := strings.TrimSpace(mustGetString(cmd, "file"))
	if vf == "" && len(args) > 0 {
		vf = args[0]
	}
	if vf == "" {
		vf = "."
	}
	return libvirt.ParseVMfile(vf)
}

func applyBuildOverrides(cmd *cobra.Command, spec *libvirt.VMSpec) error {
	applyBuildStringOverrides(cmd, spec)
	if mem := strings.TrimSpace(mustGetString(cmd, "memory")); mem != "" {
		mib, err := libvirt.ParseMiB(mem)
		if err != nil {
			return err
		}
		spec.MemoryMB = mib
	}
	if cpus, _ := cmd.Flags().GetInt("cpus"); cpus > 0 {
		spec.Cores = cpus
	}
	if gpus, _ := cmd.Flags().GetStringArray("gpu"); len(gpus) > 0 {
		applyGPUFlagOverrides(spec, gpus)
	}
	return nil
}

func applyBuildStringOverrides(cmd *cobra.Command, spec *libvirt.VMSpec) {
	if name := strings.TrimSpace(mustGetString(cmd, "name")); name != "" {
		spec.Name = name
	}
	if iso := strings.TrimSpace(mustGetString(cmd, "iso")); iso != "" {
		spec.ISO = iso
		if strings.Contains(strings.ToLower(iso), "win") {
			spec.OS = "windows"
		}
	}
	if drv := strings.TrimSpace(mustGetString(cmd, "driver")); drv != "" {
		spec.Driver = drv
	}
	if tpl := strings.TrimSpace(mustGetString(cmd, "template")); tpl != "" && spec.Name == "vmfe-vm" {
		spec.Name = tpl
	}
}

func applyGPUFlagOverrides(spec *libvirt.VMSpec, gpus []string) {
	if len(gpus) == 1 && strings.EqualFold(strings.TrimSpace(gpus[0]), "none") {
		spec.GPU = nil
		return
	}
	spec.GPU = append(spec.GPU, gpus...)
}

func runLibvirtBuild(cmd *cobra.Command, args []string) error {
	spec, err := loadVMSpecFromFlags(cmd, args)
	if err != nil {
		return err
	}
	if err := applyBuildOverrides(cmd, &spec); err != nil {
		return err
	}
	opts := buildOptsFromCmd(cmd, spec)
	v := libvirt.NewVirsh()
	meta, err := libvirt.BuildVM(cmd.Context(), v, spec, opts)
	if err != nil {
		return err
	}
	return finalizeBuildOutput(cmd, v, meta, opts)
}

func buildOptsFromCmd(cmd *cobra.Command, spec libvirt.VMSpec) libvirt.BuildOptions {
	timeoutSec, _ := cmd.Flags().GetFloat64("timeout")
	sshPw, _ := cmd.Flags().GetBool("ssh-pwauth")
	force, _ := cmd.Flags().GetBool("force")
	install, _ := cmd.Flags().GetBool("install")
	return libvirt.BuildOptions{
		Name:           spec.Name,
		BaseImage:      strings.TrimSpace(mustGetString(cmd, "base-image")),
		ISO:            strings.TrimSpace(mustGetString(cmd, "iso")),
		VirtioWin:      strings.TrimSpace(mustGetString(cmd, "virtio-win")),
		TemplateOut:    strings.TrimSpace(mustGetString(cmd, "template")),
		Force:          force,
		Install:        install,
		FetchArtifacts: true,
		Timeout:        time.Duration(timeoutSec * float64(time.Second)),
		CloudInit:      libvirt.CloudInitOptions{EnableSSHPassword: sshPw, SSHPassword: spec.Password},
	}
}

func finalizeBuildOutput(cmd *cobra.Command, v *libvirt.Virsh, meta libvirt.VMMeta, opts libvirt.BuildOptions) error {
	if err := maybeStartAfterBuild(cmd, v, meta, opts); err != nil {
		return err
	}
	maybeRegisterAfterBuild(cmd, v, meta, opts)
	if _, err := os.Stat(libvirt.MetaPath(meta.Name)); err == nil {
		st, err := libvirt.StatusVM(cmd.Context(), v, meta.Name)
		if err != nil {
			return err
		}
		return printVMStatus(cmd.OutOrStdout(), st, wantJSONOrFlag(cmd))
	}
	if wantJSONOrFlag(cmd) {
		return writeJSONIndented(cmd.OutOrStdout(), map[string]any{"name": meta.Name, "template": opts.TemplateOut})
	}
	_, err := fmt.Fprintf(cmd.OutOrStdout(), "built template %s (from %s)\n", opts.TemplateOut, meta.Name)
	return err
}

func maybeStartAfterBuild(cmd *cobra.Command, v *libvirt.Virsh, meta libvirt.VMMeta, opts libvirt.BuildOptions) error {
	startAfter, _ := cmd.Flags().GetBool("start")
	if !startAfter || opts.TemplateOut != "" || meta.InstallMode {
		return nil
	}
	c, err := libvirt.StartVM(cmd.Context(), v, meta.Name, true, opts.Timeout, true)
	if err != nil {
		return err
	}
	if c != nil {
		c.Close()
	}
	return nil
}

func maybeRegisterAfterBuild(cmd *cobra.Command, v *libvirt.Virsh, meta libvirt.VMMeta, opts libvirt.BuildOptions) {
	reg, _ := cmd.Flags().GetBool("register")
	if !reg || opts.TemplateOut != "" {
		return
	}
	if latest, err := libvirt.LoadVM(meta.Name); err == nil {
		syncLibvirtToNOCAStore(cmd.Context(), v, latest)
	}
}

func printVMStatus(out io.Writer, st libvirt.VMStatus, asJSON bool) error {
	if asJSON {
		return writeJSONIndented(out, st)
	}
	_, err := fmt.Fprintf(out, "name:        %s\nstate:       %s\nguest_os:    %s\nip:          %s\nagent_ready: %v\ndisk:        %s\n",
		st.Name, st.State, st.GuestOS, dashIfEmpty(st.IP), st.AgentReady, st.Disk)
	if err == nil && len(st.Attachments) > 0 {
		var parts []string
		for _, a := range st.Attachments {
			parts = append(parts, formatAttachment(a))
		}
		_, err = fmt.Fprintf(out, "gpus:        %s\n", strings.Join(parts, ", "))
	}
	return err
}

func formatAttachment(a libvirt.Attachment) string {
	if a.Kind == "mdev" {
		return fmt.Sprintf("mdev:%s (%s)", a.Type, a.BDF)
	}
	if a.SRIOV {
		return fmt.Sprintf("sriov:%s", a.BDF)
	}
	return fmt.Sprintf("pci:%s", a.BDF)
}

func dashIfEmpty(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}

func syncLibvirtToNOCAStore(ctx context.Context, v *libvirt.Virsh, meta libvirt.VMMeta) {
	store := newVMStore()
	if store == nil {
		return
	}
	rec := libvirtMetaToVMRecord(ctx, v, meta)
	if existing, err := store.Get(meta.Name); err == nil {
		rec.CreatedAt = existing.CreatedAt
		rec.ServiceAuthToken = existing.ServiceAuthToken
		rec.ServicePlatform = existing.ServicePlatform
		rec.NOCAServicesVersion = existing.NOCAServicesVersion
		rec.ServiceTransport = existing.ServiceTransport
	}
	_ = store.Upsert(rec)
}

func removeLibvirtFromNOCAStore(name string) {
	store := newVMStore()
	if store == nil {
		return
	}
	_ = store.Delete(name)
}

func libvirtMetaToVMRecord(ctx context.Context, v *libvirt.Virsh, meta libvirt.VMMeta) vm.Record {
	now := time.Now().UTC()
	ip, state := "", vm.StatusStopped
	if v != nil && v.IsRunning(ctx, meta.Name) {
		ip = v.DomIfAddr(ctx, meta.Name)
		state = vm.StatusReady
	}
	shareDir, shareTag := "", ""
	if len(meta.Shares) > 0 {
		shareDir, shareTag = meta.Shares[0].HostDir, meta.Shares[0].Tag
	}
	gpuProf := ""
	if len(meta.Attachments) > 0 {
		gpuProf = meta.Attachments[0].Type
		if gpuProf == "" {
			gpuProf = meta.Attachments[0].BDF
		}
	}
	spicePort := meta.SPICEPort
	if spicePort <= 0 && v != nil && state == vm.StatusReady {
		spicePort = v.SPICEPort(ctx, meta.Name)
	}
	return vm.Record{
		ID:          meta.Name,
		Kind:        vm.KindLibvirt,
		DisplayName: meta.Name,
		Address:     ip,
		Port:        max(meta.Spec.SSHPort, defaultSSHPort),
		Username:    meta.Spec.GuestUser(),
		Password:    meta.Spec.Password,
		DesktopType: meta.Spec.Display,
		DesktopHost: loopbackIPv4Address,
		DesktopPort: spicePort,
		OS:          meta.Spec.EffectiveOS(),
		Status:      state,
		CreatedAt:   now,
		UpdatedAt:   now,
		Libvirt: &vm.LibvirtDetails{
			DomainName:  meta.Name,
			DomainUUID:  libvirt.DomainUUID(meta.Name, meta.Attachments),
			GuestOS:     meta.Spec.EffectiveOS(),
			AgentSocket: meta.AgentSock,
			QGASocket:   meta.QGASock,
			ShareDir:    shareDir,
			ShareTag:    shareTag,
			KVMFRName:   meta.KVMFRName,
			SPICEPort:   spicePort,
			Template:    meta.Template,
			DiskPath:    meta.Disk,
			NVRAMPath:   meta.NVRAM,
			GPUProfile:  gpuProf,
		},
	}
}

func runLibvirtVMTest(cmd *cobra.Command, record vm.Record) error {
	sock := ""
	if record.Libvirt != nil {
		sock = record.Libvirt.AgentSocket
	}
	if sock == "" {
		sock = filepath.Join(libvirt.RunDir(), record.DisplayName+".agent.sock")
	}
	client := libvirt.NewGuestClient(sock)
	defer client.Close()
	err := client.Connect(5 * time.Second)
	if err == nil {
		_, err = client.Ping(5 * time.Second)
	}
	if wantJSON() {
		return writeJSON(cmd.OutOrStdout(), newVMTestJSON(err))
	}
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "VM %s vmfe-guest agent is reachable on %s\n", record.DisplayName, sock)
	return err
}

// NewLibvirtBuildCommand constructs `build [VMfile]`.
func NewLibvirtBuildCommand() *cobra.Command {
	c := &cobra.Command{
		Use:   "build [VMfile]",
		Short: "Build and provision a libvirt VM or TemplateVM from a VMfile",
		Args:  cobra.MaximumNArgs(1),
		RunE:  runLibvirtBuild,
	}
	addLibvirtBuildCommonFlags(c)
	return c
}

// NewLibvirtStartCommand constructs `start <name>`.
func NewLibvirtStartCommand() *cobra.Command {
	c := &cobra.Command{
		Use:   "start <name>",
		Short: "Start a libvirt VM and wait for vmfe-guest",
		Args:  cobra.ExactArgs(1),
		RunE:  runLibvirtStart,
	}
	c.Flags().Bool("no-wait", false, "Do not wait for vmfe-guest to become ready")
	c.Flags().Float64("timeout", 240, "Startup wait timeout in seconds")
	c.Flags().Bool("json", false, "Output JSON")
	return c
}

func runLibvirtStart(cmd *cobra.Command, args []string) error {
	noWait, _ := cmd.Flags().GetBool("no-wait")
	timeoutSec, _ := cmd.Flags().GetFloat64("timeout")
	v := libvirt.NewVirsh()
	meta, err := libvirt.LoadVM(args[0])
	if err != nil {
		return err
	}
	client, err := libvirt.StartVM(cmd.Context(), v, args[0], !noWait && !meta.InstallMode, time.Duration(timeoutSec*float64(time.Second)), true)
	if err != nil {
		return err
	}
	if client != nil {
		client.Close()
	}
	if updated, err := libvirt.LoadVM(args[0]); err == nil {
		syncLibvirtToNOCAStore(cmd.Context(), v, updated)
	}
	st, err := libvirt.StatusVM(cmd.Context(), v, args[0])
	if err != nil {
		return err
	}
	return printVMStatus(cmd.OutOrStdout(), st, wantJSONOrFlag(cmd))
}

// NewLibvirtStopCommand constructs `stop <name>`.
func NewLibvirtStopCommand() *cobra.Command {
	c := &cobra.Command{
		Use:   "stop <name>",
		Short: "Stop a libvirt VM cleanly and release any mediated devices",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			force, _ := cmd.Flags().GetBool("force")
			timeoutSec, _ := cmd.Flags().GetFloat64("timeout")
			v := libvirt.NewVirsh()
			if err := libvirt.StopVM(cmd.Context(), v, args[0], force, time.Duration(timeoutSec*float64(time.Second)), true); err != nil {
				return err
			}
			if updated, err := libvirt.LoadVM(args[0]); err == nil {
				syncLibvirtToNOCAStore(cmd.Context(), v, updated)
			}
			if wantJSONOrFlag(cmd) {
				return writeJSONIndented(cmd.OutOrStdout(), map[string]any{"name": args[0], "state": "stopped"})
			}
			_, err := fmt.Fprintf(cmd.OutOrStdout(), "stopped %s\n", args[0])
			return err
		},
	}
	c.Flags().Bool("force", false, "Force power-off instead of ACPI shutdown")
	c.Flags().Float64("timeout", 60, "Shutdown timeout in seconds")
	c.Flags().Bool("json", false, "Output JSON")
	return c
}

// NewLibvirtRestartCommand constructs `restart <name>`.
func NewLibvirtRestartCommand() *cobra.Command {
	c := &cobra.Command{
		Use:   "restart <name>",
		Short: "Restart a libvirt VM",
		Args:  cobra.ExactArgs(1),
		RunE:  runLibvirtRestart,
	}
	c.Flags().Bool("force", false, "Force power-off before starting")
	c.Flags().Bool("no-wait", false, "Do not wait for vmfe-guest after start")
	c.Flags().Float64("timeout", 240, "Startup wait timeout in seconds")
	c.Flags().Bool("json", false, "Output JSON")
	return c
}

func runLibvirtRestart(cmd *cobra.Command, args []string) error {
	force, _ := cmd.Flags().GetBool("force")
	noWait, _ := cmd.Flags().GetBool("no-wait")
	timeoutSec, _ := cmd.Flags().GetFloat64("timeout")
	v := libvirt.NewVirsh()
	if err := libvirt.StopVM(cmd.Context(), v, args[0], force, 60*time.Second, true); err != nil {
		return err
	}
	client, err := libvirt.StartVM(cmd.Context(), v, args[0], !noWait, time.Duration(timeoutSec*float64(time.Second)), true)
	if err != nil {
		return err
	}
	if client != nil {
		client.Close()
	}
	st, err := libvirt.StatusVM(cmd.Context(), v, args[0])
	if err != nil {
		return err
	}
	return printVMStatus(cmd.OutOrStdout(), st, wantJSONOrFlag(cmd))
}

// NewLibvirtDeleteCommand constructs `rm <name>` (aliases: `delete`, `remove`).
func NewLibvirtDeleteCommand() *cobra.Command {
	c := &cobra.Command{
		Use:     "rm <name>",
		Aliases: []string{"delete", "remove"},
		Short:   "Stop and delete a libvirt VM and its disks, NVRAM, and mdevs",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := libvirt.DeleteVM(cmd.Context(), libvirt.NewVirsh(), args[0]); err != nil {
				return err
			}
			removeLibvirtFromNOCAStore(args[0])
			if wantJSONOrFlag(cmd) {
				return writeJSONIndented(cmd.OutOrStdout(), map[string]any{"name": args[0], "deleted": true})
			}
			_, err := fmt.Fprintf(cmd.OutOrStdout(), "deleted %s\n", args[0])
			return err
		},
	}
	c.Flags().Bool("json", false, "Output JSON")
	return c
}

// NewLibvirtStatusCommand constructs `status [name]`.
func NewLibvirtStatusCommand() *cobra.Command {
	c := &cobra.Command{
		Use:   "status [name]",
		Short: "Show libvirt VM status (or list all libvirt VMs)",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			asJSON := wantJSONOrFlag(cmd)
			v := libvirt.NewVirsh()
			if len(args) == 0 {
				return printLibvirtVMList(cmd.OutOrStdout(), v, cmd.Context(), asJSON)
			}
			st, err := libvirt.StatusVM(cmd.Context(), v, args[0])
			if err != nil {
				return err
			}
			return printVMStatus(cmd.OutOrStdout(), st, asJSON)
		},
	}
	c.Flags().Bool("json", false, "Output JSON")
	return c
}

// NewLibvirtListCommand constructs `ls` (alias: `list`) for `vmfe`.
func NewLibvirtListCommand() *cobra.Command {
	c := &cobra.Command{
		Use:     "ls",
		Aliases: []string{"list"},
		Short:   "List libvirt VMs managed by vmfe",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return printLibvirtVMList(cmd.OutOrStdout(), libvirt.NewVirsh(), cmd.Context(), wantJSONOrFlag(cmd))
		},
	}
	c.Flags().Bool("json", false, "Output JSON")
	return c
}

func printLibvirtVMList(out io.Writer, v *libvirt.Virsh, ctx context.Context, asJSON bool) error {
	vms, err := libvirt.ListVMs(ctx, v)
	if err != nil {
		return err
	}
	if asJSON {
		return writeJSONIndented(out, vms)
	}
	if len(vms) == 0 {
		_, err = fmt.Fprintln(out, "no VMs (run `vmfe build -f VMfile`)")
		return err
	}
	_, _ = fmt.Fprintf(out, "%-24s %-10s %-8s %-6s %-8s %s\n", "NAME", "STATE", "OS", "VCPUS", "RAM", "TEMPLATE")
	for _, item := range vms {
		_, _ = fmt.Fprintf(out, "%-24s %-10s %-8s %-6d %-8s %s\n",
			item.Name, item.State, item.OS, item.VCPUs, fmt.Sprintf("%dM", item.MemoryMB), dashIfEmpty(item.Template))
	}
	return nil
}

// NewLibvirtWaitCommand constructs `wait <name>`.
func NewLibvirtWaitCommand() *cobra.Command {
	c := &cobra.Command{
		Use:   "wait <name>",
		Short: "Wait for unattended Windows installation and provisioning to finish",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			tpl := strings.TrimSpace(mustGetString(cmd, "template"))
			timeoutSec, _ := cmd.Flags().GetFloat64("timeout")
			v := libvirt.NewVirsh()
			meta, err := libvirt.WaitInstallVM(cmd.Context(), v, args[0], tpl, time.Duration(timeoutSec*float64(time.Second)))
			if err != nil {
				return err
			}
			if tpl == "" {
				syncLibvirtToNOCAStore(cmd.Context(), v, meta)
			} else {
				removeLibvirtFromNOCAStore(args[0])
			}
			if wantJSONOrFlag(cmd) {
				return writeJSONIndented(cmd.OutOrStdout(), map[string]any{
					"name": args[0], "installed": meta.Installed, "template": tpl,
				})
			}
			if tpl != "" {
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "installed %s and stored template %s\n", args[0], tpl)
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "installed %s\n", args[0])
			return err
		},
	}
	c.Flags().String("template", "", "Store completed VM as a TemplateVM")
	c.Flags().Float64("timeout", 1800, "Wait timeout in seconds")
	c.Flags().Bool("json", false, "Output JSON")
	return c
}

// NewLibvirtInstallCommand constructs `install <name>`.
func NewLibvirtInstallCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "install <name>",
		Short: "Start an unattended install-mode VM without waiting",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			meta, err := libvirt.LoadVM(args[0])
			if err != nil {
				return err
			}
			if !meta.InstallMode {
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "VM %q is already installed; use `start %s`\n", args[0], args[0])
				return err
			}
			_, err = libvirt.StartVM(cmd.Context(), libvirt.NewVirsh(), args[0], false, 180*time.Second, false)
			if err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "unattended install running for %q\n", args[0])
			return err
		},
	}
}

// NewLibvirtViewCommand constructs `view <name>`.
func NewLibvirtViewCommand() *cobra.Command {
	c := &cobra.Command{
		Use:   "view <name>",
		Short: "Open the Looking Glass or SPICE viewer for a libvirt VM",
		Args:  cobra.ExactArgs(1),
		RunE:  runLibvirtViewCmd,
	}
	c.Flags().Bool("fullscreen", false, "Start viewer in fullscreen mode")
	c.Flags().Bool("dry-run", false, "Print the viewer command without launching it")
	return c
}

func runLibvirtViewCmd(cmd *cobra.Command, args []string) error {
	fullscreen, _ := cmd.Flags().GetBool("fullscreen")
	dryRun, _ := cmd.Flags().GetBool("dry-run")
	v := libvirt.NewVirsh()
	meta, err := libvirt.LoadVM(args[0])
	if err != nil {
		return err
	}
	if dryRun {
		argv, err := libvirt.ViewerCommand(cmd.Context(), v, meta, fullscreen)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(cmd.OutOrStdout(), strings.Join(argv, " "))
		return err
	}
	meta, err = ensureRunningForView(cmd.Context(), v, args[0], meta)
	if err != nil {
		return err
	}
	proc, err := libvirt.LaunchViewer(cmd.Context(), v, meta, fullscreen)
	if err != nil {
		return err
	}
	return proc.Wait()
}

func ensureRunningForView(ctx context.Context, v *libvirt.Virsh, name string, meta libvirt.VMMeta) (libvirt.VMMeta, error) {
	if v.IsRunning(ctx, name) {
		return meta, nil
	}
	client, err := libvirt.StartVM(ctx, v, name, true, 240*time.Second, true)
	if err != nil {
		return meta, err
	}
	if client != nil {
		client.Close()
	}
	return libvirt.LoadVM(name)
}

func addExecRunFlags(c *cobra.Command) {
	c.Flags().Bool("gui", false, "Launch Looking Glass / SPICE viewer and couple process lifecycle")
	c.Flags().Bool("fullscreen", false, "Open GUI viewer fullscreen")
	c.Flags().Bool("shell", false, "Execute program arguments through guest shell")
	c.Flags().Float64("timeout", 0, "Command execution timeout in seconds")
	c.Flags().Float64("start-timeout", 180, "VM startup timeout in seconds")
	c.Flags().String("cwd", "", "Working directory inside the guest")
	c.Flags().StringArray("env", nil, "Environment variable KEY=VALUE (repeatable)")
}

func runOptsFromCmd(cmd *cobra.Command) (libvirt.RunOptions, error) {
	envSlice, _ := cmd.Flags().GetStringArray("env")
	envMap, err := libvirt.ParseEnvList(envSlice)
	if err != nil {
		return libvirt.RunOptions{}, err
	}
	gui, _ := cmd.Flags().GetBool("gui")
	fs, _ := cmd.Flags().GetBool("fullscreen")
	shell, _ := cmd.Flags().GetBool("shell")
	timeoutSec, _ := cmd.Flags().GetFloat64("timeout")
	startSec, _ := cmd.Flags().GetFloat64("start-timeout")
	cwd := mustGetString(cmd, "cwd")
	return libvirt.RunOptions{
		GUI:          gui,
		Fullscreen:   fs,
		Shell:        shell,
		Timeout:      time.Duration(timeoutSec * float64(time.Second)),
		StartTimeout: time.Duration(startSec * float64(time.Second)),
		Env:          envMap,
		Cwd:          cwd,
		Stdout:       cmd.OutOrStdout(),
		Stderr:       cmd.ErrOrStderr(),
	}, nil
}

// NewLibvirtRunCommand constructs `run <name> [-- <program> [args...]]` (alias: `exec`).
func NewLibvirtRunCommand() *cobra.Command {
	c := &cobra.Command{
		Use:     "run <name> [-- <program> [args...]]",
		Aliases: []string{"exec"},
		Short:   "Run a CLI or GUI program inside a libvirt VM via vmfe-guest",
		Args:    cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			opts, err := runOptsFromCmd(cmd)
			if err != nil {
				return err
			}
			code, err := libvirt.RunVM(cmd.Context(), libvirt.NewVirsh(), args[0], args[1:], opts)
			if err != nil {
				return err
			}
			if code != 0 {
				return &ExitCodeError{Code: code}
			}
			return nil
		},
	}
	addExecRunFlags(c)
	return c
}

// NewLibvirtDispCommand constructs `disp <template> [--share DIR | --no-share] [-- <prog...>]`.
func NewLibvirtDispCommand() *cobra.Command {
	c := &cobra.Command{
		Use:   "disp <template> [-- <program> [args...]]",
		Short: "Run a program inside a transient disposable clone of a TemplateVM",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			opts, err := runOptsFromCmd(cmd)
			if err != nil {
				return err
			}
			shares, _ := cmd.Flags().GetStringArray("share")
			noShare, _ := cmd.Flags().GetBool("no-share")
			if len(shares) > 0 && noShare {
				return fmt.Errorf("--share and --no-share are mutually exclusive")
			}
			opts.ShareDirs = shares
			opts.NoShare = noShare || len(shares) == 0
			code, err := libvirt.RunDisposable(cmd.Context(), libvirt.NewVirsh(), args[0], args[1:], opts)
			if err != nil {
				return err
			}
			if code != 0 {
				return &ExitCodeError{Code: code}
			}
			return nil
		},
	}
	c.Flags().StringArray("share", nil, "Expose a host directory via virtio-fs (repeatable)")
	c.Flags().Bool("no-share", false, "Disable all host virtio-fs shares (default)")
	addExecRunFlags(c)
	return c
}

// NewLibvirtShellCommand constructs `shell <name>`.
func NewLibvirtShellCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "shell <name>",
		Short: "Open an interactive vmfe-guest shell for a libvirt VM",
		Args:  cobra.ExactArgs(1),
		RunE:  runInteractiveGuestShell,
	}
}

func runInteractiveGuestShell(cmd *cobra.Command, args []string) error {
	v := libvirt.NewVirsh()
	meta, err := libvirt.LoadVM(args[0])
	if err != nil {
		return err
	}
	if !v.IsRunning(cmd.Context(), args[0]) {
		c, err := libvirt.StartVM(cmd.Context(), v, args[0], true, 180*time.Second, true)
		if err != nil {
			return err
		}
		if c != nil {
			c.Close()
		}
	}
	client := libvirt.NewGuestClient(meta.AgentSock)
	if err := client.Connect(30 * time.Second); err != nil {
		return err
	}
	defer client.Close()
	return guestShellREPL(cmd, client, args[0], meta.Spec.EffectiveOS() == "windows")
}

func guestShellREPL(cmd *cobra.Command, client *libvirt.GuestClient, name string, win bool) error {
	scanner := bufio.NewScanner(cmd.InOrStdin())
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for {
		if cmd.Context().Err() != nil {
			return nil
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%s> ", name)
		if !scanner.Scan() {
			_, _ = fmt.Fprintln(cmd.OutOrStdout())
			return scanner.Err()
		}
		line := strings.TrimSpace(scanner.Text())
		if line == "exit" || line == "quit" {
			return nil
		}
		if line != "" {
			runGuestShellLine(cmd, client, line, win)
		}
	}
}

func runGuestShellLine(cmd *cobra.Command, client *libvirt.GuestClient, line string, win bool) {
	argv := []string{"/bin/sh", "-c", line}
	if win {
		argv = []string{"powershell", "-NoProfile", "-Command", line}
	}
	_, err := client.Exec(libvirt.ExecOptions{
		Argv: argv, Stream: true,
		OnEvent: func(ev libvirt.ExecEvent) {
			dst := cmd.ErrOrStderr()
			if ev.Stream == "stdout" {
				dst = cmd.OutOrStdout()
			}
			_, _ = dst.Write(ev.RawBytes())
		},
	})
	if err != nil {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "error: %v\n", err)
	}
}

// ExitCodeError carries a non-zero guest command exit status cleanly to main().
type ExitCodeError struct {
	Code int
}

func (e *ExitCodeError) Error() string {
	return fmt.Sprintf("command exited with status %d", e.Code)
}

func wantJSONOrFlag(cmd *cobra.Command) bool {
	if wantJSON() {
		return true
	}
	b, _ := cmd.Flags().GetBool("json")
	return b
}

func writeJSONIndented(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func init() {
	vmCmd.AddCommand(
		NewLibvirtBuildCommand(),
		NewLibvirtStartCommand(),
		NewLibvirtStopCommand(),
		NewLibvirtRestartCommand(),
		NewLibvirtStatusCommand(),
		NewLibvirtWaitCommand(),
		NewLibvirtInstallCommand(),
		NewLibvirtViewCommand(),
		NewLibvirtRunCommand(),
		NewLibvirtDispCommand(),
		NewLibvirtShellCommand(),
		NewLibvirtTemplateCommand(),
		NewLibvirtDockerCommand(),
		NewLibvirtExportDockerfileCommand(),
		NewLibvirtInfoCommand(),
		NewLibvirtDoctorCommand(),
		NewLibvirtHostSetupCommand(),
	)
}
