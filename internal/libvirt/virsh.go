// SPDX-License-Identifier: Apache-2.0

package libvirt

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// DefaultURI is the default libvirt connection URI.
const DefaultURI = "qemu:///system"

var (
	ipv4CIDRRE  = regexp.MustCompile(`\b(\d+\.\d+\.\d+\.\d+)/\d+`)
	spicePortRE = regexp.MustCompile(`<graphics type=['"]spice['"][^>]*port=['"](\d+)['"]`)
	colonPortRE = regexp.MustCompile(`:(\d+)$`)
)

// CommandRunner executes external host commands for testability.
type CommandRunner interface {
	Run(ctx context.Context, name string, args ...string) (string, error)
}

// OSRunner executes commands via os/exec.
type OSRunner struct{}

// Run executes a command and returns stdout (or combined output on error).
func (OSRunner) Run(ctx context.Context, name string, args ...string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cmd := exec.CommandContext(ctx, name, args...)
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = strings.TrimSpace(stdout.String())
		}
		if detail != "" {
			return stdout.String(), fmt.Errorf("%s %s: %s: %w", name, strings.Join(args, " "), detail, err)
		}
		return stdout.String(), fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
	}
	return stdout.String(), nil
}

// Virsh wraps standard libvirt virsh lifecycle commands.
type Virsh struct {
	URI    string
	Runner CommandRunner
}

// NewVirsh constructs a Virsh client using VMFE_VIRSH_URI or qemu:///system.
func NewVirsh() *Virsh {
	uri := strings.TrimSpace(os.Getenv("VMFE_VIRSH_URI"))
	if uri == "" {
		uri = DefaultURI
	}
	return &Virsh{URI: uri, Runner: OSRunner{}}
}

func (v *Virsh) uri() string {
	if v != nil && strings.TrimSpace(v.URI) != "" {
		return v.URI
	}
	return DefaultURI
}

func (v *Virsh) runner() CommandRunner {
	if v != nil && v.Runner != nil {
		return v.Runner
	}
	return OSRunner{}
}

// Run executes `virsh -c <uri> <args...>`.
func (v *Virsh) Run(ctx context.Context, args ...string) (string, error) {
	full := append([]string{"-c", v.uri()}, args...)
	out, err := v.runner().Run(ctx, "virsh", full...)
	return strings.TrimSpace(out), err
}

// Exists reports whether a libvirt domain is defined or active.
func (v *Virsh) Exists(ctx context.Context, name string) bool {
	_, err := v.Run(ctx, "dominfo", name)
	return err == nil
}

// DomState returns the lower-case libvirt domain state, or "" if absent.
func (v *Virsh) DomState(ctx context.Context, name string) string {
	out, err := v.Run(ctx, "domstate", name)
	if err != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(out))
}

// IsRunning reports whether the domain is currently running.
func (v *Virsh) IsRunning(ctx context.Context, name string) bool {
	return v.DomState(ctx, name) == "running"
}

// DomUUID returns the libvirt domain UUID.
func (v *Virsh) DomUUID(ctx context.Context, name string) (string, error) {
	return v.Run(ctx, "domuuid", name)
}

// Define registers a persistent domain from xmlPath.
func (v *Virsh) Define(ctx context.Context, xmlPath string) error {
	_, err := v.Run(ctx, "define", xmlPath)
	return err
}

// Autostart enables or disables libvirt host-boot autostart for a defined domain.
func (v *Virsh) Autostart(ctx context.Context, name string, enabled bool) error {
	if enabled {
		_, err := v.Run(ctx, "autostart", name)
		return err
	}
	_, err := v.Run(ctx, "autostart", "--disable", name)
	return err
}

// CreateTransient launches an ephemeral domain via `virsh create`.
func (v *Virsh) CreateTransient(ctx context.Context, xmlPath string) error {
	_, err := v.Run(ctx, "create", xmlPath)
	return err
}

// Start boots a defined domain.
func (v *Virsh) Start(ctx context.Context, name string) error {
	_, err := v.Run(ctx, "start", name)
	return err
}

// Destroy forces a running domain off if it exists.
func (v *Virsh) Destroy(ctx context.Context, name string) {
	if v.Exists(ctx, name) {
		_, _ = v.Run(ctx, "destroy", name)
	}
}

// Shutdown requests ACPI shutdown and optionally force-destroys after timeout.
func (v *Virsh) Shutdown(ctx context.Context, name string, timeout time.Duration, force bool) {
	if !v.IsRunning(ctx, name) {
		return
	}
	_, _ = v.Run(ctx, "shutdown", name)
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !v.IsRunning(ctx, name) {
			return
		}
		if err := SleepContext(ctx, time.Second); err != nil {
			break
		}
	}
	if force && v.IsRunning(ctx, name) {
		_, _ = v.Run(ctx, "destroy", name)
	}
}

// Undefine removes a domain definition (preserving or deleting NVRAM).
func (v *Virsh) Undefine(ctx context.Context, name string, removeNVRAM bool) {
	if !v.Exists(ctx, name) {
		return
	}
	if removeNVRAM {
		_, _ = v.Run(ctx, "undefine", name, "--nvram")
		return
	}
	if _, err := v.Run(ctx, "undefine", name, "--keep-nvram"); err != nil {
		_, _ = v.Run(ctx, "undefine", name)
	}
}

// DomXML returns the domain XML (active or inactive).
func (v *Virsh) DomXML(ctx context.Context, name string, inactive bool) (string, error) {
	if inactive {
		return v.Run(ctx, "dumpxml", name, "--inactive")
	}
	return v.Run(ctx, "dumpxml", name)
}

// DomIfAddr resolves the first non-loopback IPv4 address for a running domain.
func (v *Virsh) DomIfAddr(ctx context.Context, name string) string {
	for _, src := range []string{"lease", "agent", "arp"} {
		out, err := v.Run(ctx, "domifaddr", name, "--source", src)
		if err != nil {
			continue
		}
		if ip := firstNonLoopbackIPv4(out); ip != "" {
			return ip
		}
	}
	return ""
}

func firstNonLoopbackIPv4(text string) string {
	for _, line := range strings.Split(text, "\n") {
		if m := ipv4CIDRRE.FindStringSubmatch(line); m != nil && !strings.HasPrefix(m[1], "127.") {
			return m[1]
		}
	}
	return ""
}

// DomDisplay returns the active graphics URI for a domain.
func (v *Virsh) DomDisplay(ctx context.Context, name string) string {
	out, err := v.Run(ctx, "domdisplay", name)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

// SPICEPort parses the active SPICE TCP port from live domain XML or domdisplay.
func (v *Virsh) SPICEPort(ctx context.Context, name string) int {
	if xmlText, err := v.DomXML(ctx, name, false); err == nil {
		if p := parseRegexPort(spicePortRE, xmlText); p > 0 {
			return p
		}
	}
	if disp := v.DomDisplay(ctx, name); disp != "" {
		return parseRegexPort(colonPortRE, disp)
	}
	return 0
}

func parseRegexPort(re *regexp.Regexp, text string) int {
	m := re.FindStringSubmatch(text)
	if m == nil {
		return 0
	}
	p, err := strconv.Atoi(m[1])
	if err != nil || p <= 0 {
		return 0
	}
	return p
}

// SendKey injects a Linux keycode into a running domain.
func (v *Virsh) SendKey(ctx context.Context, name, key string) {
	if key == "" {
		key = "KEY_ENTER"
	}
	_, _ = v.Run(ctx, "send-key", name, "--codeset", "linux", "--holdtime", "50", key)
}

// ListNames returns defined or active domain names.
func (v *Virsh) ListNames(ctx context.Context, activeOnly bool) []string {
	args := []string{"list", "--name"}
	if !activeOnly {
		args = append(args, "--all")
	}
	out, err := v.Run(ctx, args...)
	if err != nil {
		return nil
	}
	var names []string
	for _, line := range strings.Split(out, "\n") {
		if s := strings.TrimSpace(line); s != "" {
			names = append(names, s)
		}
	}
	return names
}
