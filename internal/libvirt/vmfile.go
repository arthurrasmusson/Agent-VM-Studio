// SPDX-License-Identifier: Apache-2.0

package libvirt

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const defaultVMName = "vmfe-vm"

var (
	DriverChoices   = []string{"auto", "nvidia", "nvidia-windows", "nvdriver", "nvdriver-windows", "nouveau", "none"}
	FirmwareChoices = []string{"uefi", "uefi-secure", "bios", "seabios"}
	DisplayChoices  = []string{"looking-glass", "spice", "vnc", "none"}
	DiskBusChoices  = []string{"auto", "virtio", "sata", "scsi"}
	VideoChoices    = []string{"auto", "none", "virtio", "vga", "qxl"}
	OSChoices       = []string{"linux", "windows"}

	CloudAliases = map[string]string{
		"ubuntu:24.04":    "https://cloud-images.ubuntu.com/noble/current/noble-server-cloudimg-amd64.img",
		"ubuntu:noble":    "https://cloud-images.ubuntu.com/noble/current/noble-server-cloudimg-amd64.img",
		"ubuntu:22.04":    "https://cloud-images.ubuntu.com/jammy/current/jammy-server-cloudimg-amd64.img",
		"ubuntu:jammy":    "https://cloud-images.ubuntu.com/jammy/current/jammy-server-cloudimg-amd64.img",
		"debian:12":       "https://cloud.debian.org/images/cloud/bookworm/latest/debian-12-genericcloud-amd64.qcow2",
		"debian:bookworm": "https://cloud.debian.org/images/cloud/bookworm/latest/debian-12-genericcloud-amd64.qcow2",
	}

	vmfeCommentRE = regexp.MustCompile(`(?i)^#\s*vmfe\s*:\s*([A-Za-z0-9_.-]+)\s*(.*)$`)
	dockerInstrRE = regexp.MustCompile(`^([A-Za-z]+)\s*(.*)$`)
	cpuTopoRE     = regexp.MustCompile(`^(\d+)c(\d+)t(?:(\d+)s)?$`)
	sanitizeRE    = regexp.MustCompile(`[^a-zA-Z0-9_.-]`)
)

// Share describes a host-to-guest virtio-fs mount.
type Share struct {
	Host     string `json:"host" yaml:"host"`
	Guest    string `json:"guest,omitempty" yaml:"guest,omitempty"`
	Tag      string `json:"tag" yaml:"tag"`
	ReadOnly bool   `json:"readonly,omitempty" yaml:"readonly,omitempty"`
}

// GuestPath returns the effective guest mount path for the given guest OS.
func (s Share) GuestPath(guestOS string) string {
	if s.Guest != "" {
		return s.Guest
	}
	tag := firstNonEmpty(s.Tag, "vmfe")
	if guestOS == "windows" {
		return `C:\` + tag
	}
	return "/mnt/" + tag
}

// CommandHook represents a host lifecycle hook shell command.
type CommandHook struct {
	IsRoot  bool   `json:"is_root,omitempty" yaml:"is_root,omitempty"`
	Command string `json:"command,omitempty" yaml:"command,omitempty"`
}

// ShellString returns the shell command line for this hook.
func (h CommandHook) ShellString() string {
	return strings.TrimSpace(h.Command)
}

// USBDevice specifies a host USB device to pass through by vendor/product ID.
type USBDevice struct {
	Vendor  int `json:"vendor" yaml:"vendor"`
	Product int `json:"product" yaml:"product"`
}

// RunStep represents a Dockerfile RUN instruction executed during VM build.
type RunStep struct {
	Command string            `json:"command" yaml:"command"`
	Env     map[string]string `json:"env,omitempty" yaml:"env,omitempty"`
	Workdir string            `json:"workdir,omitempty" yaml:"workdir,omitempty"`
}

// CopyStep represents a Dockerfile COPY or ADD instruction.
type CopyStep struct {
	Instruction string `json:"instruction" yaml:"instruction"`
	Args        string `json:"args" yaml:"args"`
}

// CommandValue stores a Dockerfile CMD or ENTRYPOINT in either exec or shell form.
type CommandValue struct {
	Argv  []string `json:"argv,omitempty" yaml:"argv,omitempty"`
	Shell string   `json:"shell,omitempty" yaml:"shell,omitempty"`
}

// UnmarshalJSON accepts a JSON array of strings, a JSON string, or an object.
func (c *CommandValue) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	if strings.HasPrefix(trimmed, "[") {
		var list []string
		if err := json.Unmarshal(data, &list); err != nil {
			return err
		}
		c.Argv, c.Shell = list, ""
		return nil
	}
	if strings.HasPrefix(trimmed, `"`) {
		var s string
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		c.Argv, c.Shell = nil, s
		return nil
	}
	type alias CommandValue
	var a alias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	*c = CommandValue(a)
	return nil
}

// Empty reports whether neither exec nor shell form is set.
func (c *CommandValue) Empty() bool {
	return c == nil || (len(c.Argv) == 0 && c.Shell == "")
}

// VMSpec is the parsed specification from a VMfile (a standard Dockerfile with
// optional `# vmfe:` comment directives or `LABEL org.vmfe.*` entries).
type VMSpec struct {
	Name             string              `json:"name" yaml:"name"`
	OS               string              `json:"os" yaml:"os"`
	Image            string              `json:"image,omitempty" yaml:"image,omitempty"`
	ISO              string              `json:"iso,omitempty" yaml:"iso,omitempty"`
	Cores            int                 `json:"cores" yaml:"cores"`
	Threads          int                 `json:"threads" yaml:"threads"`
	Sockets          int                 `json:"sockets" yaml:"sockets"`
	MemoryMB         int                 `json:"memory_mb" yaml:"memory_mb"`
	DiskGB           int                 `json:"disk_gb,omitempty" yaml:"disk_gb,omitempty"`
	Kernel           string              `json:"kernel,omitempty" yaml:"kernel,omitempty"`
	Driver           string              `json:"driver" yaml:"driver"`
	DriverVersion    string              `json:"driver_version,omitempty" yaml:"driver_version,omitempty"`
	GPU              []string            `json:"gpu,omitempty" yaml:"gpu,omitempty"`
	Firmware         string              `json:"firmware" yaml:"firmware"`
	TPM              bool                `json:"tpm" yaml:"tpm"`
	Display          string              `json:"display" yaml:"display"`
	Shares           []Share             `json:"shares,omitempty" yaml:"shares,omitempty"`
	MicroVM          bool                `json:"microvm,omitempty" yaml:"microvm,omitempty"`
	Template         string              `json:"template,omitempty" yaml:"template,omitempty"`
	Disposable       bool                `json:"disposable,omitempty" yaml:"disposable,omitempty"`
	Docker           bool                `json:"docker,omitempty" yaml:"docker,omitempty"`
	DockerImages     []string            `json:"docker_images,omitempty" yaml:"docker_images,omitempty"`
	SSHPort          int                 `json:"ssh_port,omitempty" yaml:"ssh_port,omitempty"`
	SPICEPort        int                 `json:"spice_port,omitempty" yaml:"spice_port,omitempty"`
	StartupCommands  []CommandHook       `json:"startup_commands,omitempty" yaml:"startup_commands,omitempty"`
	TeardownCommands []CommandHook       `json:"teardown_commands,omitempty" yaml:"teardown_commands,omitempty"`
	GuestStart       []string            `json:"guest_start,omitempty" yaml:"guest_start,omitempty"`
	GuestStop        []string            `json:"guest_stop,omitempty" yaml:"guest_stop,omitempty"`
	GuestInstall     []string            `json:"guest_install,omitempty" yaml:"guest_install,omitempty"`
	GuestRun         []string            `json:"guest_run,omitempty" yaml:"guest_run,omitempty"`
	NICs             []map[string]string `json:"nics,omitempty" yaml:"nics,omitempty"`
	USB              []USBDevice         `json:"usb,omitempty" yaml:"usb,omitempty"`
	BlacklistPCI     []string            `json:"blacklist_pci,omitempty" yaml:"blacklist_pci,omitempty"`
	DiskBus          string              `json:"disk_bus" yaml:"disk_bus"`
	Video            string              `json:"video" yaml:"video"`
	User             string              `json:"user,omitempty" yaml:"user,omitempty"`
	Password         string              `json:"password,omitempty" yaml:"password,omitempty"`
	Lang             string              `json:"lang,omitempty" yaml:"lang,omitempty"`
	ProductKey       string              `json:"product_key,omitempty" yaml:"product_key,omitempty"`
	Install          bool                `json:"install,omitempty" yaml:"install,omitempty"`
	Airgapped        bool                `json:"airgapped,omitempty" yaml:"airgapped,omitempty"`
	Desktop          string              `json:"desktop,omitempty" yaml:"desktop,omitempty"`
	HostDriver       string              `json:"host_driver,omitempty" yaml:"host_driver,omitempty"`
	Autostart        bool                `json:"autostart,omitempty" yaml:"autostart,omitempty"`
	Workdir          string              `json:"workdir,omitempty" yaml:"workdir,omitempty"`
	Env              map[string]string   `json:"env,omitempty" yaml:"env,omitempty"`
	Labels           map[string]string   `json:"labels,omitempty" yaml:"labels,omitempty"`
	Cmd              *CommandValue       `json:"cmd,omitempty" yaml:"cmd,omitempty"`
	Entrypoint       *CommandValue       `json:"entrypoint,omitempty" yaml:"entrypoint,omitempty"`
	RunSteps         []RunStep           `json:"run_steps,omitempty" yaml:"run_steps,omitempty"`
	CopySteps        []CopyStep          `json:"copy_steps,omitempty" yaml:"copy_steps,omitempty"`
	DockerLines      []string            `json:"docker_lines,omitempty" yaml:"docker_lines,omitempty"`
	FromImage        string              `json:"from_image,omitempty" yaml:"from_image,omitempty"`
	SourcePath       string              `json:"source_path,omitempty" yaml:"source_path,omitempty"`
}

// DefaultVMSpec returns a VMSpec initialized with standard defaults.
func DefaultVMSpec() VMSpec {
	return VMSpec{
		Name:       defaultVMName,
		OS:         "linux",
		Cores:      4,
		Threads:    1,
		Sockets:    1,
		MemoryMB:   4096,
		Driver:     "auto",
		Firmware:   "uefi",
		TPM:        true,
		Display:    "spice",
		SSHPort:    22,
		DiskBus:    "auto",
		Video:      "auto",
		Password:   "vmfe",
		Lang:       "en-US",
		HostDriver: "nvidia",
		Workdir:    "/",
		Env:        map[string]string{},
		Labels:     map[string]string{},
	}
}

// IsWindows reports whether the spec targets a Windows guest.
func (s VMSpec) IsWindows() bool {
	if s.OS == "windows" {
		return true
	}
	if s.OS == "linux" {
		return false
	}
	txt := strings.ToLower(s.Image + " " + s.ISO + " " + s.FromImage)
	return strings.Contains(txt, "windows") || strings.Contains(txt, "win10") || strings.Contains(txt, "win11")
}

// EffectiveOS returns "windows" or "linux".
func (s VMSpec) EffectiveOS() string {
	if s.IsWindows() {
		return "windows"
	}
	return "linux"
}

// EffectiveDiskGB returns the configured disk size or the OS default (64 GiB Windows, 20 GiB Linux).
func (s VMSpec) EffectiveDiskGB() int {
	if s.DiskGB > 0 {
		return s.DiskGB
	}
	if s.MicroVM {
		return 8
	}
	if s.IsWindows() {
		return 64
	}
	return 20
}

// VCPUs returns the total vCPU count.
func (s VMSpec) VCPUs() int {
	n := s.Cores * s.Threads * s.Sockets
	if n < 1 {
		return 1
	}
	return n
}

// EffectiveDriver resolves "auto" to "nvidia" when GPUs are attached, else "none".
func (s VMSpec) EffectiveDriver() string {
	if s.Driver == "auto" || s.Driver == "" {
		if len(s.GPU) > 0 {
			return "nvidia"
		}
		return "none"
	}
	return s.Driver
}

// GuestUser returns the default guest login username.
func (s VMSpec) GuestUser() string {
	if s.User != "" {
		return s.User
	}
	if s.IsWindows() {
		return "vmfe"
	}
	return "ubuntu"
}

// GuestShare returns the primary virtio-fs share if configured.
func (s VMSpec) GuestShare() *Share {
	if len(s.Shares) == 0 {
		return nil
	}
	sh := s.Shares[0]
	return &sh
}

// DefaultCommand combines ENTRYPOINT and CMD into a runnable CommandValue.
func (s VMSpec) DefaultCommand() *CommandValue {
	ep, cm := s.Entrypoint, s.Cmd
	if !ep.Empty() && !cm.Empty() {
		if len(ep.Argv) > 0 && len(cm.Argv) > 0 {
			argv := append(append([]string(nil), ep.Argv...), cm.Argv...)
			return &CommandValue{Argv: argv}
		}
		return &CommandValue{Shell: strings.TrimSpace(ep.Shell + " " + cm.Shell)}
	}
	if !ep.Empty() {
		return ep
	}
	if !cm.Empty() {
		return cm
	}
	return nil
}

// Clone returns a deep copy of the VMSpec via JSON round-trip.
func (s VMSpec) Clone() VMSpec {
	raw, _ := json.Marshal(s)
	var out VMSpec
	_ = json.Unmarshal(raw, &out)
	if out.Env == nil {
		out.Env = map[string]string{}
	}
	if out.Labels == nil {
		out.Labels = map[string]string{}
	}
	return out
}

// ParseVMfile loads and parses a VMfile (or directory containing VMfile / Dockerfile / Containerfile).
func ParseVMfile(path string) (VMSpec, error) {
	p, err := resolveVMfilePath(path)
	if err != nil {
		return VMSpec{}, err
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return VMSpec{}, err
	}
	abs, _ := filepath.Abs(p)
	spec, err := ParseVMfileText(string(raw), abs)
	if err != nil {
		return VMSpec{}, err
	}
	if spec.Name == defaultVMName {
		spec.Name = inferVMfileName(p)
	}
	return spec, nil
}

func resolveVMfilePath(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("VMfile not found: %s", path)
	}
	if !info.IsDir() {
		return path, nil
	}
	for _, cand := range []string{"VMfile", "vmfile", "Dockerfile", "Containerfile"} {
		full := filepath.Join(path, cand)
		if _, err := os.Stat(full); err == nil {
			return full, nil
		}
	}
	return "", fmt.Errorf("no VMfile/Dockerfile found in %s", path)
}

func inferVMfileName(p string) string {
	base := strings.ToLower(filepath.Base(p))
	raw := strings.TrimSuffix(filepath.Base(p), filepath.Ext(p))
	if base == "dockerfile" || base == "vmfile" || base == "containerfile" {
		raw = filepath.Base(filepath.Dir(p))
	}
	return sanitizeRE.ReplaceAllString(raw, "-")
}

// ParseVMfileText parses VMfile source text into a VMSpec.
func ParseVMfileText(text, sourcePath string) (VMSpec, error) {
	spec := DefaultVMSpec()
	spec.SourcePath = sourcePath
	logical, directives := splitLogicalLines(text)
	for _, d := range directives {
		if err := applyVMFEDirective(&spec, d[0], d[1]); err != nil {
			return VMSpec{}, err
		}
	}
	for _, line := range logical {
		if err := applyDockerLine(&spec, line); err != nil {
			return VMSpec{}, err
		}
	}
	if strings.HasPrefix(strings.ToLower(spec.Image), "windows") {
		spec.OS = "windows"
	}
	return spec, nil
}

func splitLogicalLines(text string) ([]string, [][2]string) {
	var logical []string
	var directives [][2]string
	var buf strings.Builder
	cont := false
	for _, raw := range strings.Split(text, "\n") {
		if !cont {
			if dir, skip := inspectNonContinuationLine(raw); skip {
				if dir[0] != "" {
					directives = append(directives, dir)
				}
				continue
			}
		}
		trimmed := strings.TrimRight(raw, " \t\r")
		if strings.HasSuffix(trimmed, `\`) {
			buf.WriteString(strings.TrimSpace(strings.TrimSuffix(trimmed, `\`)))
			buf.WriteByte(' ')
			cont = true
			continue
		}
		buf.WriteString(strings.TrimSpace(trimmed))
		logical = append(logical, strings.TrimSpace(buf.String()))
		buf.Reset()
		cont = false
	}
	if s := strings.TrimSpace(buf.String()); s != "" {
		logical = append(logical, s)
	}
	return logical, directives
}

func inspectNonContinuationLine(raw string) ([2]string, bool) {
	st := strings.TrimSpace(raw)
	if m := vmfeCommentRE.FindStringSubmatch(st); m != nil {
		return [2]string{m[1], strings.TrimSpace(m[2])}, true
	}
	if st == "" || strings.HasPrefix(st, "#") {
		return [2]string{}, true
	}
	return [2]string{}, false
}

func applyDockerLine(spec *VMSpec, line string) error {
	m := dockerInstrRE.FindStringSubmatch(line)
	if m == nil {
		return nil
	}
	instr := strings.ToUpper(m[1])
	args := strings.TrimSpace(m[2])
	spec.DockerLines = append(spec.DockerLines, line)
	switch instr {
	case "FROM":
		applyFromInstr(spec, args)
	case "ENV":
		applyEnvInstr(spec, args)
	case "ARG":
		k, v, _ := strings.Cut(args, "=")
		if _, exists := spec.Env[strings.TrimSpace(k)]; !exists {
			spec.Env[strings.TrimSpace(k)] = unquote(v)
		}
	case "WORKDIR":
		if w := unquote(args); w != "" {
			spec.Workdir = w
		}
	case "LABEL":
		return applyLabelInstr(spec, args)
	case "CMD":
		spec.Cmd = parseCmdValue(args)
	case "ENTRYPOINT":
		spec.Entrypoint = parseCmdValue(args)
	case "RUN":
		spec.RunSteps = append(spec.RunSteps, RunStep{Command: args, Env: cloneStringMap(spec.Env), Workdir: spec.Workdir})
	case "COPY", "ADD":
		spec.CopySteps = append(spec.CopySteps, CopyStep{Instruction: instr, Args: args})
	case "VOLUME":
		if _, ok := spec.Labels["vmfe.volumes"]; !ok {
			spec.Labels["vmfe.volumes"] = args
		}
	}
	return nil
}

func applyFromInstr(spec *VMSpec, args string) {
	tok := firstFromImageToken(args)
	if tok == "" {
		return
	}
	if spec.FromImage == "" {
		spec.FromImage = tok
	}
	if spec.Image == "" && spec.ISO == "" {
		spec.Image = tok
		if strings.Contains(strings.ToLower(tok), "windows") {
			spec.OS = "windows"
		}
	}
}

func firstFromImageToken(args string) string {
	for _, tok := range strings.Fields(args) {
		if !strings.HasPrefix(tok, "--") {
			return tok
		}
	}
	return ""
}

func applyEnvInstr(spec *VMSpec, args string) {
	if !strings.Contains(args, "=") {
		k, v, _ := strings.Cut(args, " ")
		spec.Env[k] = strings.TrimSpace(v)
		return
	}
	for _, part := range splitShellWords(args) {
		if k, v, ok := strings.Cut(part, "="); ok {
			spec.Env[k] = v
		}
	}
}

func applyLabelInstr(spec *VMSpec, args string) error {
	for _, part := range splitShellWords(args) {
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		spec.Labels[k] = v
		if key, ok := strings.CutPrefix(k, "org.vmfe."); ok {
			if err := applyVMFEDirective(spec, key, v); err != nil {
				return err
			}
		}
	}
	return nil
}

func parseCmdValue(args string) *CommandValue {
	a := strings.TrimSpace(args)
	if strings.HasPrefix(a, "[") {
		var list []string
		if err := json.Unmarshal([]byte(a), &list); err == nil {
			return &CommandValue{Argv: list}
		}
	}
	return &CommandValue{Shell: a}
}

func applyVMFEDirective(s *VMSpec, key, val string) error {
	k := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(key)), "-", "_")
	v := strings.TrimSpace(val)
	if handled, err := applySimpleField(s, k, v); handled || err != nil {
		return err
	}
	if handled, err := applyHardwareField(s, k, v); handled || err != nil {
		return err
	}
	if handled, err := applyHookField(s, k, v); handled || err != nil {
		return err
	}
	return fmt.Errorf("unknown vmfe directive %q", key)
}

func applySimpleField(s *VMSpec, k, v string) (bool, error) {
	switch k {
	case "name", "vm_name":
		s.Name = unquote(v)
	case "image":
		s.Image = unquote(v)
	case "iso":
		s.ISO = ExpandPath(unquote(v))
	case "kernel":
		s.Kernel = unquote(v)
	case "user", "run_user":
		s.User = unquote(v)
	case "password":
		s.Password = unquote(v)
	case "lang":
		s.Lang = unquote(v)
	case "product_key":
		s.ProductKey = unquote(v)
	case "host_driver":
		s.HostDriver = unquote(v)
	case "os":
		return true, setChoice(&s.OS, strings.ToLower(v), OSChoices, "os")
	case "template":
		s.Template = unquote(v)
	case "disposable":
		return true, applyDisposable(s, v)
	case "docker":
		return true, setBool(&s.Docker, v, k)
	case "docker_image":
		s.DockerImages = append(s.DockerImages, unquote(v))
	case "install":
		return true, setBool(&s.Install, v, k)
	case "autostart":
		return true, setBool(&s.Autostart, v, k)
	default:
		return false, nil
	}
	return true, nil
}

func applyHardwareField(s *VMSpec, k, v string) (bool, error) {
	switch k {
	case "cpu", "cpus":
		return true, applyCPUTopology(s, v)
	case "memory", "mem":
		n, err := ParseMiB(v)
		s.MemoryMB = n
		return true, err
	case "disk", "size", "disk_size":
		n, err := ParseGiB(v)
		s.DiskGB = n
		return true, err
	case "driver":
		return true, applyDriverDirective(s, v)
	case "gpu", "vgpu":
		s.GPU = append(s.GPU, strings.Fields(v)...)
	case "firmware":
		return true, applyFirmwareDirective(s, v)
	case "tpm":
		return true, setBool(&s.TPM, v, k)
	case "display":
		return true, setChoice(&s.Display, strings.ToLower(v), DisplayChoices, "display")
	case "looking_glass":
		b, err := parseBool(v, k)
		if err == nil {
			s.Display = "spice"
			if b {
				s.Display = "looking-glass"
			}
		}
		return true, err
	case "share":
		s.Shares = append(s.Shares, ParseShare(unquote(v)))
	case "microvm":
		return true, applyMicroVMDirective(s, v)
	case "ssh_port", "spice_port":
		return true, applyPortDirective(s, k, v)
	case "nic":
		s.NICs = append(s.NICs, parseKVComma(v))
	case "airgap", "airgapped":
		b, err := parseBool(v, k)
		if err == nil {
			s.Airgapped = b
		}
		return true, err
	case "desktop":
		s.Desktop = strings.ToLower(unquote(v))
	case "usb":
		return true, applyUSBDirective(s, v)
	case "blacklist_pci":
		s.BlacklistPCI = append(s.BlacklistPCI, strings.ToLower(v))
	case "disk_bus":
		return true, setChoice(&s.DiskBus, strings.ToLower(v), DiskBusChoices, "disk_bus")
	case "video":
		return true, setChoice(&s.Video, strings.ToLower(v), VideoChoices, "video")
	default:
		return false, nil
	}
	return true, nil
}

func applyHookField(s *VMSpec, k, v string) (bool, error) {
	switch k {
	case "hook_start", "startup_command":
		s.StartupCommands = append(s.StartupCommands, parseCommandHook(v))
	case "hook_stop", "teardown_command":
		s.TeardownCommands = append(s.TeardownCommands, parseCommandHook(v))
	case "guest_start":
		s.GuestStart = append(s.GuestStart, v)
	case "guest_stop":
		s.GuestStop = append(s.GuestStop, v)
	case "guest_install":
		s.GuestInstall = append(s.GuestInstall, v)
	case "guest_run":
		s.GuestRun = append(s.GuestRun, v)
	default:
		return false, nil
	}
	return true, nil
}

func applyCPUTopology(s *VMSpec, raw string) error {
	lv := strings.ToLower(raw)
	if m := cpuTopoRE.FindStringSubmatch(lv); m != nil {
		s.Cores, _ = strconv.Atoi(m[1])
		s.Threads, _ = strconv.Atoi(m[2])
		s.Sockets = 1
		if m[3] != "" {
			s.Sockets, _ = strconv.Atoi(m[3])
		}
		return nil
	}
	if strings.Contains(lv, "=") {
		kv := parseKVComma(lv)
		applyOptInt(&s.Cores, kv["cores"])
		applyOptInt(&s.Threads, kv["threads"])
		applyOptInt(&s.Sockets, kv["sockets"])
		return nil
	}
	n, err := strconv.Atoi(lv)
	if err != nil {
		return fmt.Errorf("invalid cpu specification %q (examples: 4, 4c1t, cores=4,threads=1)", raw)
	}
	if n < 1 {
		n = 1
	}
	s.Cores, s.Threads, s.Sockets = n, 1, 1
	return nil
}

func applyOptInt(dst *int, raw string) {
	if raw == "" {
		return
	}
	if n, err := strconv.Atoi(raw); err == nil && n > 0 {
		*dst = n
	}
}

func applyDriverDirective(s *VMSpec, raw string) error {
	dv := unquote(raw)
	if base, ver, ok := strings.Cut(dv, "@"); ok {
		dv = base
		s.DriverVersion = ver
	}
	return setChoice(&s.Driver, dv, DriverChoices, "driver")
}

func applyFirmwareDirective(s *VMSpec, raw string) error {
	if err := setChoice(&s.Firmware, strings.ToLower(raw), FirmwareChoices, "firmware"); err != nil {
		return err
	}
	if s.Firmware == "bios" || s.Firmware == "seabios" {
		s.TPM = false
	}
	return nil
}

func applyMicroVMDirective(s *VMSpec, raw string) error {
	b, err := parseBool(raw, "microvm")
	if err != nil {
		return err
	}
	s.MicroVM = b
	if b {
		s.Cores = min(s.Cores, 2)
		s.MemoryMB = min(s.MemoryMB, 2048)
		if s.DiskGB > 0 {
			s.DiskGB = min(s.DiskGB, 8)
		}
		if s.Display == "looking-glass" && !s.IsWindows() {
			s.Display = "spice"
		}
	}
	return nil
}

func applyDisposable(s *VMSpec, raw string) error {
	switch strings.ToLower(raw) {
	case "0", "false", "no", "off":
		s.Disposable = false
	case "1", "true", "yes", "on":
		s.Disposable = true
	default:
		s.Disposable = true
		s.Template = unquote(raw)
	}
	return nil
}

func applyPortDirective(s *VMSpec, key, raw string) error {
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > 65535 {
		return fmt.Errorf("invalid %s %q (must be 1..65535)", key, raw)
	}
	if key == "ssh_port" {
		s.SSHPort = n
	} else {
		s.SPICEPort = n
	}
	return nil
}

func applyUSBDirective(s *VMSpec, raw string) error {
	lv := strings.ToLower(raw)
	if strings.Contains(lv, "=") {
		kv := parseKVComma(lv)
		v, err := parseHexOrDec(kv["vendor"])
		if err != nil {
			return err
		}
		p, err := parseHexOrDec(kv["product"])
		if err != nil {
			return err
		}
		s.USB = append(s.USB, USBDevice{Vendor: v, Product: p})
		return nil
	}
	sep := ":"
	if !strings.Contains(lv, ":") {
		sep = ","
	}
	a, b, ok := strings.Cut(lv, sep)
	if !ok {
		return fmt.Errorf("invalid usb specification %q (use vendor:product hex)", raw)
	}
	v, err := strconv.ParseInt(strings.TrimPrefix(a, "0x"), 16, 32)
	if err != nil {
		return fmt.Errorf("invalid usb vendor %q", a)
	}
	p, err := strconv.ParseInt(strings.TrimPrefix(b, "0x"), 16, 32)
	if err != nil {
		return fmt.Errorf("invalid usb product %q", b)
	}
	s.USB = append(s.USB, USBDevice{Vendor: int(v), Product: int(p)})
	return nil
}

func parseHexOrDec(raw string) (int, error) {
	if raw == "" {
		return 0, nil
	}
	if strings.HasPrefix(raw, "0x") {
		v, err := strconv.ParseInt(raw[2:], 16, 32)
		return int(v), err
	}
	return strconv.Atoi(raw)
}

// ParseShare parses `# vmfe: share <host>[:<guest>[:<tag>[:ro|rw]]]`.
func ParseShare(raw string) Share {
	parts := strings.Split(raw, ":")
	host := ExpandPath(parts[0])
	if len(parts) == 1 {
		return Share{Host: host, Tag: "vmfe"}
	}
	if isWindowsDriveGuest(parts) {
		return parseWindowsDriveShare(host, parts)
	}
	return parseUnixGuestShare(host, parts)
}

func isWindowsDriveGuest(parts []string) bool {
	return len(parts) >= 3 && len(parts[1]) == 1 && (strings.HasPrefix(parts[2], `\`) || strings.HasPrefix(parts[2], "/"))
}

func parseWindowsDriveShare(host string, parts []string) Share {
	tag := "vmfe"
	if len(parts) >= 4 && parts[3] != "" {
		tag = parts[3]
	}
	return Share{Host: host, Guest: parts[1] + ":" + parts[2], Tag: tag, ReadOnly: len(parts) >= 5 && isRO(parts[4])}
}

func parseUnixGuestShare(host string, parts []string) Share {
	if len(parts) == 2 {
		if parts[1] == "ro" || parts[1] == "rw" || parts[1] == "readonly" {
			return Share{Host: host, Tag: "vmfe", ReadOnly: parts[1] != "rw"}
		}
		return Share{Host: host, Guest: parts[1], Tag: "vmfe"}
	}
	if len(parts) == 3 {
		if parts[2] == "ro" || parts[2] == "rw" {
			return Share{Host: host, Guest: parts[1], Tag: "vmfe", ReadOnly: parts[2] == "ro"}
		}
		return Share{Host: host, Guest: parts[1], Tag: firstNonEmpty(parts[2], "vmfe")}
	}
	return Share{Host: host, Guest: parts[1], Tag: firstNonEmpty(parts[2], "vmfe"), ReadOnly: isRO(parts[3])}
}

func isRO(s string) bool {
	switch strings.ToLower(s) {
	case "ro", "readonly", "1", "true":
		return true
	}
	return false
}

// ToDockerfile emits a strictly standard Dockerfile without vmfe comments.
func (s VMSpec) ToDockerfile() string {
	lines := append([]string(nil), s.DockerLines...)
	if len(lines) == 0 {
		lines = s.synthDockerLines()
	}
	return strings.TrimRight(strings.Join(lines, "\n"), "\n") + "\n"
}

func (s VMSpec) synthDockerLines() []string {
	lines := []string{"FROM " + s.synthBaseImage()}
	if s.Workdir != "" && s.Workdir != "/" {
		lines = append(lines, "WORKDIR "+s.Workdir)
	}
	lines = appendSortedEnvLines(lines, s.Env)
	for _, r := range s.RunSteps {
		lines = append(lines, "RUN "+r.Command)
	}
	if line := formatDockerCMD(s.Cmd); line != "" {
		lines = append(lines, line)
	}
	return lines
}

func (s VMSpec) synthBaseImage() string {
	if s.FromImage != "" {
		return s.FromImage
	}
	if s.Image != "" {
		return s.Image
	}
	if s.IsWindows() {
		return "windows:10"
	}
	return "ubuntu:24.04"
}

func appendSortedEnvLines(lines []string, env map[string]string) []string {
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		b, _ := json.Marshal(env[k])
		lines = append(lines, fmt.Sprintf("ENV %s=%s", k, string(b)))
	}
	return lines
}

func formatDockerCMD(cmd *CommandValue) string {
	if cmd.Empty() {
		return ""
	}
	if len(cmd.Argv) > 0 {
		b, _ := json.Marshal(cmd.Argv)
		return "CMD " + string(b)
	}
	return "CMD " + cmd.Shell
}

// ToVMfile renders the VMSpec back into a portable VMfile string.
func (s VMSpec) ToVMfile() string {
	src := "spec"
	if s.SourcePath != "" {
		src = filepath.Base(s.SourcePath)
	}
	out := []string{"# Generated by vmfe from " + src, ""}
	out = append(out, s.metaDirectiveLines()...)
	out = append(out, s.resourceDirectiveLines()...)
	out = append(out, "")
	if len(s.DockerLines) > 0 {
		out = append(out, s.DockerLines...)
	} else {
		out = append(out, s.synthDockerLines()...)
	}
	return strings.TrimRight(strings.Join(out, "\n"), "\n") + "\n"
}

func (s VMSpec) metaDirectiveLines() []string {
	cpu := fmt.Sprintf("%dc%dt", s.Cores, s.Threads)
	if s.Sockets != 1 {
		cpu += fmt.Sprintf("%ds", s.Sockets)
	}
	drv := s.Driver
	if s.DriverVersion != "" {
		drv += "@" + s.DriverVersion
	}
	pairs := [][2]string{
		{"name", s.Name}, {"os", s.OS}, {"image", s.Image}, {"iso", s.ISO},
		{"cpu", cpu}, {"memory", fmt.Sprintf("%dM", s.MemoryMB)}, {"disk", fmt.Sprintf("%dG", s.EffectiveDiskGB())},
		{"kernel", s.Kernel}, {"driver", drv}, {"firmware", s.Firmware},
		{"tpm", strconv.FormatBool(s.TPM)}, {"display", s.Display},
		{"microvm", strconv.FormatBool(s.MicroVM)}, {"template", s.Template},
		{"docker", strconv.FormatBool(s.Docker)}, {"disk_bus", s.DiskBus},
		{"video", s.Video}, {"host_driver", s.HostDriver}, {"user", s.User},
		{"password", s.Password}, {"lang", s.Lang}, {"product_key", s.ProductKey},
	}
	var out []string
	for _, kv := range pairs {
		if kv[1] != "" && kv[1] != "false" {
			out = append(out, "# vmfe: "+kv[0]+" "+kv[1])
		}
	}
	if s.Disposable {
		out = append(out, "# vmfe: disposable true")
	}
	if s.Autostart {
		out = append(out, "# vmfe: autostart true")
	}
	if s.SSHPort != 0 && s.SSHPort != 22 {
		out = append(out, fmt.Sprintf("# vmfe: ssh_port %d", s.SSHPort))
	}
	if s.SPICEPort > 0 {
		out = append(out, fmt.Sprintf("# vmfe: spice_port %d", s.SPICEPort))
	}
	return out
}

func (s VMSpec) resourceDirectiveLines() []string {
	var out []string
	for _, g := range s.GPU {
		out = append(out, "# vmfe: gpu "+g)
	}
	for _, sh := range s.Shares {
		out = append(out, "# vmfe: share "+formatShareDirective(sh))
	}
	for _, img := range s.DockerImages {
		out = append(out, "# vmfe: docker_image "+img)
	}
	out = appendHooks(out, "hook_start", s.StartupCommands)
	out = appendHooks(out, "hook_stop", s.TeardownCommands)
	out = appendGuestHooks(out, "guest_start", s.GuestStart)
	out = appendGuestHooks(out, "guest_stop", s.GuestStop)
	out = appendGuestHooks(out, "guest_install", s.GuestInstall)
	out = appendGuestHooks(out, "guest_run", s.GuestRun)
	for _, n := range s.NICs {
		out = append(out, "# vmfe: nic "+formatKVComma(n))
	}
	for _, u := range s.USB {
		out = append(out, fmt.Sprintf("# vmfe: usb %04x:%04x", u.Vendor, u.Product))
	}
	for _, b := range s.BlacklistPCI {
		out = append(out, "# vmfe: blacklist_pci "+b)
	}
	return out
}

func formatShareDirective(sh Share) string {
	if sh.Guest == "" && (sh.Tag == "" || sh.Tag == "vmfe") && !sh.ReadOnly {
		return sh.Host
	}
	tag := firstNonEmpty(sh.Tag, "vmfe")
	tail := ":" + sh.Guest + ":" + tag
	if sh.ReadOnly {
		tail += ":ro"
	}
	return sh.Host + tail
}

func appendHooks(out []string, key string, hooks []CommandHook) []string {
	for _, h := range hooks {
		cmd := h.ShellString()
		if cmd == "" {
			continue
		}
		if h.IsRoot {
			cmd = "sudo: " + cmd
		}
		out = append(out, "# vmfe: "+key+" "+cmd)
	}
	return out
}

func appendGuestHooks(out []string, key string, cmds []string) []string {
	for _, c := range cmds {
		out = append(out, "# vmfe: "+key+" "+c)
	}
	return out
}

func parseCommandHook(raw string) CommandHook {
	s := strings.TrimSpace(unquote(raw))
	if rest, ok := strings.CutPrefix(s, "sudo:"); ok {
		return CommandHook{IsRoot: true, Command: strings.TrimSpace(rest)}
	}
	return CommandHook{Command: s}
}

func unquote(v string) string {
	v = strings.TrimSpace(v)
	if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
		return v[1 : len(v)-1]
	}
	return v
}

func parseBool(v, key string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on", "y":
		return true, nil
	case "0", "false", "no", "off", "n", "":
		return false, nil
	default:
		return false, fmt.Errorf("invalid boolean for %s: %q", key, v)
	}
}

func setBool(dst *bool, v, key string) error {
	b, err := parseBool(v, key)
	if err == nil {
		*dst = b
	}
	return err
}

func setChoice(dst *string, val string, choices []string, label string) error {
	for _, c := range choices {
		if c == val {
			*dst = val
			return nil
		}
	}
	return fmt.Errorf("invalid %s %q (valid: %s)", label, val, strings.Join(choices, ", "))
}

func parseKVComma(raw string) map[string]string {
	out := map[string]string{}
	for _, item := range strings.Split(raw, ",") {
		if k, v, ok := strings.Cut(item, "="); ok {
			out[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
		}
	}
	return out
}

func formatKVComma(m map[string]string) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+m[k])
	}
	return strings.Join(parts, ",")
}

func cloneStringMap(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

// ShellQuote quotes a single POSIX shell argument safely.
func ShellQuote(s string) string {
	if s == "" {
		return "''"
	}
	safe := true
	for _, r := range s {
		if !isSafeShellRune(r) {
			safe = false
			break
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

// PowerShellQuote quotes a single-quoted PowerShell literal safely.
func PowerShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

func isSafeShellRune(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
		(r >= '0' && r <= '9') || strings.ContainsRune("_@%+=:,./-", r)
}

type shellWordState struct {
	out     []string
	cur     strings.Builder
	quote   rune
	inTok   bool
	escaped bool
}

func (st *shellWordState) step(r rune) {
	if st.escaped {
		st.cur.WriteRune(r)
		st.escaped, st.inTok = false, true
		return
	}
	if r == '\\' && st.quote != '\'' {
		st.escaped = true
		return
	}
	if st.quote != 0 {
		if r == st.quote {
			st.quote = 0
		} else {
			st.cur.WriteRune(r)
		}
		return
	}
	st.stepUnquoted(r)
}

func (st *shellWordState) stepUnquoted(r rune) {
	switch r {
	case '\'', '"':
		st.quote, st.inTok = r, true
	case ' ', '\t':
		if st.inTok {
			st.out = append(st.out, st.cur.String())
			st.cur.Reset()
			st.inTok = false
		}
	default:
		st.cur.WriteRune(r)
		st.inTok = true
	}
}

func splitShellWords(s string) []string {
	var st shellWordState
	for _, r := range s {
		st.step(r)
	}
	if st.inTok {
		st.out = append(st.out, st.cur.String())
	}
	return st.out
}
