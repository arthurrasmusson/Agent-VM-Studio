// SPDX-License-Identifier: Apache-2.0

package studio

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/NVIDIA/NOCA/internal/libvirt"
)

// ViewerGeometry defines optional X11 docked placement for a Looking Glass client.
type ViewerGeometry struct {
	Docked     bool `json:"docked"`
	X          int  `json:"x"`
	Y          int  `json:"y"`
	Width      int  `json:"width"`
	Height     int  `json:"height"`
	Fullscreen bool `json:"fullscreen"`
}

// ActiveViewer describes one running Looking Glass or SPICE viewer process.
type ActiveViewer struct {
	VM       string         `json:"vm"`
	Kind     string         `json:"kind"` // looking-glass | spice
	PID      int            `json:"pid"`
	Title    string         `json:"title"`
	Command  []string       `json:"command"`
	Geometry ViewerGeometry `json:"geometry"`
	Started  int64          `json:"started_at"`
}

type viewerProc struct {
	info ActiveViewer
	cmd  *exec.Cmd
}

// ViewerManager manages native Looking Glass and SPICE viewer windows per VM.
type ViewerManager struct {
	Virsh *libvirt.Virsh

	mu    sync.Mutex
	procs map[string]*viewerProc
}

// NewViewerManager constructs a ViewerManager.
func NewViewerManager(v *libvirt.Virsh) *ViewerManager {
	if v == nil {
		v = libvirt.NewVirsh()
	}
	return &ViewerManager{Virsh: v, procs: map[string]*viewerProc{}}
}

// ListActive returns all currently running viewer processes.
func (vm *ViewerManager) ListActive() []ActiveViewer {
	vm.mu.Lock()
	defer vm.mu.Unlock()
	out := make([]ActiveViewer, 0, len(vm.procs))
	for _, p := range vm.procs {
		out = append(out, p.info)
	}
	return out
}

// Launch starts Looking Glass (or SPICE fallback) for a running VM.
func (vm *ViewerManager) Launch(ctx context.Context, name string, preferLG bool, geom ViewerGeometry) (ActiveViewer, error) {
	vm.Stop(name)
	meta, err := libvirt.LoadVM(name)
	if err != nil {
		return ActiveViewer{}, err
	}
	if !vm.Virsh.IsRunning(ctx, name) {
		return ActiveViewer{}, fmt.Errorf("VM %q is not running", name)
	}
	title := "noca-studio-lg:" + name
	kind, argv, err := vm.buildViewerArgv(ctx, meta, preferLG, title, geom)
	if err != nil {
		return ActiveViewer{}, err
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = os.Environ()
	if err := cmd.Start(); err != nil {
		return ActiveViewer{}, fmt.Errorf("launch %s: %w", argv[0], err)
	}
	info := ActiveViewer{
		VM:       name,
		Kind:     kind,
		PID:      cmd.Process.Pid,
		Title:    title,
		Command:  argv,
		Geometry: geom,
		Started:  time.Now().UnixMilli(),
	}
	vp := &viewerProc{info: info, cmd: cmd}
	vm.mu.Lock()
	vm.procs[name] = vp
	vm.mu.Unlock()

	go func() {
		_ = cmd.Wait()
		vm.mu.Lock()
		if cur, ok := vm.procs[name]; ok && cur == vp {
			delete(vm.procs, name)
		}
		vm.mu.Unlock()
	}()
	return info, nil
}

// Reposition moves/resizes a docked Looking Glass X11 window via xdotool when available.
func (vm *ViewerManager) Reposition(ctx context.Context, name string, geom ViewerGeometry) error {
	vm.mu.Lock()
	vp, ok := vm.procs[name]
	if ok {
		vp.info.Geometry = geom
	}
	vm.mu.Unlock()
	if !ok {
		return nil
	}
	if _, err := exec.LookPath("xdotool"); err != nil {
		return nil
	}
	out, err := exec.CommandContext(ctx, "xdotool", "search", "--name", vp.info.Title).Output()
	if err != nil {
		return nil
	}
	winID := strings.TrimSpace(strings.Split(strings.TrimSpace(string(out)), "\n")[0])
	if winID == "" {
		return nil
	}
	if geom.Width > 0 && geom.Height > 0 {
		_ = exec.CommandContext(ctx, "xdotool", "windowsize", winID, strconv.Itoa(geom.Width), strconv.Itoa(geom.Height)).Run()
	}
	_ = exec.CommandContext(ctx, "xdotool", "windowmove", winID, strconv.Itoa(geom.X), strconv.Itoa(geom.Y)).Run()
	return nil
}

// Stop terminates an active viewer for name, if any.
func (vm *ViewerManager) Stop(name string) {
	vm.mu.Lock()
	vp, ok := vm.procs[name]
	delete(vm.procs, name)
	vm.mu.Unlock()
	if ok && vp.cmd != nil && vp.cmd.Process != nil {
		_ = vp.cmd.Process.Kill()
	}
}

// StopAll terminates every viewer launched by NOCA Studio.
func (vm *ViewerManager) StopAll() {
	vm.mu.Lock()
	all := make([]*viewerProc, 0, len(vm.procs))
	for _, vp := range vm.procs {
		all = append(all, vp)
	}
	vm.procs = map[string]*viewerProc{}
	vm.mu.Unlock()
	for _, vp := range all {
		if vp.cmd != nil && vp.cmd.Process != nil {
			_ = vp.cmd.Process.Kill()
		}
	}
}

func (vm *ViewerManager) buildViewerArgv(ctx context.Context, meta libvirt.VMMeta, preferLG bool, title string, geom ViewerGeometry) (string, []string, error) {
	lgBin := firstNonEmptyStr(os.Getenv("VMFE_LOOKING_GLASS_BIN"), "looking-glass-client")
	_, hasLG := exec.LookPath(lgBin)
	hasKVMFR := meta.KVMFRName != "" && fileExistsPath(filepath.Join("/dev/shm", meta.KVMFRName))
	if (preferLG || meta.Spec.Display == "looking-glass") && hasLG == nil && hasKVMFR {
		return "looking-glass", lookingGlassArgs(ctx, vm.Virsh, meta, lgBin, title, geom), nil
	}
	argv, err := libvirt.ViewerCommand(ctx, vm.Virsh, meta, geom.Fullscreen)
	if err != nil {
		return "", nil, err
	}
	kind := "spice"
	if strings.Contains(filepath.Base(argv[0]), "looking-glass") {
		kind = "looking-glass"
	}
	return kind, argv, nil
}

func lookingGlassArgs(ctx context.Context, v *libvirt.Virsh, meta libvirt.VMMeta, bin, title string, geom ViewerGeometry) []string {
	shm := filepath.Join("/dev/shm", meta.KVMFRName)
	port := meta.SPICEPort
	if port <= 0 {
		port = v.SPICEPort(ctx, meta.Name)
	}
	if port <= 0 {
		port = 5900
	}
	argv := []string{
		bin,
		"-f", shm,
		"lgmp:shmDevice=" + shm,
		"lgmp:allowDMA=no",
		"-c", "127.0.0.1",
		"-p", strconv.Itoa(port),
		"-m", "97",
		"win:title=" + title,
		"win:quickSplash=yes",
		"win:disableWaitingMessage=yes",
		"input:captureOnFocus=yes",
		"input:captureOnStart=no",
		"input:grabKeyboard=yes",
		"spice:input=yes",
		"spice:audio=yes",
		"spice:usbAudio=yes",
	}
	if geom.Docked && geom.Width > 0 && geom.Height > 0 {
		argv = append(argv,
			"win:borderless=yes",
			"win:autoResize=no",
			fmt.Sprintf("win:position=%dx%d", geom.X, geom.Y),
			fmt.Sprintf("win:size=%dx%d", geom.Width, geom.Height),
		)
	} else {
		argv = append(argv, "-a", "yes")
		if geom.Fullscreen {
			argv = append(argv, "-F")
		}
	}
	return argv
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func fileExistsPath(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}
