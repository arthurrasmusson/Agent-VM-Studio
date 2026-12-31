// SPDX-License-Identifier: Apache-2.0

// Package libvirt provides unopinionated libvirt-native VM orchestration,
// VMfile parsing, vendor-neutral GPU attachment (VFIO passthrough, SR-IOV,
// mediated devices, optional vGSP), Qubes-style templates and disposable
// clones, Looking Glass/SPICE viewer helpers, virtio-fs host/guest integration,
// and Docker service migration helpers.
package libvirt

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const userAgent = "vmfe"

var (
	nameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,62}$`)
	sizeRE = regexp.MustCompile(`^(\d+(?:\.\d+)?)\s*([kmgtp]?i?b?)$`)
)

// ValidateName verifies that a VM or template name is safe for libvirt and paths.
func ValidateName(name string) (string, error) {
	if !nameRE.MatchString(name) {
		return "", fmt.Errorf("invalid VM name %q (use letters, digits, '.', '_', '-'; max 63 chars)", name)
	}
	return name, nil
}

// ExpandPath expands a leading ~/ to the current user's home directory.
func ExpandPath(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			if p == "~" {
				return home
			}
			return filepath.Join(home, p[2:])
		}
	}
	return p
}

func envPath(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return ExpandPath(v)
	}
	return ExpandPath(fallback)
}

// DataDir returns the libvirt-accessible data root (/var/lib/libvirt/images/vmfe).
func DataDir() string { return envPath("VMFE_HOME", "/var/lib/libvirt/images/vmfe") }

// RunDir returns the runtime socket directory (/run/vmfe).
func RunDir() string { return envPath("VMFE_RUN_DIR", "/run/vmfe") }

// CacheDir returns the download/artifact cache directory (~/.cache/vmfe).
func CacheDir() string { return envPath("VMFE_CACHE", "~/.cache/vmfe") }

func ImagesDir() string    { return filepath.Join(DataDir(), "images") }
func ISOsDir() string      { return filepath.Join(DataDir(), "isos") }
func TemplatesDir() string { return filepath.Join(DataDir(), "templates") }
func SeedsDir() string     { return filepath.Join(DataDir(), "seeds") }
func SharesDir() string    { return filepath.Join(DataDir(), "shares") }
func VMsDir() string       { return filepath.Join(DataDir(), "vms") }
func LogsDir() string      { return filepath.Join(DataDir(), "logs") }

// AssetsRoot locates the repository or installed /usr/local/lib/vmfe root
// containing guest/ and scripts/ assets.
func AssetsRoot() string {
	if env := strings.TrimSpace(os.Getenv("VMFE_ASSETS_DIR")); env != "" {
		return ExpandPath(env)
	}
	if wd, err := os.Getwd(); err == nil {
		if found := findAssetsUpward(wd); found != "" {
			return found
		}
	}
	if exe, err := os.Executable(); err == nil {
		if found := findAssetsUpward(filepath.Dir(exe)); found != "" {
			return found
		}
	}
	if home, err := os.UserHomeDir(); err == nil {
		if userAssets := filepath.Join(home, ".local", "share", "noca-studio", "assets"); hasGuestAssets(userAssets) {
			return userAssets
		}
	}
	if hasGuestAssets("/usr/local/lib/vmfe") {
		return "/usr/local/lib/vmfe"
	}
	return "."
}

func findAssetsUpward(start string) string {
	cur := start
	for range 8 {
		if hasGuestAssets(cur) {
			return cur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return ""
}

func hasGuestAssets(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, "guest", "linux", "provision.sh"))
	return err == nil
}

// SleepContext waits for d or returns ctx.Err() if cancelled first.
func SleepContext(ctx context.Context, d time.Duration) error {
	if ctx == nil {
		time.Sleep(d)
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// EnsureCache creates the artifact cache directory.
func EnsureCache() error {
	return os.MkdirAll(CacheDir(), 0o755)
}

// EnsureLayout creates all runtime and libvirt data directories, using sudo
// non-interactively if the parent directory is root-owned.
func EnsureLayout() error {
	dirs := []string{
		DataDir(), ImagesDir(), ISOsDir(), TemplatesDir(),
		SeedsDir(), SharesDir(), VMsDir(), LogsDir(), CacheDir(),
	}
	for _, d := range dirs {
		if err := ensureDir(d, false); err != nil {
			return err
		}
	}
	if err := ensureDir(RunDir(), true); err != nil {
		return err
	}
	if !isWritableDir(RunDir()) {
		if err := runSimple("sudo", "-n", "chmod", "0777", RunDir()); err != nil {
			return fmt.Errorf("chmod %s: %w", RunDir(), err)
		}
	}
	return nil
}

func isWritableDir(path string) bool {
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		return false
	}
	f, err := os.CreateTemp(path, ".vmfe-probe-*")
	if err != nil {
		return false
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
	return true
}

func ensureDir(path string, worldWritable bool) error {
	if _, err := os.Stat(path); err == nil {
		if !worldWritable || isWritableDir(path) {
			return nil
		}
	}
	if !worldWritable && isWritableDir(filepath.Dir(path)) {
		return os.MkdirAll(path, 0o755)
	}
	if err := sudoMkdir(path, worldWritable); err != nil {
		if _, statErr := os.Stat(path); statErr != nil {
			return fmt.Errorf("cannot create directory %s: %w (run `vmfe host-setup` once)", path, err)
		}
	}
	return nil
}

func sudoMkdir(path string, worldWritable bool) error {
	mode := "0755"
	if worldWritable {
		mode = "0777"
	}
	args := []string{"-n", "install", "-d", "-m" + mode}
	if !worldWritable {
		if u, err := user.Current(); err == nil {
			args = append(args, "-o", u.Username)
			if g, err := user.LookupGroupId(u.Gid); err == nil {
				args = append(args, "-g", g.Name)
			}
		}
	}
	args = append(args, path)
	return runSimple("sudo", args...)
}

func runSimple(name string, args ...string) error {
	return runSimpleContext(context.Background(), name, args...)
}

func runSimpleContext(ctx context.Context, name string, args ...string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return fmt.Errorf("%s %s: %s: %w", name, strings.Join(args, " "), msg, err)
		}
		return fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
	}
	return nil
}

// VMShareDir ensures and returns the default per-VM virtio-fs share directory.
func VMShareDir(name string) (string, error) {
	d := filepath.Join(SharesDir(), name)
	if err := os.MkdirAll(d, 0o755); err != nil {
		return "", err
	}
	_ = os.Chmod(d, 0o755)
	return d, nil
}

// AtomicWrite writes data atomically to path using a temp file and rename.
func AtomicWrite(path string, data []byte, perm os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

// ReadJSON loads a JSON file into dst, returning (false, nil) if missing.
func ReadJSON(path string, dst any) (bool, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return true, err
	}
	return true, nil
}

// WriteJSON marshals val as indented JSON and writes it atomically.
func WriteJSON(path string, val any) error {
	data, err := json.MarshalIndent(val, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return AtomicWrite(path, data, 0o644)
}

// SudoWrite writes content to a root-owned sysfs/system path.
func SudoWrite(path, value string) error {
	if err := os.WriteFile(path, []byte(value), 0o644); err == nil {
		return nil
	}
	cmd := exec.Command("sudo", "-n", "tee", path)
	cmd.Stdin = strings.NewReader(value)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("write %s: %s: %w", path, strings.TrimSpace(string(out)), err)
	}
	return nil
}

// ParseMiB parses a size string such as "4096", "4G", "512M", "2048MiB" into MiB.
func ParseMiB(raw string) (int, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if n, err := strconv.Atoi(s); err == nil {
		if n < 1 {
			return 0, fmt.Errorf("memory size must be positive: %q", raw)
		}
		return n, nil
	}
	m := sizeRE.FindStringSubmatch(s)
	if m == nil {
		return 0, fmt.Errorf("invalid memory size %q (examples: 2G, 4096M)", raw)
	}
	val, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return 0, fmt.Errorf("invalid memory size %q: %w", raw, err)
	}
	unit := strings.TrimSuffix(strings.TrimSuffix(m[2], "b"), "i")
	mult := map[string]float64{"": 1, "k": 1.0 / 1024, "m": 1, "g": 1024, "t": 1024 * 1024}
	factor, ok := mult[unit]
	if !ok {
		return 0, fmt.Errorf("invalid memory unit in %q", raw)
	}
	out := int(val * factor)
	if out < 1 {
		out = 1
	}
	return out, nil
}

// ParseGiB parses a disk size string such as "20", "64G", "512M" into GiB.
func ParseGiB(raw string) (int, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if n, err := strconv.Atoi(s); err == nil {
		if n < 1 {
			return 0, fmt.Errorf("disk size must be positive: %q", raw)
		}
		return n, nil
	}
	mib, err := ParseMiB(s)
	if err != nil {
		return 0, fmt.Errorf("invalid disk size %q (examples: 20G, 64G)", raw)
	}
	gib := (mib + 1023) / 1024
	if gib < 1 {
		gib = 1
	}
	return gib, nil
}

// SHA256File computes the lowercase hex SHA-256 digest of path.
func SHA256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// HTTPGet downloads a URL body using a clean User-Agent and timeout.
func HTTPGet(rawURL string, timeout time.Duration) ([]byte, error) {
	return HTTPGetContext(context.Background(), rawURL, timeout)
}

// HTTPGetContext downloads a URL body with context cancellation and timeout.
func HTTPGetContext(ctx context.Context, rawURL string, timeout time.Duration) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("GET %s: HTTP %d", rawURL, resp.StatusCode)
	}
	return io.ReadAll(resp.Body)
}

// DownloadFile fetches url into dest (reusing cached file if valid) and checks
// expectedSHA256 when non-empty.
func DownloadFile(rawURL, dest, expectedSHA256 string) (string, error) {
	return DownloadFileContext(context.Background(), rawURL, dest, expectedSHA256)
}

// DownloadFileContext fetches url into dest with context cancellation and optional SHA-256 verification.
func DownloadFileContext(ctx context.Context, rawURL, dest, expectedSHA256 string) (string, error) {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return "", err
	}
	if ok, err := cachedFileValid(dest, expectedSHA256); err != nil {
		return "", err
	} else if ok {
		return dest, nil
	}
	if strings.HasPrefix(rawURL, "file://") {
		return copyFileVerified(strings.TrimPrefix(rawURL, "file://"), dest, expectedSHA256)
	}
	return downloadHTTPFile(ctx, rawURL, dest, expectedSHA256)
}

func cachedFileValid(dest, expectedSHA256 string) (bool, error) {
	info, err := os.Stat(dest)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if info.IsDir() || info.Size() == 0 {
		return false, nil
	}
	if expectedSHA256 == "" {
		return true, nil
	}
	got, err := SHA256File(dest)
	if err != nil {
		return false, err
	}
	return strings.EqualFold(got, expectedSHA256), nil
}

func copyFileVerified(src, dest, expectedSHA256 string) (string, error) {
	in, err := os.Open(src)
	if err != nil {
		return "", err
	}
	defer func() { _ = in.Close() }()
	return writeStreamVerified(in, dest, expectedSHA256)
}

func downloadHTTPFile(ctx context.Context, rawURL, dest, expectedSHA256 string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", userAgent)
	client := &http.Client{Timeout: 30 * time.Minute}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("download %s: %w", rawURL, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("download %s: HTTP %d", rawURL, resp.StatusCode)
	}
	return writeStreamVerified(resp.Body, dest, expectedSHA256)
}

func writeStreamVerified(r io.Reader, dest, expectedSHA256 string) (string, error) {
	tmp, err := os.CreateTemp(filepath.Dir(dest), filepath.Base(dest)+".*.part")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmp, h), r); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	got := hex.EncodeToString(h.Sum(nil))
	if expectedSHA256 != "" && !strings.EqualFold(got, expectedSHA256) {
		return "", fmt.Errorf("sha256 mismatch for %s: got %s, want %s", dest, got, expectedSHA256)
	}
	if err := os.Rename(tmpName, dest); err != nil {
		return "", err
	}
	return dest, nil
}

func anyString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case fmt.Stringer:
		return x.String()
	default:
		return fmt.Sprint(x)
	}
}
