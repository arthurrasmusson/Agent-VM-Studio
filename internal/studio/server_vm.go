// SPDX-License-Identifier: Apache-2.0

package studio

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/NVIDIA/NOCA/internal/libvirt"
)

func (st *Studio) registerVMRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/overview", st.handleOverview)
	mux.HandleFunc("GET /api/vms", st.handleListVMs)
	mux.HandleFunc("POST /api/vms/build", st.handleBuildVM)
	mux.HandleFunc("POST /api/vms/spawn", st.handleSpawnDisposable)
	mux.HandleFunc("POST /api/vms/{name}/start", st.handleStartVM)
	mux.HandleFunc("POST /api/vms/{name}/stop", st.handleStopVM)
	mux.HandleFunc("POST /api/vms/{name}/restart", st.handleRestartVM)
	mux.HandleFunc("POST /api/vms/{name}/rm", st.handleRemoveVM)
	mux.HandleFunc("GET /api/vms/{name}/frame", st.handleVMFrame)
	mux.HandleFunc("POST /api/vms/{name}/input", st.handleVMInput)
	mux.HandleFunc("POST /api/vms/{name}/viewer", st.handleVMViewer)
	mux.HandleFunc("POST /api/vms/{name}/exec", st.handleVMExec)
	mux.HandleFunc("GET /api/vms/{name}/files", st.handleVMListFiles)
	mux.HandleFunc("GET /api/vms/{name}/file", st.handleVMReadFile)
	mux.HandleFunc("POST /api/vms/{name}/file", st.handleVMWriteFile)
	mux.HandleFunc("GET /api/vmfiles", st.handleListVMfiles)
	mux.HandleFunc("GET /api/media", st.handleListMedia)
	mux.HandleFunc("POST /api/host/vgsp", st.handleHostVGSP)
	mux.HandleFunc("POST /api/templates/mark", st.handleTemplateMark)
	mux.HandleFunc("POST /api/templates/clone", st.handleTemplateClone)
	mux.HandleFunc("POST /api/templates/rm", st.handleTemplateRemove)
}

func (st *Studio) handleOverview(w http.ResponseWriter, r *http.Request) {
	ov := st.Fleet.Overview(r.Context())
	ov.BootstrapSessionID = st.BootstrapSessionID
	writeJSONResp(w, http.StatusOK, ov)
}

func (st *Studio) handleListVMs(w http.ResponseWriter, r *http.Request) {
	writeJSONResp(w, http.StatusOK, map[string]any{"vms": st.Fleet.ListVMs(r.Context())})
}

func (st *Studio) handleBuildVM(w http.ResponseWriter, r *http.Request) {
	var body struct {
		VMfile        string `json:"vmfile"`
		Name          string `json:"name"`
		BaseImage     string `json:"base_image"`
		ISO           string `json:"iso"`
		GPU           string `json:"gpu"`
		Driver        string `json:"driver"`
		DriverVersion string `json:"driver_version"`
		Desktop       string `json:"desktop"`
		Start         bool   `json:"start"`
		Force         bool   `json:"force"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeErrResp(w, http.StatusBadRequest, err)
		return
	}
	tmpFile, err := os.CreateTemp("", "noca-studio-vmfile-*")
	if err != nil {
		writeErrResp(w, http.StatusInternalServerError, err)
		return
	}
	tmpPath := tmpFile.Name()
	_, _ = tmpFile.WriteString(body.VMfile)
	_ = tmpFile.Close()
	defer func() { _ = os.Remove(tmpPath) }()

	spec, err := libvirt.ParseVMfile(tmpPath)
	if err != nil {
		writeErrResp(w, http.StatusBadRequest, err)
		return
	}
	applyHTTPBuildOverrides(&spec, body.Name, body.GPU, body.Driver, body.DriverVersion, body.Desktop)
	if body.BaseImage == "" && spec.EffectiveOS() == "linux" && strings.Contains(strings.ToLower(spec.Image), "ubuntu") {
		body.BaseImage = FindLocalUbuntuCloudImage()
	}
	if body.ISO == "" && spec.EffectiveOS() == "windows" {
		body.ISO = FindLocalWindowsISO()
	}
	go st.runAsyncBuild(spec, body.BaseImage, body.ISO, body.Start, body.Force)
	writeJSONResp(w, http.StatusAccepted, map[string]any{"ok": true, "name": spec.Name, "status": "building"})
}

func applyHTTPBuildOverrides(spec *libvirt.VMSpec, name, gpu, driver, driverVer, desktop string) {
	if name != "" {
		spec.Name = name
	}
	if gpu != "" {
		if strings.EqualFold(gpu, "none") {
			spec.GPU = nil
		} else {
			spec.GPU = []string{gpu}
		}
	}
	if driver != "" {
		spec.Driver = strings.ToLower(driver)
	}
	if driverVer != "" {
		spec.DriverVersion = driverVer
	}
	if desktop != "" {
		spec.Desktop = strings.ToLower(desktop)
	}
}

func (st *Studio) handleHostVGSP(w http.ResponseWriter, r *http.Request) {
	var body struct {
		HostDriver string `json:"host_driver"`
	}
	_ = decodeBody(r, &body)
	out, err := EnsureVGSPHost(r.Context(), body.HostDriver)
	st.Hub.Publish(Event{Type: "fleet.update"})
	if err != nil {
		writeErrResp(w, http.StatusBadRequest, err)
		return
	}
	writeJSONResp(w, http.StatusOK, map[string]any{"ok": true, "output": out, "vgsp": InspectVGSPHost()})
}

func (st *Studio) runAsyncBuild(spec libvirt.VMSpec, baseImage, iso string, start, force bool) {
	logFn := func(line string) {
		st.Hub.Publish(Event{Type: "build.log", VM: spec.Name, Data: map[string]any{"line": line}})
	}
	if specWantsVgpuRS(spec) {
		if !fileExistsPath("/sys/module/vgpu_rs") {
			logFn("ERROR: open-iov-rs (vgpu_rs.ko) is not loaded on host; load with `sudo vgpu-rs-ctl.sh load <BDF>`")
			return
		}
	} else if specWantsVGSP(spec) && !InspectVGSPHost().Loaded {
		logFn("Loading Open-IOV vgsp.ko on host for GPU virtualization...")
		if _, err := EnsureVGSPHost(st.background, firstNonEmptyStr(spec.HostDriver, "nvidia")); err != nil {
			logFn("ERROR loading vgsp: " + err.Error())
			return
		}
	}
	logFn(fmt.Sprintf("Starting build for VM %q (%s, driver=%s)...", spec.Name, spec.EffectiveOS(), spec.EffectiveDriver()))
	meta, err := libvirt.BuildVM(st.background, st.Virsh, spec, libvirt.BuildOptions{
		Name:           spec.Name,
		BaseImage:      baseImage,
		ISO:            iso,
		Force:          force,
		Install:        spec.EffectiveOS() == "windows",
		FetchArtifacts: true,
	})
	if err != nil {
		st.Hub.Publish(Event{Type: "build.log", VM: spec.Name, Data: map[string]any{"line": "ERROR: " + err.Error(), "done": true, "error": err.Error()}})
		return
	}
	if start {
		logFn("Starting VM " + meta.Name + "...")
		c, err := libvirt.StartVM(st.background, st.Virsh, meta.Name, false, 60*time.Second, true)
		if err != nil {
			logFn("Start warning: " + err.Error())
		} else if c != nil {
			c.Close()
		}
	}
	st.Hub.Publish(Event{Type: "build.log", VM: meta.Name, Data: map[string]any{"line": "Build complete: " + meta.Name, "done": true}})
	st.Hub.Publish(Event{Type: "fleet.update", VM: meta.Name})
}

func (st *Studio) handleSpawnDisposable(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Template string   `json:"template"`
		Shares   []string `json:"shares"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeErrResp(w, http.StatusBadRequest, err)
		return
	}
	h, err := libvirt.CreateDisposable(r.Context(), st.Virsh, body.Template, libvirt.DisposableOptions{
		ShareDirs: body.Shares,
		NoShare:   len(body.Shares) == 0,
		Start:     true,
		Timeout:   120 * time.Second,
	})
	if err != nil {
		writeErrResp(w, http.StatusBadRequest, err)
		return
	}
	if h.Client != nil {
		h.Client.Close()
	}
	_ = libvirt.SaveVM(h.Meta)
	st.Hub.Publish(Event{Type: "fleet.update", VM: h.Name})
	writeJSONResp(w, http.StatusOK, map[string]any{"name": h.Name, "template": h.Template})
}

func (st *Studio) handleStartVM(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	c, err := libvirt.StartVM(r.Context(), st.Virsh, name, false, 60*time.Second, true)
	if err != nil {
		writeErrResp(w, http.StatusBadRequest, err)
		return
	}
	if c != nil {
		c.Close()
	}
	st.Hub.Publish(Event{Type: "fleet.update", VM: name})
	writeJSONResp(w, http.StatusOK, map[string]any{"ok": true, "name": name, "state": "running"})
}

func (st *Studio) handleStopVM(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	force := r.URL.Query().Get("force") == "1"
	st.Viewers.Stop(name)
	if err := libvirt.StopVM(r.Context(), st.Virsh, name, force, 30*time.Second, true); err != nil {
		writeErrResp(w, http.StatusBadRequest, err)
		return
	}
	st.Hub.Publish(Event{Type: "fleet.update", VM: name})
	writeJSONResp(w, http.StatusOK, map[string]any{"ok": true, "name": name, "state": "shut off"})
}

func (st *Studio) handleRestartVM(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	st.Viewers.Stop(name)
	_ = libvirt.StopVM(r.Context(), st.Virsh, name, false, 20*time.Second, true)
	c, err := libvirt.StartVM(r.Context(), st.Virsh, name, false, 60*time.Second, true)
	if err != nil {
		writeErrResp(w, http.StatusBadRequest, err)
		return
	}
	if c != nil {
		c.Close()
	}
	st.Hub.Publish(Event{Type: "fleet.update", VM: name})
	writeJSONResp(w, http.StatusOK, map[string]any{"ok": true, "name": name, "state": "running"})
}

func (st *Studio) handleRemoveVM(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	st.Viewers.Stop(name)
	if err := libvirt.DeleteVM(r.Context(), st.Virsh, name); err != nil {
		writeErrResp(w, http.StatusBadRequest, err)
		return
	}
	st.Hub.Publish(Event{Type: "fleet.update", VM: name})
	writeJSONResp(w, http.StatusOK, map[string]any{"ok": true, "name": name})
}

func (st *Studio) handleVMFrame(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	force := r.URL.Query().Get("force") == "1"
	format := strings.ToLower(r.URL.Query().Get("format"))
	if format == "png" {
		f, _, err := st.Screens.CapturePNG(r.Context(), name, force)
		if err != nil {
			writeErrResp(w, http.StatusServiceUnavailable, err)
			return
		}
		writeFrameHeaders(w, "image/png", f)
		_, _ = w.Write(f.PNG)
		return
	}
	q, _ := strconv.Atoi(r.URL.Query().Get("quality"))
	f, err := st.Screens.CaptureJPEG(r.Context(), name, q, force)
	if err != nil {
		writeErrResp(w, http.StatusServiceUnavailable, err)
		return
	}
	writeFrameHeaders(w, "image/jpeg", f)
	_, _ = w.Write(f.JPEG)
}

func writeFrameHeaders(w http.ResponseWriter, mime string, f CapturedFrame) {
	w.Header().Set("Content-Type", mime)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Frame-Width", strconv.Itoa(f.Width))
	w.Header().Set("X-Frame-Height", strconv.Itoa(f.Height))
	w.Header().Set("X-Frame-Source", f.Source)
	w.WriteHeader(http.StatusOK)
}

func (st *Studio) handleVMInput(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var body struct {
		Kind   string `json:"kind"`
		X      int    `json:"x"`
		Y      int    `json:"y"`
		X2     int    `json:"x2"`
		Y2     int    `json:"y2"`
		Width  int    `json:"width"`
		Height int    `json:"height"`
		Button string `json:"button"`
		DY     int    `json:"dy"`
		Text   string `json:"text"`
		Keys   string `json:"keys"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeErrResp(w, http.StatusBadRequest, err)
		return
	}
	dw, dh := st.Screens.LastDimensions(name)
	if body.Width > 0 && body.Height > 0 {
		dw, dh = body.Width, body.Height
	}
	if err := st.dispatchDirectInput(r.Context(), name, body.Kind, body.X, body.Y, body.X2, body.Y2, dw, dh, body.Button, body.DY, body.Text, body.Keys); err != nil {
		writeErrResp(w, http.StatusBadRequest, err)
		return
	}
	writeJSONResp(w, http.StatusOK, map[string]any{"ok": true})
}

func (st *Studio) dispatchDirectInput(ctx context.Context, name, kind string, x, y, x2, y2, w, h int, btn string, dy int, text, keys string) error {
	switch kind {
	case "move":
		return st.Input.Move(ctx, name, x, y, w, h)
	case "click":
		return st.Input.Click(ctx, name, x, y, w, h, btn, false)
	case "double_click":
		return st.Input.Click(ctx, name, x, y, w, h, btn, true)
	case "drag":
		return st.Input.Drag(ctx, name, x, y, x2, y2, w, h)
	case "scroll":
		return st.Input.Scroll(ctx, name, x, y, w, h, dy)
	case "type":
		return st.Input.TypeText(ctx, name, text)
	case "key":
		return st.Input.KeyCombo(ctx, name, keys)
	default:
		return fmt.Errorf("unsupported input kind %q", kind)
	}
}

func (st *Studio) handleVMViewer(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var body struct {
		Action     string         `json:"action"` // launch | reposition | stop
		PreferLG   bool           `json:"prefer_lg"`
		Geometry   ViewerGeometry `json:"geometry"`
		Fullscreen bool           `json:"fullscreen"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeErrResp(w, http.StatusBadRequest, err)
		return
	}
	if body.Fullscreen {
		body.Geometry.Fullscreen = true
	}
	switch body.Action {
	case "stop":
		st.Viewers.Stop(name)
		st.Hub.Publish(Event{Type: "fleet.update", VM: name})
		writeJSONResp(w, http.StatusOK, map[string]any{"ok": true})
	case "reposition":
		_ = st.Viewers.Reposition(r.Context(), name, body.Geometry)
		writeJSONResp(w, http.StatusOK, map[string]any{"ok": true})
	default:
		info, err := st.Viewers.Launch(r.Context(), name, body.PreferLG, body.Geometry)
		if err != nil {
			writeErrResp(w, http.StatusBadRequest, err)
			return
		}
		st.Hub.Publish(Event{Type: "fleet.update", VM: name})
		writeJSONResp(w, http.StatusOK, info)
	}
}

func (st *Studio) handleVMExec(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var body struct {
		Command    string `json:"command"`
		Cwd        string `json:"cwd"`
		TimeoutSec int    `json:"timeout_sec"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeErrResp(w, http.StatusBadRequest, err)
		return
	}
	timeout := time.Duration(body.TimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	res, err := st.Fleet.ExecGuest(r.Context(), name, body.Command, body.Cwd, timeout)
	if err != nil {
		writeErrResp(w, http.StatusBadRequest, err)
		return
	}
	writeJSONResp(w, http.StatusOK, map[string]any{
		"exit_code": res.ExitCode,
		"stdout":    res.Stdout,
		"stderr":    res.Stderr,
	})
}

func (st *Studio) handleVMListFiles(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	path := r.URL.Query().Get("path")
	entries, err := st.Fleet.ListGuestDir(r.Context(), name, path)
	if err != nil {
		writeErrResp(w, http.StatusBadRequest, err)
		return
	}
	writeJSONResp(w, http.StatusOK, map[string]any{"path": path, "entries": entries})
}

func (st *Studio) handleVMReadFile(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	path := r.URL.Query().Get("path")
	data, err := st.Fleet.ReadGuestFile(name, path)
	if err != nil {
		writeErrResp(w, http.StatusBadRequest, err)
		return
	}
	writeJSONResp(w, http.StatusOK, map[string]any{"path": path, "content": string(data)})
}

func (st *Studio) handleVMWriteFile(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var body struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeErrResp(w, http.StatusBadRequest, err)
		return
	}
	if err := st.Fleet.WriteGuestFile(name, body.Path, []byte(body.Content), 0o644); err != nil {
		writeErrResp(w, http.StatusBadRequest, err)
		return
	}
	writeJSONResp(w, http.StatusOK, map[string]any{"ok": true, "path": body.Path})
}

func (st *Studio) handleListVMfiles(w http.ResponseWriter, _ *http.Request) {
	writeJSONResp(w, http.StatusOK, map[string]any{"presets": ListVMfilePresets()})
}

func (st *Studio) handleListMedia(w http.ResponseWriter, _ *http.Request) {
	writeJSONResp(w, http.StatusOK, map[string]any{"media": ListHostMedia()})
}

func (st *Studio) handleTemplateMark(w http.ResponseWriter, r *http.Request) {
	var body struct {
		VM       string `json:"vm"`
		Template string `json:"template"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeErrResp(w, http.StatusBadRequest, err)
		return
	}
	tpl, err := libvirt.MarkTemplate(r.Context(), st.Virsh, body.VM, body.Template)
	if err != nil {
		writeErrResp(w, http.StatusBadRequest, err)
		return
	}
	st.Hub.Publish(Event{Type: "fleet.update"})
	writeJSONResp(w, http.StatusOK, tpl)
}

func (st *Studio) handleTemplateClone(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Template string `json:"template"`
		Name     string `json:"name"`
		Start    bool   `json:"start"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeErrResp(w, http.StatusBadRequest, err)
		return
	}
	meta, err := libvirt.CloneTemplate(r.Context(), st.Virsh, body.Template, body.Name, nil, nil)
	if err != nil {
		writeErrResp(w, http.StatusBadRequest, err)
		return
	}
	if body.Start {
		if c, err := libvirt.StartVM(r.Context(), st.Virsh, meta.Name, false, 60*time.Second, true); err == nil && c != nil {
			c.Close()
		}
	}
	st.Hub.Publish(Event{Type: "fleet.update", VM: meta.Name})
	writeJSONResp(w, http.StatusOK, meta)
}

func (st *Studio) handleTemplateRemove(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Template string `json:"template"`
		Force    bool   `json:"force"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeErrResp(w, http.StatusBadRequest, err)
		return
	}
	if err := libvirt.DeleteTemplate(r.Context(), st.Virsh, body.Template, body.Force); err != nil {
		writeErrResp(w, http.StatusBadRequest, err)
		return
	}
	st.Hub.Publish(Event{Type: "fleet.update"})
	writeJSONResp(w, http.StatusOK, map[string]any{"ok": true})
}
