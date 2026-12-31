// SPDX-License-Identifier: Apache-2.0

package libvirt

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// DockerTarget represents either the local "host" or a Linux libvirt VM via vmfe-guest.
type DockerTarget struct {
	Ref    string
	IsHost bool
	Meta   VMMeta
	Client *GuestClient
	owns   bool
}

// OpenDockerTarget opens a Docker endpoint ("host" or a running Linux VM).
func OpenDockerTarget(ref string, client *GuestClient, meta *VMMeta) (*DockerTarget, error) {
	if ref == "" || ref == "host" {
		return &DockerTarget{Ref: "host", IsHost: true}, nil
	}
	m, err := loadDockerTargetMeta(ref, meta)
	if err != nil {
		return nil, err
	}
	if m.Spec.EffectiveOS() != "linux" {
		return nil, fmt.Errorf("Docker operations are supported on Linux guests and the host only")
	}
	c, owns, err := openDockerTargetClient(ref, m, client)
	if err != nil {
		return nil, err
	}
	return &DockerTarget{Ref: ref, Meta: m, Client: c, owns: owns}, nil
}

func loadDockerTargetMeta(ref string, meta *VMMeta) (VMMeta, error) {
	if meta != nil {
		return *meta, nil
	}
	return LoadVM(ref)
}

func openDockerTargetClient(ref string, m VMMeta, client *GuestClient) (*GuestClient, bool, error) {
	if client != nil {
		return client, false, nil
	}
	if !fileExists(m.AgentSock) {
		return nil, false, fmt.Errorf("VM %q is not running (agent socket missing: %s)", ref, m.AgentSock)
	}
	c := NewGuestClient(m.AgentSock)
	if err := c.Connect(30 * time.Second); err != nil {
		return nil, false, err
	}
	return c, true, nil
}

// Close closes the guest client if owned by this target.
func (t *DockerTarget) Close() {
	if t != nil && t.owns && t.Client != nil {
		t.Client.Close()
	}
}

func (t *DockerTarget) primaryShare() (ShareMount, error) {
	if t.IsHost || len(t.Meta.Shares) == 0 {
		return ShareMount{}, fmt.Errorf("VM %q has no virtio-fs share; add `# vmfe: share <host_dir>` to the VMfile", t.Ref)
	}
	return t.Meta.Shares[0], nil
}

// Run executes argv on the host or inside the guest.
func (t *DockerTarget) Run(argv []string, check bool, timeout time.Duration, root bool) (int, string, string, error) {
	if timeout <= 0 {
		timeout = 15 * time.Minute
	}
	if t.IsHost {
		return t.runHost(argv, check, timeout, root)
	}
	res, err := t.Client.Exec(ExecOptions{
		Argv:        argv,
		TimeoutMS:   int(timeout / time.Millisecond),
		SockTimeout: timeout + 15*time.Second,
	})
	if err != nil {
		return 1, "", "", err
	}
	if check && res.ExitCode != 0 {
		return res.ExitCode, res.Stdout, res.Stderr, fmt.Errorf("[%s] command failed (%d): %s\n%s%s", t.Ref, res.ExitCode, strings.Join(argv, " "), res.Stdout, res.Stderr)
	}
	return res.ExitCode, res.Stdout, res.Stderr, nil
}

func (t *DockerTarget) runHost(argv []string, check bool, timeout time.Duration, root bool) (int, string, string, error) {
	full := argv
	if root {
		full = append([]string{"sudo", "-n"}, argv...)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, full[0], full[1:]...)
	var outBuf, errBuf strings.Builder
	cmd.Stdout, cmd.Stderr = &outBuf, &errBuf
	err := cmd.Run()
	code := 0
	if err != nil {
		code = 1
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		}
		if check {
			return code, outBuf.String(), errBuf.String(), fmt.Errorf("[%s] command failed (%d): %s\n%s%s", t.Ref, code, strings.Join(argv, " "), outBuf.String(), errBuf.String())
		}
	}
	return code, outBuf.String(), errBuf.String(), nil
}

// Docker runs `docker <args...>`.
func (t *DockerTarget) Docker(args []string, check bool, timeout time.Duration) (int, string, string, error) {
	return t.Run(append([]string{"docker"}, args...), check, timeout, false)
}

// Inspect returns the first parsed object from `docker inspect <name>`.
func (t *DockerTarget) Inspect(name string) (map[string]any, error) {
	_, out, _, err := t.Docker([]string{"inspect", name}, true, 60*time.Second)
	if err != nil {
		return nil, err
	}
	var list []map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &list); err != nil || len(list) == 0 {
		return nil, fmt.Errorf("[%s] inspect returned no data for %s", t.Ref, name)
	}
	return list[0], nil
}

func (t *DockerTarget) volumeMountpoint(vol string) (string, error) {
	_, out, _, err := t.Docker([]string{"volume", "inspect", "-f", "{{.Mountpoint}}", vol}, true, 60*time.Second)
	return strings.TrimSpace(out), err
}

func (t *DockerTarget) hasImage(image string) bool {
	code, _, _, err := t.Docker([]string{"image", "inspect", image}, false, 30*time.Second)
	return err == nil && code == 0
}

func transferRelPath(prefix string) string {
	return fmt.Sprintf("vmfe-transfer/%s-%s.tar", prefix, uuid.NewString()[:10])
}

func (t *DockerTarget) exportPath(prefix string) (hostFile, targetPath, tempDir string, err error) {
	rel := transferRelPath(prefix)
	if t.IsHost {
		td, err := os.MkdirTemp("", "vmfe-docker-*")
		if err != nil {
			return "", "", "", err
		}
		p := filepath.Join(td, filepath.Base(rel))
		return p, p, td, nil
	}
	sh, err := t.primaryShare()
	if err != nil {
		return "", "", "", err
	}
	hp := filepath.Join(sh.HostDir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(hp), 0o755); err != nil {
		return "", "", "", err
	}
	return hp, strings.TrimRight(sh.GuestPath, "/") + "/" + rel, "", nil
}

func (t *DockerTarget) importPath(hostFile, prefix string) (string, string, error) {
	if t.IsHost {
		return hostFile, "", nil
	}
	sh, err := t.primaryShare()
	if err != nil {
		return "", "", err
	}
	rel := transferRelPath(prefix)
	dest := filepath.Join(sh.HostDir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return "", "", err
	}
	if err := copyFileSimple(hostFile, dest, 0o644); err != nil {
		return "", "", err
	}
	return strings.TrimRight(sh.GuestPath, "/") + "/" + rel, dest, nil
}

func saveImage(t *DockerTarget, image, prefix string) (string, string, error) {
	hostTar, targetPath, td, err := t.exportPath(prefix)
	if err != nil {
		return "", "", err
	}
	if _, _, _, err := t.Docker([]string{"save", "-o", targetPath, image}, true, 30*time.Minute); err != nil {
		cleanupTar(hostTar, td)
		return "", "", err
	}
	if !t.IsHost {
		_, _, _, _ = t.Run([]string{"chmod", "0644", targetPath}, false, 30*time.Second, false)
	}
	return hostTar, td, nil
}

func loadImage(t *DockerTarget, hostTar, prefix string) error {
	targetPath, hostCopy, err := t.importPath(hostTar, prefix)
	if err != nil {
		return err
	}
	defer func() {
		if !t.IsHost {
			_, _, _, _ = t.Run([]string{"rm", "-f", targetPath}, false, 30*time.Second, false)
		}
		if hostCopy != "" {
			_ = os.Remove(hostCopy)
		}
	}()
	_, _, _, err = t.Docker([]string{"load", "-i", targetPath}, true, 30*time.Minute)
	return err
}

// EnsureImageInGuest imports an image from host via virtio-fs if present, else pulls in guest.
func EnsureImageInGuest(client *GuestClient, meta VMMeta, image string) error {
	vmTarget, err := OpenDockerTarget(meta.Name, client, &meta)
	if err != nil {
		return err
	}
	if vmTarget.hasImage(image) {
		return nil
	}
	host := &DockerTarget{Ref: "host", IsHost: true}
	if len(meta.Shares) > 0 && host.hasImage(image) {
		htar, td, err := saveImage(host, image, "image")
		if err != nil {
			return err
		}
		defer cleanupTar(htar, td)
		return loadImage(vmTarget, htar, "image")
	}
	_, _, _, err = vmTarget.Docker([]string{"pull", image}, true, 30*time.Minute)
	return err
}

func cleanupTar(path, tempDir string) {
	if path != "" {
		_ = os.Remove(path)
	}
	if tempDir != "" {
		_ = os.RemoveAll(tempDir)
	}
}

func transferImage(src, dst *DockerTarget, image string, pullSrc bool, dstTag string) (map[string]any, error) {
	already := dst.hasImage(image)
	if !already {
		if err := copyImageBetweenTargets(src, dst, image, pullSrc); err != nil {
			return nil, err
		}
	}
	if dstTag != "" {
		if _, _, _, err := dst.Docker([]string{"tag", image, dstTag}, true, 60*time.Second); err != nil {
			return nil, err
		}
	}
	return map[string]any{
		"image":           image,
		"tag":             dstTag,
		"loaded":          !already,
		"already_present": already,
	}, nil
}

func copyImageBetweenTargets(src, dst *DockerTarget, image string, pullSrc bool) error {
	if pullSrc && !src.hasImage(image) {
		if _, _, _, err := src.Docker([]string{"pull", image}, true, 30*time.Minute); err != nil {
			return err
		}
	}
	htar, td, err := saveImage(src, image, "image")
	if err != nil {
		return err
	}
	defer cleanupTar(htar, td)
	return loadImage(dst, htar, "image")
}

// ImportImage copies a Docker image from the host into a running Linux VM.
func ImportImage(vmName, image, guestTag string) (map[string]any, error) {
	vmTarget, err := OpenDockerTarget(vmName, nil, nil)
	if err != nil {
		return nil, err
	}
	defer vmTarget.Close()
	res, err := transferImage(&DockerTarget{Ref: "host", IsHost: true}, vmTarget, image, true, guestTag)
	if err != nil {
		return nil, err
	}
	res["guest_tag"] = guestTag
	return res, nil
}

// ExportImage copies a Docker image from a running Linux VM back to the host.
func ExportImage(vmName, image, hostTag string) (map[string]any, error) {
	vmTarget, err := OpenDockerTarget(vmName, nil, nil)
	if err != nil {
		return nil, err
	}
	defer vmTarget.Close()
	res, err := transferImage(vmTarget, &DockerTarget{Ref: "host", IsHost: true}, image, false, hostTag)
	if err != nil {
		return nil, err
	}
	res["host_tag"] = hostTag
	return res, nil
}

// MoveServiceOptions configures live Docker container + named volume migration.
type MoveServiceOptions struct {
	WithVolumes        bool
	KeepSource         bool
	RemoveSourceVolume bool
}

// MoveService snapshots a container and its named volumes, recreates it on dst, verifies, and cleans source.
func MoveService(service, srcRef, dstRef string, opts MoveServiceOptions) (map[string]any, error) {
	if srcRef == dstRef {
		return nil, fmt.Errorf("--from and --to must differ")
	}
	src, err := OpenDockerTarget(srcRef, nil, nil)
	if err != nil {
		return nil, err
	}
	defer src.Close()
	dst, err := OpenDockerTarget(dstRef, nil, nil)
	if err != nil {
		return nil, err
	}
	defer dst.Close()

	cid, err := findContainer(src, service)
	if err != nil {
		return nil, err
	}
	c, err := src.Inspect(cid)
	if err != nil {
		return nil, err
	}
	return executeServiceMove(src, dst, service, cid, c, opts)
}

type exportedVol struct {
	name    string
	hostTar string
	tempDir string
}

func executeServiceMove(src, dst *DockerTarget, service, cid string, c map[string]any, opts MoveServiceOptions) (map[string]any, error) {
	cname := strings.TrimPrefix(firstNonEmpty(strFromAny(c["Name"]), "/"+service), "/")
	stateMap, _ := c["State"].(map[string]any)
	wasRunning := boolFromAny(stateMap["Running"])
	safe := sanitizeRE.ReplaceAllString(service, "-")
	if len(safe) > 40 {
		safe = safe[:40]
	}
	snap := fmt.Sprintf("vmfe-move-%s:%d", safe, time.Now().Unix())
	if _, _, _, err := src.Docker([]string{"commit", cid, snap}, true, 30*time.Minute); err != nil {
		return nil, err
	}
	imgTar, tdImg, err := saveImage(src, snap, "move-image")
	if err != nil {
		return nil, err
	}
	defer cleanupTar(imgTar, tdImg)

	vols, err := exportServiceVolumes(src, c, opts.WithVolumes)
	if err != nil {
		return nil, err
	}
	defer cleanupExportedVols(vols)

	if err := restoreServiceOnDest(dst, cname, snap, c, imgTar, vols, wasRunning); err != nil {
		return nil, err
	}
	volNames := make([]string, len(vols))
	for i, v := range vols {
		volNames[i] = v.name
	}
	removed := cleanupSourceService(src, cid, volNames, opts)
	return map[string]any{
		"service":        service,
		"container":      cname,
		"from":           src.Ref,
		"to":             dst.Ref,
		"image":          snap,
		"volumes":        volNames,
		"was_running":    wasRunning,
		"source_removed": removed,
	}, nil
}

func findContainer(t *DockerTarget, service string) (string, error) {
	nameFilter := "name=" + service
	if !strings.HasPrefix(service, "/") {
		nameFilter = "name=^/" + service + "$"
	}
	for _, flt := range []string{nameFilter, "label=com.docker.compose.service=" + service} {
		_, out, _, err := t.Docker([]string{"ps", "-aq", "--filter", flt}, true, 30*time.Second)
		if err != nil {
			return "", err
		}
		for _, line := range strings.Split(out, "\n") {
			if s := strings.TrimSpace(line); s != "" {
				return s, nil
			}
		}
	}
	return "", fmt.Errorf("[%s] container/service %q not found", t.Ref, service)
}

func exportServiceVolumes(src *DockerTarget, c map[string]any, withVolumes bool) ([]exportedVol, error) {
	if !withVolumes {
		return nil, nil
	}
	mounts, _ := c["Mounts"].([]any)
	var vols []exportedVol
	for _, item := range mounts {
		m, _ := item.(map[string]any)
		if strFromAny(m["Type"]) != "volume" || strFromAny(m["Name"]) == "" {
			continue
		}
		vname := strFromAny(m["Name"])
		htar, td, err := exportVolume(src, vname, "move-vol")
		if err != nil {
			cleanupExportedVols(vols)
			return nil, err
		}
		vols = append(vols, exportedVol{name: vname, hostTar: htar, tempDir: td})
	}
	return vols, nil
}

func cleanupExportedVols(vols []exportedVol) {
	for _, v := range vols {
		cleanupTar(v.hostTar, v.tempDir)
	}
}

func exportVolume(t *DockerTarget, vol, prefix string) (string, string, error) {
	mp, err := t.volumeMountpoint(vol)
	if err != nil {
		return "", "", err
	}
	htar, tpath, td, err := t.exportPath(prefix)
	if err != nil {
		return "", "", err
	}
	if _, _, _, err := t.Run([]string{"tar", "-C", mp, "-cf", tpath, "."}, true, 30*time.Minute, t.IsHost); err != nil {
		cleanupTar(htar, td)
		return "", "", err
	}
	if !t.IsHost {
		_, _, _, _ = t.Run([]string{"chmod", "0644", tpath}, false, 30*time.Second, false)
	}
	return htar, td, nil
}

func restoreVolume(t *DockerTarget, vol, hostTar, prefix string) error {
	_, _, _, _ = t.Docker([]string{"volume", "create", vol}, false, 60*time.Second)
	mp, err := t.volumeMountpoint(vol)
	if err != nil {
		return err
	}
	tpath, hostCopy, err := t.importPath(hostTar, prefix)
	if err != nil {
		return err
	}
	defer func() {
		if !t.IsHost {
			_, _, _, _ = t.Run([]string{"rm", "-f", tpath}, false, 30*time.Second, false)
		}
		if hostCopy != "" {
			_ = os.Remove(hostCopy)
		}
	}()
	_, _, _, err = t.Run([]string{"tar", "-C", mp, "-xf", tpath}, true, 30*time.Minute, t.IsHost)
	return err
}

func restoreServiceOnDest(dst *DockerTarget, cname, snap string, c map[string]any, imgTar string, vols []exportedVol, wasRunning bool) error {
	if err := loadImage(dst, imgTar, "move-image"); err != nil {
		return err
	}
	for _, v := range vols {
		if err := restoreVolume(dst, v.name, v.hostTar, "move-vol"); err != nil {
			return err
		}
	}
	if code, _, _, _ := dst.Docker([]string{"inspect", cname}, false, 30*time.Second); code == 0 {
		return fmt.Errorf("[%s] container %q already exists; refusing to overwrite", dst.Ref, cname)
	}
	if _, _, _, err := dst.Docker(CreateContainerArgs(c, snap), true, 15*time.Minute); err != nil {
		return err
	}
	if !wasRunning {
		_, err := dst.Inspect(cname)
		return err
	}
	if _, _, _, err := dst.Docker([]string{"start", cname}, true, 15*time.Minute); err != nil {
		return err
	}
	insp, err := dst.Inspect(cname)
	if err != nil {
		return err
	}
	st, _ := insp["State"].(map[string]any)
	if !boolFromAny(st["Running"]) {
		return fmt.Errorf("[%s] container %q did not start", dst.Ref, cname)
	}
	return nil
}

func cleanupSourceService(src *DockerTarget, cid string, volNames []string, opts MoveServiceOptions) bool {
	if opts.KeepSource {
		return false
	}
	_, _, _, _ = src.Docker([]string{"rm", "-f", cid}, false, 60*time.Second)
	if opts.WithVolumes && opts.RemoveSourceVolume {
		for _, vol := range volNames {
			_, _, _, _ = src.Docker([]string{"volume", "rm", vol}, false, 60*time.Second)
		}
	}
	return true
}

// CreateContainerArgs reconstructs `docker create` flags from a `docker inspect` JSON map.
func CreateContainerArgs(c map[string]any, image string) []string {
	name := strings.TrimPrefix(strFromAny(c["Name"]), "/")
	conf, _ := c["Config"].(map[string]any)
	host, _ := c["HostConfig"].(map[string]any)
	args := []string{"create", "--name", name}
	args = appendRestartPolicy(args, host)
	args = appendConfigEnvAndLabels(args, conf)
	args = appendPorts(args, conf, host)
	args = appendMounts(args, c)
	if netMode := strFromAny(host["NetworkMode"]); netMode != "" && netMode != "default" {
		args = append(args, "--network", netMode)
	}
	args = appendHealthcheck(args, conf)
	return appendEntrypointAndCmd(args, conf, image)
}

func appendRestartPolicy(args []string, host map[string]any) []string {
	rp, _ := host["RestartPolicy"].(map[string]any)
	rpName := strFromAny(rp["Name"])
	if rpName == "" || rpName == "no" {
		return args
	}
	if maxRetry := intFromAny(rp["MaximumRetryCount"]); maxRetry > 0 {
		rpName += ":" + strconv.Itoa(maxRetry)
	}
	return append(args, "--restart", rpName)
}

func appendConfigEnvAndLabels(args []string, conf map[string]any) []string {
	args = appendConfigEnv(args, conf)
	args = appendConfigLabels(args, conf)
	if wd := strFromAny(conf["WorkingDir"]); wd != "" {
		args = append(args, "-w", wd)
	}
	if u := strFromAny(conf["User"]); u != "" {
		args = append(args, "-u", u)
	}
	if boolFromAny(conf["Tty"]) {
		args = append(args, "-t")
	}
	if boolFromAny(conf["OpenStdin"]) {
		args = append(args, "-i")
	}
	return args
}

func appendConfigEnv(args []string, conf map[string]any) []string {
	envList, ok := conf["Env"].([]any)
	if !ok {
		return args
	}
	for _, e := range envList {
		if s := strFromAny(e); s != "" {
			args = append(args, "-e", s)
		}
	}
	return args
}

func appendConfigLabels(args []string, conf map[string]any) []string {
	labels, ok := conf["Labels"].(map[string]any)
	if !ok {
		return args
	}
	for _, k := range sortedMapKeys(labels) {
		args = append(args, "--label", k+"="+strFromAny(labels[k]))
	}
	return args
}

func appendPorts(args []string, conf, host map[string]any) []string {
	bound := map[string]bool{}
	if pb, ok := host["PortBindings"].(map[string]any); ok {
		for _, cport := range sortedMapKeys(pb) {
			bound[cport] = true
			args = appendPortBindings(args, cport, pb[cport])
		}
	}
	if ep, ok := conf["ExposedPorts"].(map[string]any); ok {
		for _, cport := range sortedMapKeys(ep) {
			if !bound[cport] {
				args = append(args, "--expose", cport)
			}
		}
	}
	return args
}

func appendPortBindings(args []string, cport string, raw any) []string {
	binds, _ := raw.([]any)
	for _, item := range binds {
		b, _ := item.(map[string]any)
		spec := cport
		if hp := strFromAny(b["HostPort"]); hp != "" {
			spec = hp + ":" + cport
		}
		if hi := strFromAny(b["HostIp"]); hi != "" {
			spec = hi + ":" + spec
		}
		args = append(args, "-p", spec)
	}
	return args
}

func appendMounts(args []string, c map[string]any) []string {
	mounts, _ := c["Mounts"].([]any)
	for _, item := range mounts {
		m, _ := item.(map[string]any)
		args = appendOneMount(args, m)
	}
	return args
}

func appendOneMount(args []string, m map[string]any) []string {
	dest := firstNonEmpty(strFromAny(m["Destination"]), strFromAny(m["Target"]))
	if dest == "" {
		return args
	}
	switch strFromAny(m["Type"]) {
	case "volume":
		name := strFromAny(m["Name"])
		if name == "" {
			return args
		}
		spec := name + ":" + dest
		if rw, present := m["RW"].(bool); present && !rw {
			spec += ",ro"
		}
		return append(args, "-v", spec)
	case "tmpfs":
		return append(args, "--tmpfs", dest)
	default:
		return args
	}
}

func appendHealthcheck(args []string, conf map[string]any) []string {
	hc, _ := conf["Healthcheck"].(map[string]any)
	test, _ := hc["Test"].([]any)
	if len(test) < 2 {
		return args
	}
	switch strFromAny(test[0]) {
	case "CMD-SHELL":
		args = append(args, "--health-cmd", strFromAny(test[1]))
	case "CMD":
		quoted := make([]string, 0, len(test)-1)
		for _, part := range test[1:] {
			quoted = append(quoted, ShellQuote(strFromAny(part)))
		}
		args = append(args, "--health-cmd", strings.Join(quoted, " "))
	}
	for _, kv := range [][2]string{{"Interval", "--health-interval"}, {"Timeout", "--health-timeout"}} {
		if n := int64FromAny(hc[kv[0]]); n > 0 {
			args = append(args, kv[1], time.Duration(n).String())
		}
	}
	if n := intFromAny(hc["Retries"]); n > 0 {
		args = append(args, "--health-retries", strconv.Itoa(n))
	}
	return args
}

func int64FromAny(v any) int64 {
	switch x := v.(type) {
	case float64:
		return int64(x)
	case int:
		return int64(x)
	case int64:
		return x
	case json.Number:
		n, _ := x.Int64()
		return n
	default:
		return 0
	}
}

func appendEntrypointAndCmd(args []string, conf map[string]any, image string) []string {
	cmdSlice := anyToStringSlice(conf["Cmd"])
	epSlice := anyToStringSlice(conf["Entrypoint"])
	if len(epSlice) > 0 {
		args = append(args, "--entrypoint", epSlice[0])
		cmdSlice = append(append([]string(nil), epSlice[1:]...), cmdSlice...)
	}
	args = append(args, image)
	if s, ok := conf["Cmd"].(string); ok && s != "" {
		return append(args, "/bin/sh", "-c", s)
	}
	return append(args, cmdSlice...)
}

func anyToStringSlice(v any) []string {
	switch x := v.(type) {
	case []any:
		out := make([]string, 0, len(x))
		for _, item := range x {
			out = append(out, anyString(item))
		}
		return out
	case string:
		if x == "" {
			return nil
		}
		return []string{x}
	default:
		return nil
	}
}

func sortedMapKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
