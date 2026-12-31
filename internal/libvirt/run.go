// SPDX-License-Identifier: Apache-2.0

package libvirt

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const maxStreamFileBytes = 32 * 1024 * 1024

// RunOptions configures program execution via RunVM or RunDisposable.
type RunOptions struct {
	GUI          bool
	Fullscreen   bool
	Shell        bool
	Timeout      time.Duration
	StartTimeout time.Duration
	Env          map[string]string
	Cwd          string
	ShareDirs    []string
	NoShare      bool
	Stdout       io.Writer
	Stderr       io.Writer
}

func winPathJoin(base, rel string) string {
	return strings.TrimRight(base, `\/`) + `\` + strings.ReplaceAll(rel, "/", `\`)
}

// MapHostPath translates a host path under a configured virtio-fs share into its guest path.
func MapHostPath(arg string, meta VMMeta) (string, bool) {
	p := ExpandPath(arg)
	if !filepath.IsAbs(p) && !strings.HasPrefix(arg, "./") && !strings.HasPrefix(arg, "../") && !strings.HasPrefix(arg, "~") {
		if abs, err := filepath.Abs(arg); err == nil {
			p = abs
		}
	}
	if _, err := os.Stat(p); err != nil {
		return "", false
	}
	resolved, err := filepath.EvalSymlinks(p)
	if err != nil {
		resolved = p
	}
	for _, sh := range meta.Shares {
		if mapped, ok := mapUnderShare(resolved, sh, meta.Spec.EffectiveOS() == "windows"); ok {
			return mapped, true
		}
	}
	return "", false
}

func mapUnderShare(resolvedPath string, sh ShareMount, win bool) (string, bool) {
	shareRoot, err := filepath.EvalSymlinks(sh.HostDir)
	if err != nil {
		shareRoot = sh.HostDir
	}
	rel, err := filepath.Rel(shareRoot, resolvedPath)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	if rel == "." {
		return sh.GuestPath, true
	}
	if win {
		return winPathJoin(sh.GuestPath, filepath.ToSlash(rel)), true
	}
	return strings.TrimRight(sh.GuestPath, "/") + "/" + filepath.ToSlash(rel), true
}

// TranslateArgv maps host paths under virtio-fs shares and streams small local files to guest temp.
func TranslateArgv(client *GuestClient, meta VMMeta, argv []string) ([]string, error) {
	win := meta.Spec.EffectiveOS() == "windows"
	out := make([]string, 0, len(argv))
	for _, arg := range argv {
		if mapped, ok := MapHostPath(arg, meta); ok {
			out = append(out, mapped)
			continue
		}
		translated, ok, err := maybeStreamHostFile(client, arg, win)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, translated)
			continue
		}
		out = append(out, arg)
	}
	return out, nil
}

func maybeStreamHostFile(client *GuestClient, arg string, win bool) (string, bool, error) {
	if !strings.Contains(arg, "/") && !strings.HasPrefix(arg, ".") && !strings.HasPrefix(arg, "~") {
		return "", false, nil
	}
	p := ExpandPath(arg)
	info, err := os.Stat(p)
	if err != nil {
		return "", false, nil
	}
	if info.IsDir() {
		return "", false, fmt.Errorf("%q is a host directory not covered by a virtio-fs share; use --share <dir> or `# vmfe: share <dir>`", arg)
	}
	if info.Size() > maxStreamFileBytes {
		return "", false, fmt.Errorf("%q is too large to stream without a virtio-fs share; add --share <dir>", arg)
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return "", false, err
	}
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])[:10]
	target := fmt.Sprintf("/tmp/vmfe-run-%s/%s", digest, filepath.Base(p))
	mode := 0o644
	if info.Mode()&0o111 != 0 {
		mode = 0o755
	}
	if win {
		target = fmt.Sprintf("C:/Windows/Temp/vmfe-run-%s/%s", digest, filepath.Base(p))
		mode = 0
	}
	if err := client.WriteFile(target, data, mode); err != nil {
		return "", false, err
	}
	if win {
		return strings.ReplaceAll(target, "/", `\`), true, nil
	}
	return target, true, nil
}

// ViewerCommand builds the Looking Glass or SPICE/VNC viewer command line for a VM.
func ViewerCommand(ctx context.Context, v *Virsh, meta VMMeta, fullscreen bool) ([]string, error) {
	if v == nil {
		v = NewVirsh()
	}
	win := meta.Spec.EffectiveOS() == "windows"
	display := firstNonEmpty(meta.Spec.Display, "spice")
	override := strings.TrimSpace(os.Getenv("VMFE_VIEWER_BIN"))
	if win && display == "looking-glass" {
		return lookingGlassViewerCmd(ctx, v, meta, override, fullscreen), nil
	}
	if display == "spice" || display == "looking-glass" {
		return spiceViewerCmd(ctx, v, meta, override)
	}
	if display == "vnc" {
		if _, err := exec.LookPath("virt-viewer"); err == nil {
			return []string{"virt-viewer", "--connect", v.uri(), "--wait", meta.Name}, nil
		}
	}
	return nil, fmt.Errorf("VM display is disabled (set `# vmfe: display spice` or looking-glass)")
}

func lookingGlassViewerCmd(ctx context.Context, v *Virsh, meta VMMeta, override string, fullscreen bool) []string {
	bin := firstNonEmpty(override, firstNonEmpty(os.Getenv("VMFE_LOOKING_GLASS_BIN"), "looking-glass-client"))
	shm := filepath.Join("/dev/shm", firstNonEmpty(meta.KVMFRName, "vmfe-kvmfr-"+meta.Name))
	port := meta.SPICEPort
	if port <= 0 {
		port = v.SPICEPort(ctx, meta.Name)
	}
	if port <= 0 {
		port = 5900
	}
	cmd := []string{bin, "-f", shm, "-c", "127.0.0.1", "-p", strconv.Itoa(port), "-a", "yes", "-m", "58",
		"spice:audio=yes", "spice:usbAudio=yes"}
	if fullscreen {
		cmd = append(cmd, "-F")
	}
	return cmd
}

func spiceViewerCmd(ctx context.Context, v *Virsh, meta VMMeta, override string) ([]string, error) {
	port := meta.SPICEPort
	if port <= 0 {
		port = v.SPICEPort(ctx, meta.Name)
	}
	if override != "" {
		p := port
		if p <= 0 {
			p = 5900
		}
		return []string{override, fmt.Sprintf("spice://127.0.0.1:%d", p)}, nil
	}
	if _, err := exec.LookPath("virt-viewer"); err == nil {
		return []string{"virt-viewer", "--connect", v.uri(), "--wait", meta.Name}, nil
	}
	if _, err := exec.LookPath("remote-viewer"); err == nil && port > 0 {
		return []string{"remote-viewer", fmt.Sprintf("spice://127.0.0.1:%d", port)}, nil
	}
	return nil, fmt.Errorf("no SPICE viewer found (install virt-viewer)")
}

// LaunchViewer starts the VM's display viewer process.
func LaunchViewer(ctx context.Context, v *Virsh, meta VMMeta, fullscreen bool) (*exec.Cmd, error) {
	argv, err := ViewerCommand(ctx, v, meta, fullscreen)
	if err != nil {
		return nil, err
	}
	if _, err := exec.LookPath(argv[0]); err != nil && !fileExists(argv[0]) {
		return nil, fmt.Errorf("viewer binary %q not found; run `vmfe host-setup` or install virt-viewer", argv[0])
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return cmd, nil
}

// RunOnClient executes argv over an open GuestClient, optionally coupling a GUI viewer.
func RunOnClient(ctx context.Context, v *Virsh, client *GuestClient, meta VMMeta, argv []string, opts RunOptions) (int, error) {
	if len(argv) == 0 {
		return 1, fmt.Errorf("no program specified (pass -- <program> [args...])")
	}
	execArgv, command, err := prepareExecArgs(client, meta, argv, opts.Shell)
	if err != nil {
		return 1, err
	}
	timeoutMS := int(opts.Timeout / time.Millisecond)
	if opts.GUI {
		return runGUIProcess(ctx, v, client, meta, execArgv, command, timeoutMS, opts)
	}
	stdout, stderr := opts.Stdout, opts.Stderr
	if stdout == nil {
		stdout = os.Stdout
	}
	if stderr == nil {
		stderr = os.Stderr
	}
	res, err := client.Exec(ExecOptions{
		Argv: execArgv, Command: command, Stream: true, Env: opts.Env, Cwd: opts.Cwd, TimeoutMS: timeoutMS,
		OnEvent: func(ev ExecEvent) {
			if ev.Stream == "stdout" {
				_, _ = stdout.Write(ev.RawBytes())
			} else {
				_, _ = stderr.Write(ev.RawBytes())
			}
		},
	})
	if err != nil {
		return 1, err
	}
	return res.ExitCode, nil
}

func prepareExecArgs(client *GuestClient, meta VMMeta, argv []string, shell bool) ([]string, string, error) {
	if shell {
		if meta.Spec.EffectiveOS() == "windows" {
			return nil, strings.Join(argv, " "), nil
		}
		quoted := make([]string, len(argv))
		for i, a := range argv {
			quoted[i] = ShellQuote(a)
		}
		return nil, strings.Join(quoted, " "), nil
	}
	translated, err := TranslateArgv(client, meta, argv)
	return translated, "", err
}

func runGUIProcess(ctx context.Context, v *Virsh, client *GuestClient, meta VMMeta, execArgv []string, command string, timeoutMS int, opts RunOptions) (int, error) {
	viewer, err := LaunchViewer(ctx, v, meta, opts.Fullscreen)
	if err != nil {
		return 1, err
	}
	viewerDone := make(chan struct{})
	go func() {
		_ = viewer.Wait()
		close(viewerDone)
	}()
	defer stopViewerProcess(viewer, viewerDone)

	res, err := client.Exec(ExecOptions{
		Argv: execArgv, Command: command, GUI: true, Detach: true, Env: opts.Env, Cwd: opts.Cwd, TimeoutMS: timeoutMS,
	})
	if err != nil {
		return 1, err
	}
	if res.PID <= 0 {
		return 1, fmt.Errorf("guest did not return a PID for GUI program")
	}
	return superviseGUILoop(ctx, client, res.PID, timeoutMS, viewer, viewerDone), nil
}

func superviseGUILoop(ctx context.Context, client *GuestClient, pid, timeoutMS int, viewer *exec.Cmd, viewerDone <-chan struct{}) int {
	start := time.Now()
	for {
		if ctx != nil && ctx.Err() != nil {
			_ = client.KillPID(pid)
			return 130
		}
		select {
		case <-viewerDone:
			_ = client.KillPID(pid)
			return 0
		default:
		}
		if timeoutMS > 0 && time.Since(start) > time.Duration(timeoutMS)*time.Millisecond {
			_ = client.KillPID(pid)
			return 0
		}
		st, err := client.WaitPID(pid, 400)
		if err != nil || st.Exited {
			stopViewerProcess(viewer, viewerDone)
			return st.ExitCode
		}
	}
}

func stopViewerProcess(viewer *exec.Cmd, done <-chan struct{}) {
	if viewer == nil || viewer.Process == nil {
		return
	}
	select {
	case <-done:
		return
	default:
	}
	_ = viewer.Process.Signal(os.Interrupt)
	select {
	case <-done:
		return
	case <-time.After(3 * time.Second):
		_ = viewer.Process.Kill()
		<-done
	}
}

// RunVM runs argv in an existing VM (starting it if needed).
func RunVM(ctx context.Context, v *Virsh, vmName string, argv []string, opts RunOptions) (int, error) {
	if v == nil {
		v = NewVirsh()
	}
	meta, err := LoadVM(vmName)
	if err != nil {
		return 1, err
	}
	argv, opts.Shell, err = resolveDefaultArgv(meta.Spec, argv, opts.Shell, fmt.Sprintf("VM %q", vmName))
	if err != nil {
		return 1, err
	}
	client, err := openRunningVMClient(ctx, v, vmName, meta, opts.StartTimeout)
	if err != nil {
		return 1, err
	}
	defer client.Close()
	return RunOnClient(ctx, v, client, meta, argv, opts)
}

func openRunningVMClient(ctx context.Context, v *Virsh, vmName string, meta VMMeta, startTimeout time.Duration) (*GuestClient, error) {
	if v.IsRunning(ctx, vmName) && fileExists(meta.AgentSock) {
		c := NewGuestClient(meta.AgentSock)
		if err := c.Connect(30 * time.Second); err != nil {
			return nil, err
		}
		return c, nil
	}
	if startTimeout <= 0 {
		startTimeout = 3 * time.Minute
	}
	return StartVM(ctx, v, vmName, true, startTimeout, true)
}

// RunDisposable boots a transient disposable VM from template, executes argv, and destroys it.
func RunDisposable(ctx context.Context, v *Virsh, template string, argv []string, opts RunOptions) (int, error) {
	if v == nil {
		v = NewVirsh()
	}
	tpl, err := LoadTemplate(template)
	if err != nil {
		return 1, err
	}
	argv, opts.Shell, err = resolveDefaultArgv(tpl.Spec, argv, opts.Shell, fmt.Sprintf("template %q", template))
	if err != nil {
		return 1, err
	}
	handle, err := CreateDisposable(ctx, v, template, DisposableOptions{
		ShareDirs: opts.ShareDirs,
		NoShare:   opts.NoShare || len(opts.ShareDirs) == 0,
		Start:     true,
		Timeout:   opts.StartTimeout,
	})
	if err != nil {
		return 1, err
	}
	defer CleanupDisposable(ctx, v, handle, true)
	return RunOnClient(ctx, v, handle.Client, handle.Meta, argv, opts)
}

func resolveDefaultArgv(spec VMSpec, argv []string, shell bool, label string) ([]string, bool, error) {
	if len(argv) > 0 {
		return argv, shell, nil
	}
	def := spec.DefaultCommand()
	if def.Empty() {
		return nil, shell, fmt.Errorf("%s has no CMD/ENTRYPOINT; pass -- <program> [args...]", label)
	}
	if len(def.Argv) > 0 {
		return def.Argv, shell, nil
	}
	return []string{def.Shell}, true, nil
}

// ParseEnvList parses KEY=VALUE flags into a map.
func ParseEnvList(items []string) (map[string]string, error) {
	if len(items) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(items))
	for _, item := range items {
		k, v, ok := strings.Cut(item, "=")
		if !ok {
			return nil, fmt.Errorf("invalid --env %q (use KEY=VALUE)", item)
		}
		out[k] = v
	}
	return out, nil
}
