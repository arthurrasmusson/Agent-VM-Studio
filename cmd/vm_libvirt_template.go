// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/NVIDIA/NOCA/internal/libvirt"
)

// NewLibvirtTemplateCommand constructs `template ls|mark|create|clone|rm`.
func NewLibvirtTemplateCommand() *cobra.Command {
	root := &cobra.Command{
		Use:   "template",
		Short: "Manage Qubes-style read-only TemplateVMs for instant CoW clones",
	}
	root.AddCommand(
		newTemplateListCmd(),
		newTemplateMarkCmd(),
		newTemplateCreateCmd(),
		newTemplateCloneCmd(),
		newTemplateDeleteCmd(),
	)
	return root
}

func newTemplateListCmd() *cobra.Command {
	c := &cobra.Command{
		Use:     "ls",
		Aliases: []string{"list"},
		Short:   "List stored TemplateVMs",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			tpls := libvirt.ListTemplates()
			if wantJSONOrFlag(cmd) {
				return writeJSONIndented(cmd.OutOrStdout(), tpls)
			}
			if len(tpls) == 0 {
				_, err := fmt.Fprintln(cmd.OutOrStdout(), "no templates (run `vmfe template create <name> -f VMfile`)")
				return err
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%-24s %-8s %-10s %s\n", "NAME", "OS", "SIZE", "SOURCE")
			for _, t := range tpls {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%-24s %-8s %-10s %s\n",
					t.Name, t.OS, fmt.Sprintf("%.1fM", float64(t.SizeBytes)/(1024*1024)), dashIfEmpty(t.SourceVM))
			}
			return nil
		},
	}
	c.Flags().Bool("json", false, "Output JSON")
	return c
}

func newTemplateMarkCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "mark <vm> <template>",
		Short: "Convert a stopped VM into an immutable read-only TemplateVM",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			tpl, err := libvirt.MarkTemplate(cmd.Context(), libvirt.NewVirsh(), args[0], args[1])
			if err != nil {
				return err
			}
			removeLibvirtFromNOCAStore(args[0])
			if wantJSONOrFlag(cmd) {
				return writeJSONIndented(cmd.OutOrStdout(), tpl)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "stored template %s (%s)\n", tpl.Name, tpl.Disk)
			return err
		},
	}
	c.Flags().Bool("json", false, "Output JSON")
	return c
}

func newTemplateCreateCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "create <template>",
		Short: "Build a VMfile directly into a TemplateVM",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			spec, err := loadVMSpecFromFlags(cmd, nil)
			if err != nil {
				return err
			}
			vmName := strings.TrimSpace(mustGetString(cmd, "vm-name"))
			if vmName == "" {
				vmName = args[0] + "-build"
			}
			spec.Name = vmName
			if iso := strings.TrimSpace(mustGetString(cmd, "iso")); iso != "" {
				spec.ISO = iso
			}
			timeoutSec, _ := cmd.Flags().GetFloat64("timeout")
			force, _ := cmd.Flags().GetBool("force")
			install, _ := cmd.Flags().GetBool("install")
			_, err = libvirt.BuildVM(cmd.Context(), libvirt.NewVirsh(), spec, libvirt.BuildOptions{
				Name:           vmName,
				BaseImage:      strings.TrimSpace(mustGetString(cmd, "base-image")),
				ISO:            strings.TrimSpace(mustGetString(cmd, "iso")),
				VirtioWin:      strings.TrimSpace(mustGetString(cmd, "virtio-win")),
				TemplateOut:    args[0],
				Force:          force,
				Install:        install,
				FetchArtifacts: true,
				Timeout:        time.Duration(timeoutSec * float64(time.Second)),
			})
			if err != nil {
				return err
			}
			if wantJSONOrFlag(cmd) {
				return writeJSONIndented(cmd.OutOrStdout(), map[string]any{"template": args[0], "source_vm": vmName})
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "created template %s\n", args[0])
			return err
		},
	}
	c.Flags().StringP("file", "f", ".", "VMfile path or directory")
	c.Flags().String("vm-name", "", "Temporary build VM name")
	c.Flags().String("base-image", "", "Local Linux cloud image path or URL")
	c.Flags().String("iso", "", "Installer ISO path")
	c.Flags().String("virtio-win", "", "virtio-win.iso path")
	c.Flags().Bool("install", false, "Start unattended Windows install immediately")
	c.Flags().Bool("force", false, "Replace an existing build VM")
	c.Flags().Float64("timeout", 1200, "Build timeout in seconds")
	c.Flags().Bool("json", false, "Output JSON")
	return c
}

func newTemplateCloneCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "clone <template> <name>",
		Short: "Create a persistent AppVM CoW clone from a TemplateVM",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			v := libvirt.NewVirsh()
			meta, err := libvirt.CloneTemplate(cmd.Context(), v, args[0], args[1], nil, nil)
			if err != nil {
				return err
			}
			startAfter, _ := cmd.Flags().GetBool("start")
			if startAfter {
				client, err := libvirt.StartVM(cmd.Context(), v, args[1], true, 180*time.Second, true)
				if err != nil {
					return err
				}
				if client != nil {
					client.Close()
				}
				meta, _ = libvirt.LoadVM(args[1])
			}
			syncLibvirtToNOCAStore(cmd.Context(), v, meta)
			if wantJSONOrFlag(cmd) {
				return writeJSONIndented(cmd.OutOrStdout(), map[string]any{"template": args[0], "name": args[1], "started": startAfter})
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "cloned template %s -> %s\n", args[0], args[1])
			return err
		},
	}
	c.Flags().Bool("start", false, "Start the cloned AppVM immediately")
	c.Flags().Bool("json", false, "Output JSON")
	return c
}

func newTemplateDeleteCmd() *cobra.Command {
	c := &cobra.Command{
		Use:     "rm <name>",
		Aliases: []string{"delete", "remove"},
		Short:   "Delete a TemplateVM",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			force, _ := cmd.Flags().GetBool("force")
			if err := libvirt.DeleteTemplate(cmd.Context(), libvirt.NewVirsh(), args[0], force); err != nil {
				return err
			}
			if wantJSONOrFlag(cmd) {
				return writeJSONIndented(cmd.OutOrStdout(), map[string]any{"template": args[0], "deleted": true})
			}
			_, err := fmt.Fprintf(cmd.OutOrStdout(), "deleted template %s\n", args[0])
			return err
		},
	}
	c.Flags().Bool("force", false, "Delete even if AppVMs reference this template")
	c.Flags().Bool("json", false, "Output JSON")
	return c
}
