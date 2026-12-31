// SPDX-License-Identifier: Apache-2.0

package libvirt

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLookingGlassArtifactURLs(t *testing.T) {
	t.Setenv("VMFE_LG_CHANNEL", "rc")
	u, name := LookingGlassHostURL("")
	if !strings.Contains(u, "/artifact/rc/host") || name != "looking-glass-host-rc.zip" {
		t.Fatalf("host url = %s, %s", u, name)
	}
	iu, iname, ok := LookingGlassIDDURL("")
	if !ok || !strings.Contains(iu, "/artifact/rc/idd") || !strings.HasSuffix(iname, "rc.zip") {
		t.Fatalf("idd url = %s, %s, %v", iu, iname, ok)
	}
	t.Setenv("VMFE_LG_CHANNEL", "stable")
	if _, _, ok := LookingGlassIDDURL(""); ok {
		t.Fatal("expected no IDD URL for stable/B7 channel")
	}
}

func TestBuildWindowsOEMISOAndLinuxSeed(t *testing.T) {
	if _, err := exec.LookPath("xorriso"); err != nil {
		t.Skip("xorriso not installed")
	}
	td := t.TempDir()
	winSpec := DefaultVMSpec()
	winSpec.OS = "windows"
	winSpec.User = "vmfe"
	oemPath, err := BuildWindowsOEMISO(winSpec, "win-oem", filepath.Join(td, "oem.iso"), false, "")
	if err != nil {
		t.Fatalf("BuildWindowsOEMISO: %v", err)
	}
	out, err := exec.Command("xorriso", "-indev", oemPath, "-find", "/").CombinedOutput()
	if err != nil {
		t.Fatalf("xorriso list: %v", err)
	}
	listing := string(out)
	for _, want := range []string{
		"Autounattend.xml",
		"vmfe/setup/bootstrap.cmd",
		"vmfe/setup/provision.ps1",
		"vmfe/setup/install-driver.ps1",
		"vmfe/setup/files/vmfe-guest.exe",
		"vmfe/setup/files/vmfe-env.json",
	} {
		if !strings.Contains(listing, want) {
			t.Fatalf("OEM ISO missing %s:\n%s", want, listing)
		}
	}

	linSpec := DefaultVMSpec()
	seedPath, err := BuildLinuxSeed(linSpec, "lin-seed", filepath.Join(td, "seed.iso"), CloudInitOptions{EnableSSHPassword: true, SSHPassword: "secret"})
	if err != nil {
		t.Fatalf("BuildLinuxSeed: %v", err)
	}
	if !fileExists(seedPath) {
		t.Fatal("linux seed ISO missing")
	}
}

func TestGuestClientNDJSONProtocolAndCancellation(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "agent.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer func() { _ = ln.Close() }()
	go serveMockGuestAgent(ln)

	client := NewGuestClient(sock)
	defer client.Close()
	pong, err := client.Ping(2 * time.Second)
	if err != nil || !boolFromAny(pong["pong"]) {
		t.Fatalf("ping failed: %v %+v", err, pong)
	}
	var streamed strings.Builder
	res, err := client.Exec(ExecOptions{
		Argv:   []string{"echo", "hi"},
		Stream: true,
		OnEvent: func(ev ExecEvent) {
			streamed.Write(ev.RawBytes())
		},
	})
	if err != nil || res.ExitCode != 0 || streamed.String() != "hi\n" {
		t.Fatalf("exec failed: err=%v res=%+v streamed=%q", err, res, streamed.String())
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := WaitForAgent(ctx, filepath.Join(t.TempDir(), "missing.sock"), 10*time.Second, nil); err == nil {
		t.Fatal("expected WaitForAgent to abort on cancelled context")
	}
}

func serveMockGuestAgent(ln net.Listener) {
	conn, err := ln.Accept()
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()
	sc := bufio.NewScanner(conn)
	for sc.Scan() {
		var req map[string]any
		if json.Unmarshal(sc.Bytes(), &req) != nil {
			continue
		}
		id := intFromAny(req["id"])
		switch strFromAny(req["cmd"]) {
		case "ping":
			writeMockJSON(conn, map[string]any{"id": id, "ok": true, "result": map[string]any{"pong": true}})
		case "exec":
			writeMockJSON(conn, map[string]any{"id": id, "event": true, "stream": "stdout", "data": "hi\n"})
			writeMockJSON(conn, map[string]any{"id": id, "ok": true, "result": map[string]any{"exit_code": 0}})
		}
	}
}

func writeMockJSON(conn net.Conn, v any) {
	b, _ := json.Marshal(v)
	_, _ = conn.Write(append(b, '\n'))
}

func TestMapHostPathAndViewerCommand(t *testing.T) {
	td := t.TempDir()
	f := filepath.Join(td, "sub", "tool.sh")
	if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	meta := VMMeta{
		Name:      "win-vm",
		Spec:      VMSpec{OS: "windows", Display: "looking-glass"},
		KVMFRName: "vmfe-kvmfr-win-vm",
		SPICEPort: 5911,
		Shares:    []ShareMount{{Tag: "vmfe", HostDir: td, GuestPath: `C:\vmfe`}},
	}
	mapped, ok := MapHostPath(f, meta)
	if !ok || mapped != `C:\vmfe\sub\tool.sh` {
		t.Fatalf("MapHostPath = %q, %v", mapped, ok)
	}
	cmd, err := ViewerCommand(context.Background(), NewVirsh(), meta, true)
	if err != nil {
		t.Fatalf("ViewerCommand: %v", err)
	}
	joined := strings.Join(cmd, " ")
	for _, want := range []string{"-f /dev/shm/vmfe-kvmfr-win-vm", "-p 5911", "spice:usbAudio=yes", "-F"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("viewer cmd missing %q: %s", want, joined)
		}
	}
}

func TestCreateContainerArgsWithHealthcheckDuration(t *testing.T) {
	inspect := map[string]any{
		"Name": "/web",
		"Config": map[string]any{
			"Env":        []any{"A=1"},
			"Labels":     map[string]any{"app": "demo"},
			"WorkingDir": "/srv",
			"Entrypoint": []any{"/bin/app"},
			"Cmd":        []any{"--serve"},
			"Healthcheck": map[string]any{
				"Test":     []any{"CMD-SHELL", "curl -f http://localhost/"},
				"Interval": float64(30 * time.Second),
				"Timeout":  float64(5 * time.Second),
				"Retries":  float64(3),
			},
		},
		"HostConfig": map[string]any{
			"RestartPolicy": map[string]any{"Name": "unless-stopped"},
			"PortBindings": map[string]any{
				"80/tcp": []any{map[string]any{"HostIp": "127.0.0.1", "HostPort": "8080"}},
			},
		},
		"Mounts": []any{
			map[string]any{"Type": "volume", "Name": "data", "Destination": "/var/lib/data", "RW": true},
			map[string]any{"Type": "tmpfs", "Destination": "/tmp/run"},
		},
	}
	args := strings.Join(CreateContainerArgs(inspect, "snap:1"), " ")
	for _, want := range []string{
		"--name web", "--restart unless-stopped", "-e A=1", "--label app=demo",
		"-w /srv", "-p 127.0.0.1:8080:80/tcp", "-v data:/var/lib/data", "--tmpfs /tmp/run",
		"--health-interval 30s", "--health-timeout 5s", "--health-retries 3",
		"--entrypoint /bin/app", "snap:1 --serve",
	} {
		if !strings.Contains(args, want) {
			t.Fatalf("CreateContainerArgs missing %q:\n%s", want, args)
		}
	}
}
