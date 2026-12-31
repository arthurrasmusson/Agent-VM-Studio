// SPDX-License-Identifier: Apache-2.0

package libvirt

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"
)

const (
	OpenIOVRepo        = "arthurrasmusson/open-iov"
	LookingGlassStable = "https://looking-glass.io/artifact/stable/host"
	VirtioWinISOURL    = "https://fedorapeople.org/groups/virt/virtio-win/direct-downloads/stable-virtio/virtio-win.iso"
)

var (
	sha256HexRE      = regexp.MustCompile(`([0-9a-fA-F]{64})`)
	lgVersionParenRE = regexp.MustCompile(`Looking Glass \(([^)]+)\)`)
)

// VGSPPackage describes a downloadable optional vgsp-dkms release package.
type VGSPPackage struct {
	Version   string `json:"version"`
	Filename  string `json:"filename"`
	URL       string `json:"url"`
	SHA256URL string `json:"sha256_url"`
	SHA256    string `json:"sha256"`
	Kind      string `json:"kind"`
}

type githubRelease struct {
	TagName string `json:"tag_name"`
	Assets  []struct {
		Name               string `json:"name"`
		BrowserDownloadURL string `json:"browser_download_url"`
	} `json:"assets"`
}

func fetchGitHubRelease(path string) (githubRelease, error) {
	body, err := HTTPGet("https://api.github.com/repos/"+path, 30*time.Second)
	if err != nil {
		return githubRelease{}, err
	}
	var rel githubRelease
	if err := json.Unmarshal(body, &rel); err != nil {
		return githubRelease{}, err
	}
	return rel, nil
}

// DistroID reads ID= from /etc/os-release (or "unknown").
func DistroID() string {
	raw, err := os.ReadFile("/etc/os-release")
	if err != nil {
		return "unknown"
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok && k == "ID" {
			return strings.ToLower(strings.Trim(strings.TrimSpace(v), `"`))
		}
	}
	return "unknown"
}

func isDebianLike(id string) bool {
	return id == "ubuntu" || id == "debian" || id == "linuxmint" || id == "pop"
}

// OpenIOVLatestPackage resolves a vgsp-dkms release asset and its SHA-256 digest.
func OpenIOVLatestPackage(version string) (VGSPPackage, error) {
	endpoint := OpenIOVRepo + "/releases/latest"
	if version != "" {
		endpoint = OpenIOVRepo + "/releases/tags/" + version
	}
	rel, err := fetchGitHubRelease(endpoint)
	if err != nil {
		return VGSPPackage{}, err
	}
	ver := strings.TrimPrefix(rel.TagName, "v")
	assets := map[string]string{}
	names := make([]string, 0, len(rel.Assets))
	for _, a := range rel.Assets {
		assets[a.Name] = a.BrowserDownloadURL
		names = append(names, a.Name)
	}
	sort.Strings(names)
	pkg := pickVGSPAsset(names, isDebianLike(DistroID()))
	if pkg == "" {
		return VGSPPackage{}, fmt.Errorf("no vgsp DKMS package found in open-iov release %s", ver)
	}
	shaURL, ok := assets[pkg+".sha256"]
	if !ok {
		return VGSPPackage{}, fmt.Errorf("missing sha256 asset for %s", pkg)
	}
	shaBody, err := HTTPGet(shaURL, 30*time.Second)
	if err != nil {
		return VGSPPackage{}, err
	}
	m := sha256HexRE.FindSubmatch(shaBody)
	if m == nil {
		return VGSPPackage{}, fmt.Errorf("cannot parse sha256 asset for %s", pkg)
	}
	kind := "rpm"
	if strings.HasSuffix(pkg, ".deb") {
		kind = "deb"
	}
	return VGSPPackage{
		Version:   ver,
		Filename:  pkg,
		URL:       assets[pkg],
		SHA256URL: shaURL,
		SHA256:    strings.ToLower(string(m[1])),
		Kind:      kind,
	}, nil
}

func pickVGSPAsset(names []string, wantDeb bool) string {
	suffix := ".noarch.rpm"
	if wantDeb {
		suffix = ".deb"
	}
	for _, n := range names {
		if strings.HasSuffix(n, suffix) && strings.Contains(n, "dkms") {
			return n
		}
	}
	for _, n := range names {
		if (strings.HasSuffix(n, ".deb") || strings.HasSuffix(n, ".noarch.rpm")) && strings.Contains(n, "dkms") {
			return n
		}
	}
	return ""
}

// FetchVGSPPackage resolves and downloads the verified vgsp-dkms package into CacheDir.
func FetchVGSPPackage(version string) (VGSPPackage, string, error) {
	pkg, err := OpenIOVLatestPackage(version)
	if err != nil {
		return VGSPPackage{}, "", err
	}
	if err := EnsureCache(); err != nil {
		return VGSPPackage{}, "", err
	}
	dest := filepath.Join(CacheDir(), pkg.Filename)
	if _, err := DownloadFile(pkg.URL, dest, pkg.SHA256); err != nil {
		return VGSPPackage{}, "", err
	}
	return pkg, dest, nil
}

// LookingGlassChannel detects the Windows artifact channel matching the host client.
func LookingGlassChannel() string {
	if chanEnv := strings.TrimSpace(os.Getenv("VMFE_LG_CHANNEL")); chanEnv != "" {
		return chanEnv
	}
	if confChan := readHostConfValue("/etc/vmfe/host.conf", "VMFE_LG_CHANNEL"); confChan != "" {
		return confChan
	}
	if client, err := exec.LookPath("looking-glass-client"); err == nil {
		if detected := detectLookingGlassClientChannel(client); detected != "" {
			return detected
		}
	}
	return "rc"
}

func readHostConfValue(path, key string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	prefix := key + "="
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, prefix) {
			return unquote(strings.TrimPrefix(line, prefix))
		}
	}
	return ""
}

func detectLookingGlassClientChannel(clientPath string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, _ := exec.CommandContext(ctx, clientPath, "--version").CombinedOutput()
	m := lgVersionParenRE.FindStringSubmatch(string(out))
	if m == nil {
		return ""
	}
	v := m[1]
	if strings.Contains(v, "B8") && strings.Contains(strings.ToLower(v), "rc") {
		return "rc"
	}
	if strings.HasPrefix(v, "B7-") {
		return "bleeding"
	}
	if strings.HasPrefix(v, "B7") {
		return "stable"
	}
	return v
}

// LookingGlassHostURL returns the download URL and cache filename for the Looking Glass host zip.
func LookingGlassHostURL(channel string) (string, string) {
	chanName := firstNonEmpty(channel, LookingGlassChannel())
	switch chanName {
	case "stable", "B7":
		return LookingGlassStable, "looking-glass-host-stable.zip"
	case "rc":
		return "https://looking-glass.io/artifact/rc/host", "looking-glass-host-rc.zip"
	case "bleeding":
		return "https://looking-glass.io/artifact/bleeding/host", "looking-glass-host-bleeding.zip"
	default:
		clean := sanitizeRE.ReplaceAllString(chanName, "-")
		return fmt.Sprintf("https://looking-glass.io/artifact/%s/host", chanName), fmt.Sprintf("looking-glass-host-%s.zip", clean)
	}
}

// LookingGlassIDDURL returns the prebuilt B8+ Looking Glass IDD installer URL and cache filename.
func LookingGlassIDDURL(channel string) (string, string, bool) {
	chanName := firstNonEmpty(channel, LookingGlassChannel())
	switch chanName {
	case "stable", "B7", "B6":
		return "", "", false
	case "rc":
		return "https://looking-glass.io/artifact/rc/idd", "looking-glass-idd-rc.zip", true
	case "bleeding":
		return "https://looking-glass.io/artifact/bleeding/idd", "looking-glass-idd-bleeding.zip", true
	default:
		clean := sanitizeRE.ReplaceAllString(chanName, "-")
		return fmt.Sprintf("https://looking-glass.io/artifact/%s/idd", chanName), fmt.Sprintf("looking-glass-idd-%s.zip", clean), true
	}
}

// CachedArtifact downloads url into CacheDir()/name if absent.
func CachedArtifact(name, url, sha256Hex string) (string, error) {
	if err := EnsureCache(); err != nil {
		return "", err
	}
	return DownloadFile(url, filepath.Join(CacheDir(), name), sha256Hex)
}

func LookingGlassHostZip() (string, error) {
	u, name := LookingGlassHostURL("")
	return CachedArtifact(name, u, "")
}

func LookingGlassIDDZip() (string, error) {
	u, name, ok := LookingGlassIDDURL("")
	if !ok {
		return "", nil
	}
	return CachedArtifact(name, u, "")
}

func latestReleaseAsset(repo, suffix string) (string, string, error) {
	rel, err := fetchGitHubRelease(repo + "/releases/latest")
	if err != nil {
		return "", "", err
	}
	for _, a := range rel.Assets {
		if strings.HasSuffix(a.Name, suffix) {
			return a.Name, a.BrowserDownloadURL, nil
		}
	}
	return "", "", fmt.Errorf("no asset ending in %s in %s latest release", suffix, repo)
}

func WinFspMSI() (string, error) {
	name, u, err := latestReleaseAsset("winfsp/winfsp", ".msi")
	if err != nil {
		return "", err
	}
	return CachedArtifact(name, u, "")
}

func NVDriverDKMS() (string, error) {
	name, u, err := latestReleaseAsset("nvdriver/nvdriver", ".tar.gz")
	if err != nil {
		return "", err
	}
	return CachedArtifact(name, u, "")
}

func NVDriverWindowsMSI() (string, error) {
	name, u, err := latestReleaseAsset("nvdriver/nvdriver-windows", ".msi")
	if err != nil {
		return "", err
	}
	return CachedArtifact(name, u, "")
}

func VirtioWinISO() (string, error) {
	return CachedArtifact("virtio-win.iso", VirtioWinISOURL, "")
}

// GuestBinary resolves the prebuilt vmfe-guest binary for "linux" or "windows".
func GuestBinary(guestOS string) (string, error) {
	bin := "vmfe-guest"
	if guestOS == "windows" {
		bin = "vmfe-guest.exe"
	}
	p := filepath.Join(AssetsRoot(), "guest", "bin", bin)
	if _, err := os.Stat(p); err != nil {
		return "", fmt.Errorf("guest agent binary missing: %s (build with: make guest)", p)
	}
	return p, nil
}

// OVMFPaths returns the UEFI CODE and VARS template paths for the given arch.
func OVMFPaths(secureBoot bool, arch string) (string, string, error) {
	if arch == "" {
		arch = runtime.GOARCH
	}
	for _, pair := range ovmfCandidates(secureBoot, arch) {
		if fileExists(pair[0]) && fileExists(pair[1]) {
			return pair[0], pair[1], nil
		}
	}
	return "", "", fmt.Errorf("OVMF firmware not found; install the 'ovmf' (x86) or 'AAVMF' (arm64) package")
}

func ovmfCandidates(secureBoot bool, arch string) [][2]string {
	if arch == "arm64" || arch == "aarch64" {
		return [][2]string{
			{"/usr/share/AAVMF/AAVMF_CODE.fd", "/usr/share/AAVMF/AAVMF_VARS.fd"},
			{"/usr/share/AAVMF/AAVMF_CODE.no-secboot.fd", "/usr/share/AAVMF/AAVMF_VARS.fd"},
		}
	}
	if secureBoot {
		return [][2]string{
			{"/usr/share/OVMF/OVMF_CODE_4M.secboot.fd", "/usr/share/OVMF/OVMF_VARS_4M.ms.fd"},
			{"/usr/share/OVMF/OVMF_CODE_4M.secboot.fd", "/usr/share/OVMF/OVMF_VARS_4M.fd"},
			{"/usr/share/edk2/ovmf/OVMF_CODE.secboot.fd", "/usr/share/edk2/ovmf/OVMF_VARS.secboot.fd"},
		}
	}
	return [][2]string{
		{"/usr/share/OVMF/OVMF_CODE_4M.fd", "/usr/share/OVMF/OVMF_VARS_4M.fd"},
		{"/usr/share/OVMF/OVMF_CODE.fd", "/usr/share/OVMF/OVMF_VARS.fd"},
		{"/usr/share/edk2/x64/OVMF_CODE.4m.fd", "/usr/share/edk2/x64/OVMF_VARS.4m.fd"},
		{"/usr/share/edk2/ovmf/OVMF_CODE.fd", "/usr/share/edk2/ovmf/OVMF_VARS.fd"},
	}
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// HostToolStatus checks availability of host virtualization tools.
func HostToolStatus() map[string]bool {
	tools := []string{"virsh", "qemu-img", "xorriso", "virtiofsd", "swtpm", "looking-glass-client", "virt-viewer", "docker"}
	out := make(map[string]bool, len(tools))
	for _, t := range tools {
		_, err := exec.LookPath(t)
		ok := err == nil
		if !ok && t == "virtiofsd" {
			ok = fileExists("/usr/libexec/virtiofsd")
		}
		out[t] = ok
	}
	return out
}
