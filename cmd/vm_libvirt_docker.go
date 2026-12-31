// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/NVIDIA/NOCA/internal/libvirt"
)

// NewLibvirtDockerCommand constructs `docker import|export|move|images|ps|pull`.
func NewLibvirtDockerCommand() *cobra.Command {
	root := &cobra.Command{
		Use:   "docker",
		Short: "Docker image import/export and live container + volume migration helpers",
	}
	root.AddCommand(
		newDockerImportCmd(),
		newDockerExportCmd(),
		newDockerMoveCmd(),
		newDockerListCmd("images", "{{.Repository}}:{{.Tag}} {{.ID}} {{.Size}}"),
		newDockerListCmd("ps", "{{.ID}} {{.Names}} {{.Image}} {{.Status}}"),
		newDockerPullCmd(),
	)
	return root
}

func newDockerImportCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "import <image> <vm>",
		Short: "Copy a Docker image from the host into a Linux VM via virtio-fs",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			res, err := libvirt.ImportImage(args[1], args[0], mustGetString(cmd, "tag"))
			if err != nil {
				return err
			}
			if wantJSONOrFlag(cmd) {
				return writeJSONIndented(cmd.OutOrStdout(), res)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "imported %s into %s\n", args[0], args[1])
			return err
		},
	}
	c.Flags().String("tag", "", "Optional target tag inside the guest")
	c.Flags().Bool("json", false, "Output JSON")
	return c
}

func newDockerExportCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "export <vm> <image>",
		Short: "Copy a Docker image from a Linux VM back to the host via virtio-fs",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			res, err := libvirt.ExportImage(args[0], args[1], mustGetString(cmd, "tag"))
			if err != nil {
				return err
			}
			if wantJSONOrFlag(cmd) {
				return writeJSONIndented(cmd.OutOrStdout(), res)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "exported %s from %s\n", args[1], args[0])
			return err
		},
	}
	c.Flags().String("tag", "", "Optional target tag on the host")
	c.Flags().Bool("json", false, "Output JSON")
	return c
}

func newDockerMoveCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "move <service>",
		Short: "Live-migrate a Docker container and its named volumes between host and VMs",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			src := strings.TrimSpace(mustGetString(cmd, "from"))
			dst := strings.TrimSpace(mustGetString(cmd, "to"))
			if src == "" || dst == "" {
				return fmt.Errorf("--from and --to are required")
			}
			noVols, _ := cmd.Flags().GetBool("no-volumes")
			keepSrc, _ := cmd.Flags().GetBool("keep-source")
			keepVol, _ := cmd.Flags().GetBool("keep-volume")
			res, err := libvirt.MoveService(args[0], src, dst, libvirt.MoveServiceOptions{
				WithVolumes:        !noVols,
				KeepSource:         keepSrc,
				RemoveSourceVolume: !keepVol,
			})
			if err != nil {
				return err
			}
			if wantJSONOrFlag(cmd) {
				return writeJSONIndented(cmd.OutOrStdout(), res)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "moved %s: %s -> %s\n", args[0], src, dst)
			return err
		},
	}
	c.Flags().String("from", "", "Source endpoint ('host' or VM name)")
	c.Flags().String("to", "", "Destination endpoint ('host' or VM name)")
	c.Flags().Bool("no-volumes", false, "Skip migrating named volumes")
	c.Flags().Bool("keep-source", false, "Keep source container after migration")
	c.Flags().Bool("keep-volume", false, "Keep source named volumes after migration")
	c.Flags().Bool("json", false, "Output JSON")
	return c
}

func newDockerListCmd(action, format string) *cobra.Command {
	c := &cobra.Command{
		Use:   action + " [target]",
		Short: "List Docker " + action + " on host or inside a Linux VM",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runDockerList(cmd, args, action, format)
		},
	}
	c.Flags().Bool("json", false, "Output JSON")
	return c
}

func runDockerList(cmd *cobra.Command, args []string, action, format string) error {
	targetRef := "host"
	if len(args) > 0 && args[0] != "" {
		targetRef = args[0]
	}
	t, err := libvirt.OpenDockerTarget(targetRef, nil, nil)
	if err != nil {
		return err
	}
	defer t.Close()
	dockerArgs := []string{"images", "--format", format}
	if action == "ps" {
		dockerArgs = []string{"ps", "-a", "--format", format}
	}
	_, out, _, err := t.Docker(dockerArgs, true, 60*time.Second)
	if err != nil {
		return err
	}
	lines := splitNonEmptyLines(out)
	if wantJSONOrFlag(cmd) {
		return writeJSONIndented(cmd.OutOrStdout(), map[string]any{action: lines})
	}
	for _, l := range lines {
		_, _ = fmt.Fprintln(cmd.OutOrStdout(), l)
	}
	return nil
}

func splitNonEmptyLines(s string) []string {
	var lines []string
	for _, line := range strings.Split(strings.TrimSpace(s), "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			lines = append(lines, trimmed)
		}
	}
	return lines
}

func newDockerPullCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "pull <image> <vm>",
		Short: "Ensure a Docker image is present inside a Linux VM (via virtio-fs or pull)",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			v := libvirt.NewVirsh()
			meta, err := libvirt.LoadVM(args[1])
			if err != nil {
				return err
			}
			var client *libvirt.GuestClient
			if v.IsRunning(cmd.Context(), args[1]) {
				client = libvirt.NewGuestClient(meta.AgentSock)
				err = client.Connect(30 * time.Second)
			} else {
				client, err = libvirt.StartVM(cmd.Context(), v, args[1], true, 180*time.Second, true)
			}
			if err != nil {
				return err
			}
			defer client.Close()
			if err := libvirt.EnsureImageInGuest(client, meta, args[0]); err != nil {
				return err
			}
			if wantJSONOrFlag(cmd) {
				return writeJSONIndented(cmd.OutOrStdout(), map[string]any{"image": args[0], "vm": args[1], "available": true})
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "image %s ready in %s\n", args[0], args[1])
			return err
		},
	}
	c.Flags().Bool("json", false, "Output JSON")
	return c
}
