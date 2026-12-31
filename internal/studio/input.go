// SPDX-License-Identifier: Apache-2.0

package studio

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/NVIDIA/NOCA/internal/libvirt"
)

// InputController injects pointer and keyboard events into libvirt QEMU domains
// via QMP input-send-event (absolute USB tablet + QKeyCode keyboard).
type InputController struct {
	Virsh *libvirt.Virsh
}

// NewInputController returns an InputController backed by v.
func NewInputController(v *libvirt.Virsh) *InputController {
	if v == nil {
		v = libvirt.NewVirsh()
	}
	return &InputController{Virsh: v}
}

// InputEvent is one QEMU QMP input-send-event payload entry.
type InputEvent struct {
	Type string         `json:"type"`
	Data map[string]any `json:"data"`
}

// ScaleToTablet converts pixel coordinates (x, y) in a (width x height) screen
// to QEMU USB tablet absolute axis range [0, 32767].
func ScaleToTablet(x, y, width, height int) (int, int) {
	if width <= 1 {
		width = 1280
	}
	if height <= 1 {
		height = 800
	}
	tx := clampInt(int(math.Round(float64(x)*32767.0/float64(width-1))), 0, 32767)
	ty := clampInt(int(math.Round(float64(y)*32767.0/float64(height-1))), 0, 32767)
	return tx, ty
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// SendEvents dispatches a batch of QMP input-send-event items to vmName.
func (ic *InputController) SendEvents(ctx context.Context, vmName string, events []InputEvent) error {
	if len(events) == 0 {
		return nil
	}
	cmd := map[string]any{
		"execute":   "input-send-event",
		"arguments": map[string]any{"events": events},
	}
	raw, err := json.Marshal(cmd)
	if err != nil {
		return err
	}
	_, err = ic.Virsh.Run(ctx, "qemu-monitor-command", vmName, string(raw))
	return err
}

func absMoveEvents(x, y, width, height int) []InputEvent {
	tx, ty := ScaleToTablet(x, y, width, height)
	return []InputEvent{
		{Type: "abs", Data: map[string]any{"axis": "x", "value": tx}},
		{Type: "abs", Data: map[string]any{"axis": "y", "value": ty}},
	}
}

func btnEvent(button string, down bool) InputEvent {
	if button == "" {
		button = "left"
	}
	return InputEvent{Type: "btn", Data: map[string]any{"button": button, "down": down}}
}

func keyEvent(qcode string, down bool) InputEvent {
	return InputEvent{
		Type: "key",
		Data: map[string]any{
			"key":  map[string]any{"type": "qcode", "data": qcode},
			"down": down,
		},
	}
}

// Move moves the VM pointer to pixel (x, y).
func (ic *InputController) Move(ctx context.Context, vmName string, x, y, width, height int) error {
	return ic.SendEvents(ctx, vmName, absMoveEvents(x, y, width, height))
}

// Click moves the pointer to (x, y) and presses/releases button (optionally twice).
func (ic *InputController) Click(ctx context.Context, vmName string, x, y, width, height int, button string, double bool) error {
	button = normalizeMouseButton(button)
	if err := ic.SendEvents(ctx, vmName, absMoveEvents(x, y, width, height)); err != nil {
		return err
	}
	if err := ic.SendEvents(ctx, vmName, []InputEvent{btnEvent(button, true), btnEvent(button, false)}); err != nil {
		return err
	}
	if double {
		_ = libvirt.SleepContext(ctx, 70*time.Millisecond)
		return ic.SendEvents(ctx, vmName, []InputEvent{btnEvent(button, true), btnEvent(button, false)})
	}
	return nil
}

// Drag drags the left mouse button from (x1, y1) to (x2, y2).
func (ic *InputController) Drag(ctx context.Context, vmName string, x1, y1, x2, y2, width, height int) error {
	if err := ic.SendEvents(ctx, vmName, absMoveEvents(x1, y1, width, height)); err != nil {
		return err
	}
	if err := ic.SendEvents(ctx, vmName, []InputEvent{btnEvent("left", true)}); err != nil {
		return err
	}
	const steps = 6
	for i := 1; i <= steps; i++ {
		cx := x1 + (x2-x1)*i/steps
		cy := y1 + (y2-y1)*i/steps
		if err := ic.SendEvents(ctx, vmName, absMoveEvents(cx, cy, width, height)); err != nil {
			return err
		}
		_ = libvirt.SleepContext(ctx, 20*time.Millisecond)
	}
	return ic.SendEvents(ctx, vmName, []InputEvent{btnEvent("left", false)})
}

// Scroll scrolls the mouse wheel at (x, y); negative dy scrolls up, positive scrolls down.
func (ic *InputController) Scroll(ctx context.Context, vmName string, x, y, width, height, dy int) error {
	if err := ic.SendEvents(ctx, vmName, absMoveEvents(x, y, width, height)); err != nil {
		return err
	}
	btn := "wheel-down"
	count := dy
	if dy < 0 {
		btn = "wheel-up"
		count = -dy
	}
	if count == 0 {
		count = 3
	}
	if count > 20 {
		count = 20
	}
	events := make([]InputEvent, 0, count*2)
	for range count {
		events = append(events, btnEvent(btn, true), btnEvent(btn, false))
	}
	return ic.SendEvents(ctx, vmName, events)
}

// KeyCombo presses and releases a key combination such as "ctrl+c", "alt+f4", or "Return".
func (ic *InputController) KeyCombo(ctx context.Context, vmName, combo string) error {
	parts := strings.Split(strings.TrimSpace(combo), "+")
	qcodes := make([]string, 0, len(parts))
	for _, p := range parts {
		qc, ok := ResolveQKeyCode(p)
		if !ok {
			return fmt.Errorf("unknown key %q in combo %q", p, combo)
		}
		qcodes = append(qcodes, qc)
	}
	events := make([]InputEvent, 0, len(qcodes)*2)
	for _, qc := range qcodes {
		events = append(events, keyEvent(qc, true))
	}
	for i := len(qcodes) - 1; i >= 0; i-- {
		events = append(events, keyEvent(qcodes[i], false))
	}
	return ic.SendEvents(ctx, vmName, events)
}

// TypeText types a UTF-8/ASCII text string into the VM via QMP key events.
func (ic *InputController) TypeText(ctx context.Context, vmName, text string) error {
	const batchLimit = 24
	var batch []InputEvent
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		err := ic.SendEvents(ctx, vmName, batch)
		batch = batch[:0]
		return err
	}
	for _, r := range text {
		qc, shift, ok := runeToQKeyCode(r)
		if !ok {
			continue
		}
		if shift {
			batch = append(batch, keyEvent("shift", true), keyEvent(qc, true), keyEvent(qc, false), keyEvent("shift", false))
		} else {
			batch = append(batch, keyEvent(qc, true), keyEvent(qc, false))
		}
		if len(batch) >= batchLimit {
			if err := flush(); err != nil {
				return err
			}
			_ = libvirt.SleepContext(ctx, 15*time.Millisecond)
		}
	}
	return flush()
}

func normalizeMouseButton(b string) string {
	switch strings.ToLower(strings.TrimSpace(b)) {
	case "right", "2", "r":
		return "right"
	case "middle", "1", "m":
		return "middle"
	default:
		return "left"
	}
}

var namedQKeyCodes = map[string]string{
	"ctrl": "ctrl", "control": "ctrl", "lctrl": "ctrl", "rctrl": "ctrl_r",
	"alt": "alt", "lalt": "alt", "ralt": "alt_r",
	"shift": "shift", "lshift": "shift", "rshift": "shift_r",
	"super": "meta_l", "meta": "meta_l", "win": "meta_l", "cmd": "meta_l",
	"enter": "ret", "return": "ret", "ret": "ret",
	"esc": "esc", "escape": "esc",
	"tab": "tab", "space": "spc", "spc": "spc",
	"backspace": "backspace", "bs": "backspace",
	"del": "delete", "delete": "delete",
	"ins": "insert", "insert": "insert",
	"home": "home", "end": "end",
	"pageup": "pgup", "pgup": "pgup", "pagedown": "pgdn", "pgdn": "pgdn",
	"up": "up", "down": "down", "left": "left", "right": "right",
	"capslock": "caps_lock", "print": "print", "sysrq": "sysrq",
	"f1": "f1", "f2": "f2", "f3": "f3", "f4": "f4", "f5": "f5", "f6": "f6",
	"f7": "f7", "f8": "f8", "f9": "f9", "f10": "f10", "f11": "f11", "f12": "f12",
	"minus": "minus", "equal": "equal", "slash": "slash", "backslash": "backslash",
	"dot": "dot", "comma": "comma", "semicolon": "semicolon",
}

// ResolveQKeyCode resolves a human-friendly key name to a QEMU QKeyCode string.
func ResolveQKeyCode(name string) (string, bool) {
	key := strings.ToLower(strings.TrimSpace(name))
	if qc, ok := namedQKeyCodes[key]; ok {
		return qc, true
	}
	if len(key) == 1 {
		r := rune(key[0])
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			return key, true
		}
		if qc, _, ok := runeToQKeyCode(r); ok {
			return qc, true
		}
	}
	return "", false
}

var punctQKeyMap = map[rune]struct {
	qc    string
	shift bool
}{
	' ': {"spc", false}, '\n': {"ret", false}, '\r': {"ret", false}, '\t': {"tab", false},
	'-': {"minus", false}, '_': {"minus", true},
	'=': {"equal", false}, '+': {"equal", true},
	'[': {"bracket_left", false}, '{': {"bracket_left", true},
	']': {"bracket_right", false}, '}': {"bracket_right", true},
	';': {"semicolon", false}, ':': {"semicolon", true},
	'\'': {"apostrophe", false}, '"': {"apostrophe", true},
	'`': {"grave_accent", false}, '~': {"grave_accent", true},
	'\\': {"backslash", false}, '|': {"backslash", true},
	',': {"comma", false}, '<': {"comma", true},
	'.': {"dot", false}, '>': {"dot", true},
	'/': {"slash", false}, '?': {"slash", true},
	'!': {"1", true}, '@': {"2", true}, '#': {"3", true}, '$': {"4", true}, '%': {"5", true},
	'^': {"6", true}, '&': {"7", true}, '*': {"8", true}, '(': {"9", true}, ')': {"0", true},
}

func runeToQKeyCode(r rune) (string, bool, bool) {
	if r >= 'a' && r <= 'z' {
		return string(r), false, true
	}
	if r >= 'A' && r <= 'Z' {
		return string(r - 'A' + 'a'), true, true
	}
	if r >= '0' && r <= '9' {
		return string(r), false, true
	}
	if entry, ok := punctQKeyMap[r]; ok {
		return entry.qc, entry.shift, true
	}
	return "", false, false
}
