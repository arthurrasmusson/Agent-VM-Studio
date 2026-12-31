// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/NVIDIA/NOCA/internal/studio"
	"github.com/spf13/cobra"
)

var (
	studioAddr     string
	studioDBPath   string
	studioHeadless bool
	studioWebOnly  bool
)

var studioCmd = &cobra.Command{
	Use:   "studio",
	Short: "Launch NOCA Studio desktop GUI IDE for multi-VM Looking Glass and AI agent swarms",
	RunE: func(_ *cobra.Command, _ []string) error {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		st, err := studio.NewStudio(studio.Options{DBPath: studioDBPath})
		if err != nil {
			return err
		}
		defer func() { _ = st.Close() }()
		url, err := st.ListenAndStart(studioAddr)
		if err != nil && studioAddr == "127.0.0.1:7740" {
			url, err = st.ListenAndStart("127.0.0.1:0")
		}
		if err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "NOCA Studio listening at %s\n", url)
		return studio.LaunchDesktopWindow(ctx, studio.LaunchDesktopOptions{
			URL:      url,
			Title:    "NOCA Studio",
			WebOnly:  studioWebOnly,
			Headless: studioHeadless,
		})
	},
}

var studioMCPCmd = &cobra.Command{
	Use:   "mcp",
	Short: "Run the NOCA Studio MCP server over stdio for OpenCode/Claude/Codex",
	RunE: func(_ *cobra.Command, _ []string) error {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		st, err := studio.NewStudio(studio.Options{DBPath: studioDBPath})
		if err != nil {
			return err
		}
		defer func() { _ = st.Close() }()
		return studio.ServeMCPStdio(ctx, st.Agent, st.Swarm)
	},
}

func init() {
	studioCmd.Flags().StringVar(&studioAddr, "addr", "127.0.0.1:7740", "Listen address for Studio backend")
	studioCmd.Flags().StringVar(&studioDBPath, "db", "", "SQLite database path")
	studioCmd.Flags().BoolVar(&studioHeadless, "headless", false, "Run backend HTTP/WS server without opening a GUI window")
	studioCmd.Flags().BoolVar(&studioWebOnly, "web", false, "Open Studio in default web browser")
	studioMCPCmd.Flags().StringVar(&studioDBPath, "db", "", "SQLite database path")
	studioCmd.AddCommand(studioMCPCmd)
	rootCmd.AddCommand(studioCmd)
}
