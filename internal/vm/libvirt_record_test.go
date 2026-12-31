// SPDX-License-Identifier: Apache-2.0

package vm

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestStoreRoundTripAndDestroyLibvirtRecord(t *testing.T) {
	store := NewFileStore(filepath.Join(t.TempDir(), "vms.yaml"))
	now := time.Now().UTC().Truncate(time.Second)
	rec := Record{
		ID:          "gpu-win11",
		Kind:        KindLibvirt,
		DisplayName: "gpu-win11",
		Address:     "192.168.122.42",
		Port:        22,
		Username:    "vmfe",
		Password:    "vmfe",
		DesktopType: "looking-glass",
		DesktopHost: "127.0.0.1",
		DesktopPort: 5900,
		OS:          "windows",
		Status:      StatusReady,
		CreatedAt:   now,
		UpdatedAt:   now,
		Libvirt: &LibvirtDetails{
			DomainName:  "gpu-win11",
			DomainUUID:  "11111111-2222-3333-4444-555555555555",
			GuestOS:     "windows",
			AgentSocket: "/run/vmfe/gpu-win11.agent.sock",
			ShareDir:    "/var/lib/libvirt/images/vmfe/shares/gpu-win11",
			ShareTag:    "vmfe",
			KVMFRName:   "vmfe-kvmfr-gpu-win11",
			GPUProfile:  "vgsp:4g",
		},
	}
	if err := store.Upsert(rec); err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	got, err := store.Get("gpu-win11")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Kind != KindLibvirt || got.Libvirt == nil || got.Libvirt.KVMFRName != "vmfe-kvmfr-gpu-win11" {
		t.Fatalf("unexpected libvirt record round-trip: %+v", got)
	}

	destroyed := ""
	mgr := NewManager(store, nil, nil)
	mgr.LibvirtDestroyer = func(_ context.Context, r Record) error {
		destroyed = r.ID
		return nil
	}
	if err := mgr.Destroy(context.Background(), "gpu-win11"); err != nil {
		t.Fatalf("Destroy: %v", err)
	}
	if destroyed != "gpu-win11" {
		t.Fatalf("expected LibvirtDestroyer to be called, got %q", destroyed)
	}
	if _, err := store.Get("gpu-win11"); err == nil {
		t.Fatal("expected record to be deleted after Destroy")
	}
}
