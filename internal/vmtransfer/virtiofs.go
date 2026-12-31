// SPDX-License-Identifier: Apache-2.0

package vmtransfer

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// virtioFSRemote implements Remote directly over a libvirt VM's host-mounted
// virtio-fs share directory, avoiding SSH/SFTP overhead while enforcing the
// same symlink-rejection and non-replacing rename invariants.
type virtioFSRemote struct {
	root string
}

// NewVirtioFSRemote creates a Remote rooted at shareDir (with transfers under
// <shareDir>/.noca-transfers).
func NewVirtioFSRemote(shareDir string) (Remote, string, error) {
	abs, err := filepath.Abs(shareDir)
	if err != nil {
		return nil, "", errors.New("transfer_home_unavailable")
	}
	info, err := os.Lstat(abs)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, "", errors.New("transfer_home_unavailable")
	}
	return &virtioFSRemote{root: abs}, path.Join(filepath.ToSlash(abs), ".noca-transfers"), nil
}

func (r *virtioFSRemote) resolve(p string) (string, error) {
	native := filepath.Clean(filepath.FromSlash(p))
	rel, err := filepath.Rel(r.root, native)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", errors.New("transfer_path_invalid")
	}
	return native, nil
}

func (r *virtioFSRemote) Lstat(p string) (os.FileInfo, error) {
	native, err := r.resolve(p)
	if err != nil {
		return nil, err
	}
	return os.Lstat(native)
}

func (r *virtioFSRemote) ReadDir(p string) ([]os.FileInfo, error) {
	native, err := r.resolve(p)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(native)
	if err != nil {
		return nil, err
	}
	out := make([]os.FileInfo, 0, len(entries))
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			return nil, err
		}
		out = append(out, info)
	}
	return out, nil
}

func (r *virtioFSRemote) Mkdir(p string) error {
	native, err := r.resolve(p)
	if err != nil {
		return err
	}
	return os.Mkdir(native, 0o755)
}

func (r *virtioFSRemote) Open(p string) (io.ReadCloser, error) {
	native, err := r.resolve(p)
	if err != nil {
		return nil, err
	}
	return os.Open(native)
}

func (r *virtioFSRemote) Create(p string) (io.WriteCloser, error) {
	native, err := r.resolve(p)
	if err != nil {
		return nil, err
	}
	return os.OpenFile(native, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
}

// Rename enforces SFTP v3 non-replacing semantics: fails if dst already exists.
func (r *virtioFSRemote) Rename(src, dst string) error {
	nativeSrc, err := r.resolve(src)
	if err != nil {
		return err
	}
	nativeDst, err := r.resolve(dst)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(nativeDst); err == nil {
		return fs.ErrExist
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return os.Rename(nativeSrc, nativeDst)
}

func (r *virtioFSRemote) Remove(p string) error {
	native, err := r.resolve(p)
	if err != nil {
		return err
	}
	return os.Remove(native)
}

func (r *virtioFSRemote) Close() error { return nil }
