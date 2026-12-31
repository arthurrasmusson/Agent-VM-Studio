// SPDX-License-Identifier: Apache-2.0

package studio

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/NVIDIA/NOCA/internal/libvirt"
)

// CapturedFrame holds a captured VM display image with metadata.
type CapturedFrame struct {
	VM         string    `json:"vm"`
	Source     string    `json:"source"` // looking-glass-lgmp | qemu-framebuffer
	Width      int       `json:"width"`
	Height     int       `json:"height"`
	CapturedAt time.Time `json:"captured_at"`
	Image      image.Image
	JPEG       []byte
	PNG        []byte
}

// ScreenCapturer captures live frames from Looking Glass LGMP shared memory or
// QEMU/libvirt screendump with short-TTL per-VM caching.
type ScreenCapturer struct {
	Virsh    *libvirt.Virsh
	CacheTTL time.Duration

	mu    sync.Mutex
	cache map[string]CapturedFrame
}

// NewScreenCapturer constructs a ScreenCapturer with default 200ms frame cache.
func NewScreenCapturer(v *libvirt.Virsh) *ScreenCapturer {
	if v == nil {
		v = libvirt.NewVirsh()
	}
	return &ScreenCapturer{
		Virsh:    v,
		CacheTTL: 200 * time.Millisecond,
		cache:    map[string]CapturedFrame{},
	}
}

// Capture grabs a frame for vmName (using cache when fresh unless force is true).
func (sc *ScreenCapturer) Capture(ctx context.Context, vmName string, force bool) (CapturedFrame, error) {
	if !force {
		if f, ok := sc.cached(vmName); ok {
			return f, nil
		}
	}
	if f, ok := sc.tryLGMP(vmName); ok {
		sc.store(vmName, f)
		return f, nil
	}
	if force {
		if f, ok := sc.tryWindowsIDDCapture(ctx, vmName); ok {
			sc.store(vmName, f)
			return f, nil
		}
	}
	f, err := sc.captureVirsh(ctx, vmName)
	if err != nil {
		// Hardware vGSP Windows VMs often run with `-vga none` (Looking Glass DXGI/IDD only),
		// where virsh screenshot has no emulated framebuffer; fall back to guest screen capture.
		if !force {
			if idd, ok := sc.tryWindowsIDDCapture(ctx, vmName); ok {
				sc.store(vmName, idd)
				return idd, nil
			}
		}
		return CapturedFrame{}, err
	}
	sc.store(vmName, f)
	return f, nil
}

func (sc *ScreenCapturer) tryWindowsIDDCapture(_ context.Context, vmName string) (CapturedFrame, bool) {
	meta, err := libvirt.LoadVM(vmName)
	if err != nil || meta.Spec.EffectiveOS() != "windows" || meta.KVMFRName == "" || meta.AgentSock == "" {
		return CapturedFrame{}, false
	}
	if !fileExistsPath(meta.AgentSock) {
		return CapturedFrame{}, false
	}
	c := libvirt.NewGuestClient(meta.AgentSock)
	defer c.Close()
	if err := c.Connect(2 * time.Second); err != nil {
		return CapturedFrame{}, false
	}
	const ps = `Add-Type -AssemblyName System.Windows.Forms,System.Drawing; ` +
		`$s=[System.Windows.Forms.Screen]::PrimaryScreen.Bounds; ` +
		`$b=New-Object System.Drawing.Bitmap($s.Width,$s.Height); ` +
		`$g=[System.Drawing.Graphics]::FromImage($b); ` +
		`$g.CopyFromScreen($s.Location,[System.Drawing.Point]::Empty,$s.Size); ` +
		`$ms=New-Object System.IO.MemoryStream; ` +
		`$b.Save($ms,[System.Drawing.Imaging.ImageFormat]::Png); ` +
		`[Convert]::ToBase64String($ms.ToArray())`
	res, err := c.Exec(libvirt.ExecOptions{
		Argv:        []string{"powershell.exe", "-NoProfile", "-WindowStyle", "Hidden", "-Command", ps},
		TimeoutMS:   8000,
		SockTimeout: 10 * time.Second,
	})
	if err != nil || res.ExitCode != 0 {
		return CapturedFrame{}, false
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(res.Stdout))
	if err != nil || len(raw) < 128 {
		return CapturedFrame{}, false
	}
	img, err := png.Decode(bytes.NewReader(raw))
	if err != nil {
		return CapturedFrame{}, false
	}
	b := img.Bounds()
	return CapturedFrame{
		VM:         vmName,
		Source:     "looking-glass-idd",
		Width:      b.Dx(),
		Height:     b.Dy(),
		CapturedAt: time.Now(),
		Image:      img,
		PNG:        raw,
	}, true
}

// CaptureJPEG returns JPEG-encoded bytes along with dimensions and source.
func (sc *ScreenCapturer) CaptureJPEG(ctx context.Context, vmName string, quality int, force bool) (CapturedFrame, error) {
	f, err := sc.Capture(ctx, vmName, force)
	if err != nil {
		return CapturedFrame{}, err
	}
	if len(f.JPEG) == 0 && f.Image != nil {
		if quality <= 0 || quality > 100 {
			quality = 80
		}
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, f.Image, &jpeg.Options{Quality: quality}); err != nil {
			return CapturedFrame{}, err
		}
		f.JPEG = buf.Bytes()
		sc.store(vmName, f)
	}
	return f, nil
}

// CapturePNG returns lossless PNG bytes and base64 data URI for vision models.
func (sc *ScreenCapturer) CapturePNG(ctx context.Context, vmName string, force bool) (CapturedFrame, string, error) {
	f, err := sc.Capture(ctx, vmName, force)
	if err != nil {
		return CapturedFrame{}, "", err
	}
	if len(f.PNG) == 0 && f.Image != nil {
		var buf bytes.Buffer
		if err := png.Encode(&buf, f.Image); err != nil {
			return CapturedFrame{}, "", err
		}
		f.PNG = buf.Bytes()
		sc.store(vmName, f)
	}
	uri := "data:image/png;base64," + base64.StdEncoding.EncodeToString(f.PNG)
	return f, uri, nil
}

// LastDimensions returns the most recently observed framebuffer size for vmName.
func (sc *ScreenCapturer) LastDimensions(vmName string) (int, int) {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	if f, ok := sc.cache[vmName]; ok && f.Width > 0 && f.Height > 0 {
		return f.Width, f.Height
	}
	return 1280, 800
}

func (sc *ScreenCapturer) cached(vmName string) (CapturedFrame, bool) {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	f, ok := sc.cache[vmName]
	if !ok {
		return CapturedFrame{}, false
	}
	ttl := sc.CacheTTL
	if f.Source == "looking-glass-idd" && ttl < 1500*time.Millisecond {
		ttl = 1500 * time.Millisecond
	}
	if time.Since(f.CapturedAt) > ttl {
		return CapturedFrame{}, false
	}
	return f, true
}

func (sc *ScreenCapturer) store(vmName string, f CapturedFrame) {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	sc.cache[vmName] = f
}

func (sc *ScreenCapturer) tryLGMP(vmName string) (CapturedFrame, bool) {
	meta, err := libvirt.LoadVM(vmName)
	if err != nil || meta.KVMFRName == "" {
		return CapturedFrame{}, false
	}
	shmPath := filepath.Join("/dev/shm", meta.KVMFRName)
	lf, err := ReadLGMPFrame(shmPath)
	if err != nil {
		return CapturedFrame{}, false
	}
	return CapturedFrame{
		VM:         vmName,
		Source:     "looking-glass-lgmp",
		Width:      lf.Width,
		Height:     lf.Height,
		CapturedAt: time.Now(),
		Image:      lf.Image,
	}, true
}

func (sc *ScreenCapturer) captureVirsh(ctx context.Context, vmName string) (CapturedFrame, error) {
	tmp, err := os.CreateTemp("", "noca-studio-shot-*.ppm")
	if err != nil {
		return CapturedFrame{}, err
	}
	path := tmp.Name()
	_ = tmp.Close()
	defer func() { _ = os.Remove(path) }()

	if _, err := sc.Virsh.Run(ctx, "screenshot", vmName, path); err != nil {
		return CapturedFrame{}, fmt.Errorf("virsh screenshot %s: %w", vmName, err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return CapturedFrame{}, err
	}
	img, err := DecodeScreenshotBytes(raw)
	if err != nil {
		return CapturedFrame{}, fmt.Errorf("decode screenshot %s: %w", vmName, err)
	}
	b := img.Bounds()
	return CapturedFrame{
		VM:         vmName,
		Source:     "qemu-framebuffer",
		Width:      b.Dx(),
		Height:     b.Dy(),
		CapturedAt: time.Now(),
		Image:      img,
	}, nil
}

// DecodeScreenshotBytes decodes QEMU PPM (P6) or PNG screenshot payloads.
func DecodeScreenshotBytes(raw []byte) (image.Image, error) {
	if bytes.HasPrefix(raw, []byte{0x89, 'P', 'N', 'G'}) {
		return png.Decode(bytes.NewReader(raw))
	}
	if bytes.HasPrefix(raw, []byte("P6")) {
		return DecodePPM(bytes.NewReader(raw))
	}
	img, _, err := image.Decode(bytes.NewReader(raw))
	return img, err
}

// DecodePPM parses a binary PPM (P6) framebuffer dump into an *image.RGBA.
func DecodePPM(r io.Reader) (*image.RGBA, error) {
	br := bufio.NewReader(r)
	magic, err := nextPPMToken(br)
	if err != nil || magic != "P6" {
		return nil, fmt.Errorf("unsupported PPM header %q", magic)
	}
	wStr, err := nextPPMToken(br)
	if err != nil {
		return nil, err
	}
	hStr, err := nextPPMToken(br)
	if err != nil {
		return nil, err
	}
	maxStr, err := nextPPMToken(br)
	if err != nil {
		return nil, err
	}
	w, err := strconv.Atoi(wStr)
	if err != nil || w <= 0 || w > 16384 {
		return nil, fmt.Errorf("invalid PPM width %q", wStr)
	}
	h, err := strconv.Atoi(hStr)
	if err != nil || h <= 0 || h > 16384 {
		return nil, fmt.Errorf("invalid PPM height %q", hStr)
	}
	maxVal, err := strconv.Atoi(maxStr)
	if err != nil || maxVal != 255 {
		return nil, fmt.Errorf("unsupported PPM maxval %q", maxStr)
	}
	rgb := make([]byte, w*h*3)
	if _, err := io.ReadFull(br, rgb); err != nil {
		return nil, err
	}
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := range w * h {
		s, d := i*3, i*4
		img.Pix[d], img.Pix[d+1], img.Pix[d+2], img.Pix[d+3] = rgb[s], rgb[s+1], rgb[s+2], 0xff
	}
	return img, nil
}

func nextPPMToken(br *bufio.Reader) (string, error) {
	var tok strings.Builder
	for {
		b, err := br.ReadByte()
		if err != nil {
			return tok.String(), err
		}
		if b == '#' {
			if err := skipPPMLine(br); err != nil {
				return "", err
			}
			continue
		}
		if b == ' ' || b == '\t' || b == '\r' || b == '\n' {
			if tok.Len() > 0 {
				return tok.String(), nil
			}
			continue
		}
		tok.WriteByte(b)
	}
}

func skipPPMLine(br *bufio.Reader) error {
	for {
		b, err := br.ReadByte()
		if err != nil || b == '\n' {
			return err
		}
	}
}
