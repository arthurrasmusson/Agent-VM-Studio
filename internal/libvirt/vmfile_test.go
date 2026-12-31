// SPDX-License-Identifier: Apache-2.0

package libvirt

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseVMfileDirectivesAndLabels(t *testing.T) {
	src := `
# vmfe: name cuda-box
# vmfe: os linux
# vmfe: cpu 4c2t
# vmfe: memory 8G
# vmfe: disk 40G
# vmfe: gpu vgsp:2g
# vmfe: driver nvidia@570.144
# vmfe: display spice
# vmfe: share /tmp/work:/mnt/work:work:ro
# vmfe: usb 046d:c52b
# vmfe: docker true
# vmfe: docker_image alpine:3.20
# vmfe: hook_start echo starting #name# | cat
# vmfe: hook_stop sudo: echo stopping #name#
# vmfe: guest_start echo guest-up
# vmfe: autostart true

FROM ubuntu:24.04
LABEL org.vmfe.tpm=true
ENV FOO=bar
WORKDIR /opt/app
RUN echo hello > /opt/ready
CMD ["/bin/cat", "/opt/ready"]
`
	spec, err := ParseVMfileText(src, "/tmp/VMfile")
	if err != nil {
		t.Fatalf("ParseVMfileText failed: %v", err)
	}
	assertEqual(t, spec.Name, "cuda-box")
	assertEqual(t, spec.VCPUs(), 8)
	assertEqual(t, spec.MemoryMB, 8192)
	assertEqual(t, spec.EffectiveDiskGB(), 40)
	assertEqual(t, spec.Driver, "nvidia")
	assertEqual(t, spec.DriverVersion, "570.144")
	assertEqual(t, spec.EffectiveDriver(), "nvidia")
	assertEqual(t, spec.Display, "spice")
	assertEqual(t, spec.Autostart, true)
	assertEqual(t, len(spec.GPU), 1)
	assertEqual(t, spec.GPU[0], "vgsp:2g")
	assertEqual(t, len(spec.Shares), 1)
	assertEqual(t, spec.Shares[0].Tag, "work")
	assertEqual(t, spec.Shares[0].ReadOnly, true)
	assertEqual(t, len(spec.USB), 1)
	assertEqual(t, spec.USB[0].Vendor, 0x046d)
	assertEqual(t, spec.USB[0].Product, 0xc52b)
	assertEqual(t, len(spec.StartupCommands), 1)
	assertEqual(t, spec.StartupCommands[0].ShellString(), "echo starting #name# | cat")
	assertEqual(t, len(spec.TeardownCommands), 1)
	assertEqual(t, spec.TeardownCommands[0].IsRoot, true)
	assertEqual(t, spec.TeardownCommands[0].ShellString(), "echo stopping #name#")
	assertEqual(t, spec.Workdir, "/opt/app")
	assertEqual(t, spec.Env["FOO"], "bar")
	assertEqual(t, len(spec.RunSteps), 1)
	def := spec.DefaultCommand()
	if def == nil || len(def.Argv) != 2 || def.Argv[0] != "/bin/cat" {
		t.Fatalf("unexpected default command: %+v", def)
	}
}

func TestToDockerfileExcludesVMFEComments(t *testing.T) {
	spec, err := ParseVMfileText("# vmfe: name demo\n# vmfe: microvm 1\nFROM ubuntu:24.04\nRUN echo ok\n", "")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	df := spec.ToDockerfile()
	if strings.Contains(df, "# vmfe:") {
		t.Fatalf("Dockerfile output leaked vmfe comment:\n%s", df)
	}
	if !strings.Contains(df, "FROM ubuntu:24.04") || !strings.Contains(df, "RUN echo ok") {
		t.Fatalf("unexpected Dockerfile:\n%s", df)
	}
	vf := spec.ToVMfile()
	if !strings.Contains(vf, "# vmfe: name demo") || !strings.Contains(vf, "# vmfe: microvm true") {
		t.Fatalf("unexpected VMfile:\n%s", vf)
	}
}

func TestEffectiveDiskGBHonorsExplicitWindowsSize(t *testing.T) {
	winDefault := DefaultVMSpec()
	winDefault.OS = "windows"
	assertEqual(t, winDefault.EffectiveDiskGB(), 64)

	winExplicit := DefaultVMSpec()
	winExplicit.OS = "windows"
	winExplicit.DiskGB = 20
	assertEqual(t, winExplicit.EffectiveDiskGB(), 20)

	linDefault := DefaultVMSpec()
	assertEqual(t, linDefault.EffectiveDiskGB(), 20)

	micro := DefaultVMSpec()
	micro.MicroVM = true
	assertEqual(t, micro.EffectiveDiskGB(), 8)
}

func TestParseShareWindowsAndUnix(t *testing.T) {
	win := ParseShare(`/srv/data:D:\data:work:ro`)
	assertEqual(t, win.Host, "/srv/data")
	assertEqual(t, win.Guest, `D:\data`)
	assertEqual(t, win.Tag, "work")
	assertEqual(t, win.ReadOnly, true)

	ux := ParseShare(`/srv/data:/mnt/data:rw`)
	assertEqual(t, ux.Guest, "/mnt/data")
	assertEqual(t, ux.Tag, "vmfe")
	assertEqual(t, ux.ReadOnly, false)
}

func TestParseSizesNameAndQuoting(t *testing.T) {
	mib, err := ParseMiB("6G")
	if err != nil || mib != 6144 {
		t.Fatalf("ParseMiB(6G) = %d, %v", mib, err)
	}
	if _, err := ParseMiB("0"); err == nil {
		t.Fatal("expected error for zero memory size")
	}
	gib, err := ParseGiB("2048M")
	if err != nil || gib != 2 {
		t.Fatalf("ParseGiB(2048M) = %d, %v", gib, err)
	}
	if _, err := ValidateName("bad/name"); err == nil {
		t.Fatal("expected invalid name error")
	}
	if _, err := ValidateName("win11-e2e_1.0"); err != nil {
		t.Fatalf("unexpected valid name error: %v", err)
	}
	assertEqual(t, PowerShellQuote(`C:\Users\O'Brien\dir`), `'C:\Users\O''Brien\dir'`)
	assertEqual(t, buildWindowsComputerName("a-very-long-name-ending-dash"), "VMFE-A-VERY-LON")
	assertEqual(t, buildWindowsComputerName("123456789-extra"), "VMFE-123456789")
}

func TestCachedFileValidNoNilDereference(t *testing.T) {
	// Stat of a path under a regular file returns ENOTDIR (not ErrNotExist); must not panic.
	f := filepath.Join(t.TempDir(), "notadir")
	if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	ok, err := cachedFileValid(filepath.Join(f, "child"), "")
	if ok || err == nil {
		t.Fatalf("expected (false, non-nil error) for ENOTDIR, got (%v, %v)", ok, err)
	}
	ok, err = cachedFileValid(filepath.Join(t.TempDir(), "missing"), "")
	if ok || err != nil {
		t.Fatalf("expected (false, nil) for missing file, got (%v, %v)", ok, err)
	}
}

func assertEqual[T comparable](t *testing.T, got, want T) {
	t.Helper()
	if got != want {
		t.Fatalf("got %v, want %v", got, want)
	}
}
