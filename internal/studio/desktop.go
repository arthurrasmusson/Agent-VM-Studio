// SPDX-License-Identifier: Apache-2.0

package studio

import (
	"context"
	_ "embed"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

//go:embed shell.py
var desktopShellPy []byte

// LaunchDesktopOptions controls how the native NOCA Studio desktop window starts.
type LaunchDesktopOptions struct {
	URL      string
	Title    string
	Width    int
	Height   int
	WebOnly  bool
	Headless bool
}

// LaunchDesktopWindow opens the native GTK + WebKit desktop application (never Chrome).
// Use --web to open in the default browser or --headless for server-only mode.
func LaunchDesktopWindow(ctx context.Context, opts LaunchDesktopOptions) error {
	if opts.Headless {
		<-ctx.Done()
		return nil
	}
	if opts.Title == "" {
		opts.Title = "NOCA Studio"
	}
	if opts.Width <= 0 {
		opts.Width = 1560
	}
	if opts.Height <= 0 {
		opts.Height = 960
	}
	if opts.WebOnly {
		return openSystemBrowser(ctx, opts.URL)
	}
	if !hasDisplayEnv() {
		fmt.Fprintf(os.Stderr, "No DISPLAY/WAYLAND_DISPLAY detected; running server at %s (pass --headless to silence)\n", opts.URL)
		<-ctx.Done()
		return nil
	}
	return launchGTKWebKit(ctx, opts)
}

func hasDisplayEnv() bool {
	return strings.TrimSpace(os.Getenv("DISPLAY")) != "" || strings.TrimSpace(os.Getenv("WAYLAND_DISPLAY")) != ""
}

func launchGTKWebKit(ctx context.Context, opts LaunchDesktopOptions) error {
	py, err := exec.LookPath("python3")
	if err != nil {
		return fmt.Errorf("python3 required for native GTK desktop shell: %w", err)
	}
	scriptPath := filepath.Join(os.TempDir(), fmt.Sprintf("noca-studio-shell-%d.py", os.Getpid()))
	if err := os.WriteFile(scriptPath, desktopShellPy, 0o700); err != nil {
		return err
	}
	defer func() { _ = os.Remove(scriptPath) }()

	cmd := exec.CommandContext(ctx, py, scriptPath, opts.URL, opts.Title, strconv.Itoa(opts.Width), strconv.Itoa(opts.Height))
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func openSystemBrowser(ctx context.Context, url string) error {
	if p, err := exec.LookPath("xdg-open"); err == nil {
		_ = exec.Command(p, url).Start()
	}
	<-ctx.Done()
	return nil
}
