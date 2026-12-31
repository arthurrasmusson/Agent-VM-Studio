// SPDX-License-Identifier: Apache-2.0

// Command noca-studio launches the NOCA Studio desktop GUI IDE for multi-VM
// Looking Glass control, Computer-Use model prompting, OpenCode integration,
// and parallel AI agent swarms across libvirt/vmfe VMs and NOCA sandboxes.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/NVIDIA/NOCA/internal/buildinfo"
	"github.com/NVIDIA/NOCA/internal/studio"
	"github.com/spf13/cobra"
)

func main() {
	var (
		addr     string
		dbPath   string
		headless bool
		webOnly  bool
		width    int
		height   int
		prompt   string
		mode     string
		maxSteps int
	)

	root := &cobra.Command{
		Use:   "noca-studio",
		Short: "NOCA Studio — Multi-VM Looking Glass, Computer-Use & OpenCode Swarm IDE",
		Long: "NOCA Studio is a desktop GUI IDE built on Looking Glass, vmfe (libvirt), and NOCA.\n" +
			"View and control multiple VMs simultaneously, prompt multimodal Computer-Use models,\n" +
			"run OpenCode with live VM MCP tools, and orchestrate parallel AI agent swarms.",
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runStudioApp(cmd.Context(), appRunConfig{
				Addr: addr, DBPath: dbPath, Headless: headless, WebOnly: webOnly,
				Width: width, Height: height, Prompt: prompt, Mode: mode, MaxSteps: maxSteps,
			})
		},
	}

	root.Flags().StringVar(&addr, "addr", "127.0.0.1:7740", "Listen address for Studio backend (use 127.0.0.1:0 for ephemeral port)")
	root.Flags().StringVar(&dbPath, "db", "", "SQLite database path (default ~/.local/share/noca-studio/studio.db)")
	root.Flags().BoolVar(&headless, "headless", false, "Run backend HTTP/WS server only without opening a desktop window")
	root.Flags().BoolVar(&webOnly, "web", false, "Open NOCA Studio in the default web browser instead of the native window")
	root.Flags().IntVar(&width, "width", 1560, "Initial desktop window width")
	root.Flags().IntVar(&height, "height", 960, "Initial desktop window height")
	root.Flags().StringVar(&prompt, "prompt", "", "Optional initial AI prompt to start automatically on launch")
	root.Flags().StringVar(&mode, "mode", "computer-use", "Mode for --prompt (computer-use | opencode | swarm)")
	root.Flags().IntVar(&maxSteps, "max-steps", 80, "Maximum agent tool steps for --prompt (up to 120)")

	mcpCmd := &cobra.Command{
		Use:   "mcp",
		Short: "Run the NOCA Studio MCP server over stdio (for OpenCode, Claude, Codex)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := studio.NewStudio(studio.Options{DBPath: dbPath})
			if err != nil {
				return err
			}
			defer func() { _ = st.Close() }()
			return studio.ServeMCPStdio(cmd.Context(), st.Agent, st.Swarm)
		},
	}
	mcpCmd.Flags().StringVar(&dbPath, "db", "", "SQLite database path")

	verCmd := &cobra.Command{
		Use:   "version",
		Short: "Show NOCA Studio version",
		Run: func(_ *cobra.Command, _ []string) {
			fmt.Printf("noca-studio %s (%s %s)\n", buildinfo.Version, buildinfo.Commit, buildinfo.Date)
		},
	}

	root.AddCommand(mcpCmd, verCmd)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := root.ExecuteContext(ctx); err != nil {
		os.Exit(1)
	}
}

type appRunConfig struct {
	Addr     string
	DBPath   string
	Headless bool
	WebOnly  bool
	Width    int
	Height   int
	Prompt   string
	Mode     string
	MaxSteps int
}

func runStudioApp(ctx context.Context, cfg appRunConfig) error {
	st, err := studio.NewStudio(studio.Options{DBPath: cfg.DBPath})
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	url, err := st.ListenAndStart(cfg.Addr)
	if err != nil {
		if cfg.Addr == "127.0.0.1:7740" {
			url, err = st.ListenAndStart("127.0.0.1:0")
		}
		if err != nil {
			return err
		}
	}
	if cfg.Prompt != "" {
		if sess, _, err := st.Agent.StartPrompt(ctx, studio.PromptRequest{
			Prompt:        cfg.Prompt,
			Mode:          cfg.Mode,
			AttachScreens: false,
			MaxSteps:      cfg.MaxSteps,
		}); err == nil {
			st.BootstrapSessionID = sess.ID
			fmt.Fprintf(os.Stderr, "Started initial prompt session %s\n", sess.ID)
		}
	}
	fmt.Fprintf(os.Stderr, "NOCA Studio listening at %s\n", url)
	return studio.LaunchDesktopWindow(ctx, studio.LaunchDesktopOptions{
		URL:      url,
		Title:    "NOCA Studio",
		Width:    cfg.Width,
		Height:   cfg.Height,
		WebOnly:  cfg.WebOnly,
		Headless: cfg.Headless,
	})
}
