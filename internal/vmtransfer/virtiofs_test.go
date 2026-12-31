// SPDX-License-Identifier: Apache-2.0

package vmtransfer

import (
	"context"
	"io"
	"os"
	"path"
	"path/filepath"
	"testing"

	"github.com/NVIDIA/NOCA/internal/vm"
)

func TestDialLibvirtVirtioFSRemote(t *testing.T) {
	shareDir := t.TempDir()
	rec := vm.Record{
		ID:          "vmfe-test-vm",
		Kind:        vm.KindLibvirt,
		DisplayName: "vmfe-test-vm",
		Libvirt:     &vm.LibvirtDetails{DomainName: "vmfe-test-vm", ShareDir: shareDir, ShareTag: "vmfe"},
	}
	remote, root, err := Dial(context.Background(), rec)
	if err != nil {
		t.Fatalf("Dial virtiofs: %v", err)
	}
	defer func() { _ = remote.Close() }()

	if err := remote.Mkdir(root); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	f1 := path.Join(root, "a.txt")
	w, err := remote.Create(f1)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	_, _ = w.Write([]byte("hello-virtiofs"))
	_ = w.Close()

	f2 := path.Join(root, "b.txt")
	if err := remote.Rename(f1, f2); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	r, err := remote.Open(f2)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	data, _ := io.ReadAll(r)
	_ = r.Close()
	if string(data) != "hello-virtiofs" {
		t.Fatalf("read back %q", string(data))
	}
	// Non-replacing rename must fail when destination exists.
	w2, err := remote.Create(f1)
	if err != nil {
		t.Fatalf("Create second: %v", err)
	}
	_ = w2.Close()
	if err := remote.Rename(f1, f2); err == nil {
		t.Fatal("expected non-replacing Rename to fail when dst exists")
	}
	// Escape outside shareDir must be rejected.
	outside := filepath.Join(filepath.Dir(shareDir), "escape.txt")
	if _, err := remote.Lstat(outside); err == nil {
		t.Fatal("expected Lstat outside share root to fail")
	}
	if _, err := os.Stat(filepath.Join(shareDir, ".noca-transfers", "b.txt")); err != nil {
		t.Fatalf("expected file on host share: %v", err)
	}
}
