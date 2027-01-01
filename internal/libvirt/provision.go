// SPDX-License-Identifier: Apache-2.0

package libvirt

import (
	"archive/zip"
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const vmfeGuestUnit = `[Unit]
Description=vmfe guest agent
StartLimitIntervalSec=0
After=systemd-udev-settle.service local-fs.target
Wants=local-fs.target
[Service]
ExecStart=/usr/local/bin/vmfe-guest --transport virtio --timeout 60
Restart=always
RestartSec=1
StandardOutput=journal
StandardError=journal
[Install]
WantedBy=multi-user.target
`

// ResolveBaseImage locates or downloads the Linux cloud image for spec.
func ResolveBaseImage(spec VMSpec, override string) (string, error) {
	src := firstNonEmpty(override, spec.Image)
	if src == "" {
		return "", fmt.Errorf("no base image specified (use `# vmfe: image <path|url|alias>` or --base-image)")
	}
	expanded := ExpandPath(src)
	if fileExists(expanded) {
		return expanded, nil
	}
	key := strings.ToLower(src)
	if aliasURL, ok := CloudAliases[key]; ok {
		if local := strings.TrimSpace(os.Getenv("VMFE_LOCAL_IMAGE")); local != "" && fileExists(local) {
			return local, nil
		}
		base := aliasURL[strings.LastIndex(aliasURL, "/")+1:]
		return CachedArtifact(base, aliasURL, "")
	}
	if strings.HasPrefix(key, "http://") || strings.HasPrefix(key, "https://") || strings.HasPrefix(key, "file://") {
		name := baseNameFromURL(src, "image.qcow2")
		return CachedArtifact(name, src, "")
	}
	return "", fmt.Errorf("VMfile image %q not found locally (and not a known cloud alias)", src)
}

func baseNameFromURL(rawURL, fallback string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return fallback
	}
	b := filepath.Base(u.Path)
	if b == "" || b == "." || b == "/" {
		return fallback
	}
	return b
}

func wrapBase64(data []byte, indent string) string {
	enc := base64.StdEncoding.EncodeToString(data)
	var lines []string
	for i := 0; i < len(enc); i += 76 {
		end := min(i+76, len(enc))
		lines = append(lines, indent+enc[i:end])
	}
	return strings.Join(lines, "\n")
}

func indentLines(lines []string, indent string) string {
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = indent + l
	}
	return strings.Join(out, "\n")
}

func envAssign(k, v string) string {
	return k + "='" + strings.ReplaceAll(v, "'", `'"'"'`) + "'"
}

// CloudInitOptions controls optional SSH password authentication during Linux cloud-init.
type CloudInitOptions struct {
	EnableSSHPassword bool
	SSHPassword       string
}

// RenderCloudInit builds NoCloud user-data and meta-data embedding vmfe-guest and provision.sh.
func RenderCloudInit(spec VMSpec, name string, opts CloudInitOptions) (string, string, error) {
	agentPath, err := GuestBinary("linux")
	if err != nil {
		return "", "", err
	}
	agentBytes, err := os.ReadFile(agentPath)
	if err != nil {
		return "", "", err
	}
	provPath := filepath.Join(AssetsRoot(), "guest", "linux", "provision.sh")
	provBytes, err := os.ReadFile(provPath)
	if err != nil {
		return "", "", fmt.Errorf("read linux provision script %s: %w", provPath, err)
	}
	envs := buildLinuxProvisionEnv(spec, name)
	userBlock := renderCloudInitUser(spec.GuestUser(), opts)
	runcmd := renderCloudInitRuncmd(spec.GuestUser(), opts)
	ud := fmt.Sprintf(`#cloud-config
hostname: %s
preserve_hostname: false
manage_etc_hosts: true
%spackage_update: false
write_files:
  - path: /usr/local/bin/vmfe-guest
    permissions: '0755'
    encoding: b64
    content: |
%s
  - path: /usr/local/sbin/vmfe-provision.sh
    permissions: '0755'
    encoding: b64
    content: |
%s
  - path: /etc/vmfe/provision.env
    permissions: '0644'
    content: |
%s
  - path: /etc/systemd/system/vmfe-guest.service
    permissions: '0644'
    content: |
%s
%s`,
		name, userBlock,
		wrapBase64(agentBytes, "      "),
		wrapBase64(provBytes, "      "),
		indentLines(envs, "      "),
		indentLines(strings.Split(strings.TrimRight(vmfeGuestUnit, "\n"), "\n"), "      "),
		runcmd,
	)
	md := fmt.Sprintf("instance-id: vmfe-%s-%d\nlocal-hostname: %s\n", name, time.Now().Unix(), name)
	return ud, md, nil
}

func renderCloudInitUser(username string, opts CloudInitOptions) string {
	if opts.EnableSSHPassword && opts.SSHPassword != "" {
		return fmt.Sprintf("users:\n  - name: %s\n    sudo: ALL=(ALL) NOPASSWD:ALL\n    shell: /bin/bash\n    lock_passwd: false\n    plain_text_passwd: %q\n    groups: [sudo, adm]\nssh_pwauth: true\n", username, opts.SSHPassword)
	}
	return fmt.Sprintf("users:\n  - name: %s\n    sudo: ALL=(ALL) NOPASSWD:ALL\n    shell: /bin/bash\n    lock_passwd: true\n    groups: [sudo, adm]\nssh_pwauth: false\n", username)
}

func renderCloudInitRuncmd(username string, opts CloudInitOptions) string {
	lines := []string{
		"runcmd:",
		"  - [systemctl, daemon-reload]",
		"  - [systemctl, enable, --now, vmfe-guest.service]",
		"  - [bash, /usr/local/sbin/vmfe-provision.sh]",
		"  - [systemctl, restart, vmfe-guest.service]",
	}
	if opts.EnableSSHPassword && opts.SSHPassword != "" {
		lines = append(lines, fmt.Sprintf("  - [bash, -lc, %q]", fmt.Sprintf("echo %s | chpasswd && systemctl restart ssh || true", ShellQuote(username+":"+opts.SSHPassword))))
	}
	return strings.Join(lines, "\n") + "\n"
}

func buildLinuxProvisionEnv(spec VMSpec, name string) []string {
	sh := spec.GuestShare()
	tag, target := "vmfe", "/mnt/vmfe"
	if sh != nil {
		tag = firstNonEmpty(sh.Tag, "vmfe")
		target = sh.GuestPath("linux")
	}
	dockerFlag := boolDigit(spec.Docker || len(spec.DockerImages) > 0)
	microFlag := boolDigit(spec.MicroVM)
	lgFlag := boolDigit(spec.Display == "looking-glass")
	gpuBackend := "vgsp"
	explicitBackend := false
	for _, g := range spec.GPU {
		low := strings.ToLower(strings.TrimSpace(g))
		if strings.HasPrefix(low, "vgpu_rs") || strings.HasPrefix(low, "openiov") {
			gpuBackend = "vgpu_rs"
			explicitBackend = true
			break
		}
		if strings.HasPrefix(low, "vgsp") {
			gpuBackend = "vgsp"
			explicitBackend = true
			break
		}
	}
	if !explicitBackend && IsVgpuRSLoaded() && !dirExists("/sys/module/vgsp") {
		gpuBackend = "vgpu_rs"
	}
	return []string{
		envAssign("VMFE_HOSTNAME", name),
		envAssign("VMFE_USER", spec.GuestUser()),
		envAssign("VMFE_DRIVER", spec.EffectiveDriver()),
		envAssign("VMFE_DRIVER_VERSION", spec.DriverVersion),
		envAssign("VMFE_GPU_BACKEND", gpuBackend),
		envAssign("VMFE_DESKTOP", spec.Desktop),
		envAssign("VMFE_KERNEL", spec.Kernel),
		envAssign("VMFE_DOCKER", dockerFlag),
		envAssign("VMFE_DOCKER_IMAGES", strings.Join(spec.DockerImages, " ")),
		envAssign("VMFE_MICROVM", microFlag),
		envAssign("VMFE_LOOKING_GLASS", lgFlag),
		envAssign("VMFE_SHARE_TAG", tag),
		envAssign("VMFE_SHARE_TARGET", target),
	}
}

func boolDigit(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

// BuildISO builds a Joliet/RockRidge ISO image from a map of relative paths to contents.
func BuildISO(outISO string, files map[string][]byte, volID string) (string, error) {
	if volID == "" {
		volID = "cidata"
	}
	if _, err := exec.LookPath("xorriso"); err != nil {
		return "", fmt.Errorf("xorriso is required to build seed/OEM ISOs (install xorriso)")
	}
	if err := os.MkdirAll(filepath.Dir(outISO), 0o755); err != nil {
		return "", err
	}
	stage, err := os.MkdirTemp("", "vmfe-iso-*")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(stage) }()
	for rel, data := range files {
		dest := filepath.Join(stage, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			return "", err
		}
		if err := os.WriteFile(dest, data, 0o644); err != nil {
			return "", err
		}
	}
	_ = os.Remove(outISO)
	if err := runSimple("xorriso", "-as", "mkisofs", "-quiet", "-output", outISO, "-volid", volID, "-joliet", "-rock", stage); err != nil {
		return "", err
	}
	_ = os.Chmod(outISO, 0o644)
	return outISO, nil
}

// BuildLinuxSeed writes a NoCloud cloud-init seed ISO for a Linux guest.
func BuildLinuxSeed(spec VMSpec, name, outISO string, opts CloudInitOptions) (string, error) {
	ud, md, err := RenderCloudInit(spec, name, opts)
	if err != nil {
		return "", err
	}
	return BuildISO(outISO, map[string][]byte{
		"user-data": []byte(ud),
		"meta-data": []byte(md),
	}, "cidata")
}

// WaitLinuxProvision polls /run/vmfe-provision.status until "ok", error, cancellation, or timeout.
func WaitLinuxProvision(ctx context.Context, client *GuestClient, timeout time.Duration, aliveFn func() bool) (string, error) {
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		if aliveFn != nil && !aliveFn() {
			return "", fmt.Errorf("guest stopped before provisioning completed")
		}
		st, done, err := checkLinuxProvisionOnce(client)
		if done {
			return st, err
		}
		if err != nil {
			lastErr = err
		}
		if err := SleepContext(ctx, 1500*time.Millisecond); err != nil {
			return "", err
		}
	}
	return "", fmt.Errorf("guest provisioning did not complete within %s (%v)", timeout, lastErr)
}

func checkLinuxProvisionOnce(client *GuestClient) (string, bool, error) {
	raw, err := client.ReadFile("/run/vmfe-provision.status")
	if err != nil {
		return "", false, err
	}
	st := strings.TrimSpace(string(raw))
	if strings.HasPrefix(st, "ok") {
		return st, true, nil
	}
	if strings.HasPrefix(st, "failed") {
		return "", true, formatLinuxProvisionFailure(client, st)
	}
	return "", false, nil
}

func formatLinuxProvisionFailure(client *GuestClient, st string) error {
	tail := ""
	if raw, err := client.ReadFile("/var/log/vmfe-provision.log"); err == nil {
		s := string(raw)
		if len(s) > 3000 {
			s = s[len(s)-3000:]
		}
		tail = s
	}
	return fmt.Errorf("guest provisioning failed (%s):\n%s", st, tail)
}

// RenderAutounattend renders the UEFI GPT Autounattend.xml for Windows 10/11.
func RenderAutounattend(spec VMSpec, name string) (string, error) {
	tplPath := filepath.Join(AssetsRoot(), "guest", "windows", "autounattend.xml.tpl")
	raw, err := os.ReadFile(tplPath)
	if err != nil {
		return "", fmt.Errorf("read autounattend template %s: %w", tplPath, err)
	}
	comp := buildWindowsComputerName(name)
	pkWinPE, pkSpec := "", ""
	if spec.ProductKey != "" {
		tag := "<ProductKey><Key>" + xmlEsc(spec.ProductKey) + "</Key></ProductKey>"
		pkWinPE, pkSpec = tag, tag
	}
	repl := strings.NewReplacer(
		"{{LANG}}", xmlEsc(firstNonEmpty(spec.Lang, "en-US")),
		"{{USERNAME}}", xmlEsc(spec.GuestUser()),
		"{{PASSWORD}}", xmlEsc(spec.Password),
		"{{COMPUTER_NAME}}", xmlEsc(comp),
		"{{PRODUCT_KEY_WINPE}}", pkWinPE,
		"{{PRODUCT_KEY_SPECIALIZE}}", pkSpec,
	)
	out := repl.Replace(string(raw))
	if err := validateXML(out); err != nil {
		return "", fmt.Errorf("invalid rendered Autounattend.xml: %w", err)
	}
	return out, nil
}

func buildWindowsComputerName(name string) string {
	raw := strings.ToUpper("VMFE-" + name)
	if len(raw) > 15 {
		raw = raw[:15]
	}
	var b strings.Builder
	for _, r := range raw {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	cleaned := strings.TrimRight(b.String(), "-")
	if cleaned == "" {
		return "VMFE-WIN"
	}
	return cleaned
}

func validateXML(text string) error {
	dec := xml.NewDecoder(strings.NewReader(text))
	for {
		_, err := dec.Token()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// BuildWindowsOEMISO creates the single-pass Windows unattended OEM ISO.
func BuildWindowsOEMISO(spec VMSpec, name, outISO string, includeArtifacts bool, agentExe string) (string, error) {
	xmlText, err := RenderAutounattend(spec, name)
	if err != nil {
		return "", err
	}
	if agentExe == "" {
		agentExe, err = GuestBinary("windows")
		if err != nil {
			return "", err
		}
	}
	files, err := baseWindowsOEMFiles(spec, name, xmlText, agentExe)
	if err != nil {
		return "", err
	}
	if includeArtifacts {
		stageWindowsOEMArtifacts(spec, files)
	}
	return BuildISO(outISO, files, "OEMDRV")
}

func baseWindowsOEMFiles(spec VMSpec, name, xmlText, agentExe string) (map[string][]byte, error) {
	provPS, err := os.ReadFile(filepath.Join(AssetsRoot(), "guest", "windows", "provision.ps1"))
	if err != nil {
		return nil, err
	}
	drvPS, err := os.ReadFile(filepath.Join(AssetsRoot(), "guest", "windows", "install-driver.ps1"))
	if err != nil {
		return nil, err
	}
	agentBytes, err := os.ReadFile(agentExe)
	if err != nil {
		return nil, err
	}
	shareTarget, shareTag := `C:\vmfe`, "vmfe"
	if len(spec.Shares) > 0 {
		shareTarget = spec.Shares[0].GuestPath("windows")
		shareTag = firstNonEmpty(spec.Shares[0].Tag, "vmfe")
	}
	envJSON, err := json.MarshalIndent(map[string]any{
		"hostname":       name,
		"username":       spec.GuestUser(),
		"driver":         spec.EffectiveDriver(),
		"driver_version": spec.DriverVersion,
		"microvm":        spec.MicroVM,
		"docker":         spec.Docker,
		"share_target":   shareTarget,
		"share_tag":      shareTag,
		"desktop":        true,
	}, "", "  ")
	if err != nil {
		return nil, err
	}
	const sc = "vmfe/setup"
	bootstrap := "@echo off\r\n" +
		"for %%d in (D E F G H I J) do (\r\n" +
		"  if exist \"%%d:\\vmfe\\setup\\provision.ps1\" (\r\n" +
		"    echo path=%%d:\\vmfe\\setup\\provision.ps1 > C:\\vmfe-bootstrap.log\r\n" +
		"    powershell.exe -NoProfile -ExecutionPolicy Bypass -File \"%%d:\\vmfe\\setup\\provision.ps1\" -FilesDir \"%%d:\\vmfe\\setup\\files\"\r\n" +
		"    exit /b %ERRORLEVEL%\r\n" +
		"  )\r\n" +
		")\r\n"
	return map[string][]byte{
		"Autounattend.xml":           []byte(xmlText),
		sc + "/bootstrap.cmd":        []byte(bootstrap),
		sc + "/provision.ps1":        provPS,
		sc + "/install-driver.ps1":   drvPS,
		sc + "/files/vmfe-guest.exe": agentBytes,
		sc + "/files/vmfe-env.json":  envJSON,
	}, nil
}

func stageWindowsOEMArtifacts(spec VMSpec, files map[string][]byte) {
	const base = "vmfe/setup/files/"
	stageArtifactFile(files, base+"looking-glass-host.zip", LookingGlassHostZip)
	stageArtifactFile(files, base+"winfsp.msi", WinFspMSI)
	if p, err := LookingGlassIDDZip(); err == nil && p != "" {
		if exe, err := extractZipEntrySuffix(p, "looking-glass-idd-setup.exe"); err == nil {
			files[base+"looking-glass-idd-setup.exe"] = exe
		}
	}
	if spec.EffectiveDriver() == "nvdriver-windows" {
		stageArtifactFile(files, base+"nvdriver-windows.msi", NVDriverWindowsMSI)
	}
}

func stageArtifactFile(files map[string][]byte, dest string, fetch func() (string, error)) {
	p, err := fetch()
	if err != nil || p == "" {
		return
	}
	if data, err := os.ReadFile(p); err == nil {
		files[dest] = data
	}
}

func extractZipEntrySuffix(zipPath, suffix string) ([]byte, error) {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = zr.Close() }()
	lowSuffix := strings.ToLower(suffix)
	for _, f := range zr.File {
		if strings.HasSuffix(strings.ToLower(f.Name), lowSuffix) {
			rc, err := f.Open()
			if err != nil {
				return nil, err
			}
			defer func() { _ = rc.Close() }()
			return io.ReadAll(rc)
		}
	}
	return nil, fmt.Errorf("entry %q not found in %s", suffix, zipPath)
}
