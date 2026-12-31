// SPDX-License-Identifier: Apache-2.0

package studio

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NVIDIA/NOCA/internal/libvirt"
	"github.com/gorilla/websocket"
)

type fakeVirshRunner struct {
	mu   sync.Mutex
	cmds [][]string
}

func (f *fakeVirshRunner) Run(_ context.Context, name string, args ...string) (string, error) {
	f.mu.Lock()
	f.cmds = append(f.cmds, append([]string{name}, args...))
	f.mu.Unlock()
	return `{"return":{}}`, nil
}

func (f *fakeVirshRunner) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.cmds)
}

func (f *fakeVirshRunner) joined() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var lines []string
	for _, c := range f.cmds {
		lines = append(lines, strings.Join(c, " "))
	}
	return strings.Join(lines, "\n")
}

func TestLGMPFrameParser(t *testing.T) {
	if _, err := ParseLGMPFrame([]byte("NOT_LGMP")); err != ErrLGMPInactive {
		t.Fatalf("expected ErrLGMPInactive, got %v", err)
	}
	buf := make([]byte, 512)
	binary.LittleEndian.PutUint32(buf[0:4], lgmpMagic)
	binary.LittleEndian.PutUint32(buf[12:16], 1) // numQueues
	// Queue 0 at offset 32
	binary.LittleEndian.PutUint32(buf[36:40], 1)   // numMessages
	binary.LittleEndian.PutUint32(buf[44:48], 1)   // position
	binary.LittleEndian.PutUint32(buf[48:52], 128) // msgTableOff
	// Message entry 0 at offset 128
	const payloadOff = 192
	const payloadSz = kvmfrFrameHdrSz + 2*2*4
	binary.LittleEndian.PutUint32(buf[132:136], payloadSz)
	binary.LittleEndian.PutUint32(buf[136:140], payloadOff)
	// KVMFRFrame at payloadOff: 2x2 BGRA32
	binary.LittleEndian.PutUint32(buf[payloadOff+0:payloadOff+4], kvmfrFmtBGRA32)
	binary.LittleEndian.PutUint32(buf[payloadOff+12:payloadOff+16], 2)
	binary.LittleEndian.PutUint32(buf[payloadOff+16:payloadOff+20], 2)
	binary.LittleEndian.PutUint32(buf[payloadOff+32:payloadOff+36], 8)
	binary.LittleEndian.PutUint32(buf[payloadOff+36:payloadOff+40], kvmfrFrameHdrSz)
	// Pixel (0,0): B=10, G=20, R=30, A=255
	p0 := payloadOff + kvmfrFrameHdrSz
	buf[p0], buf[p0+1], buf[p0+2], buf[p0+3] = 10, 20, 30, 255

	frame, err := ParseLGMPFrame(buf)
	if err != nil {
		t.Fatalf("ParseLGMPFrame: %v", err)
	}
	if frame.Width != 2 || frame.Height != 2 {
		t.Fatalf("unexpected dims %dx%d", frame.Width, frame.Height)
	}
	c := frame.Image.RGBAAt(0, 0)
	if c.R != 30 || c.G != 20 || c.B != 10 || c.A != 255 {
		t.Fatalf("unexpected pixel %+v", c)
	}
}

func TestDecodePPMAndScreenshot(t *testing.T) {
	var buf bytes.Buffer
	buf.WriteString("P6\n# QEMU screendump\n2 1\n255\n")
	buf.Write([]byte{255, 0, 128, 10, 20, 30})
	img, err := DecodeScreenshotBytes(buf.Bytes())
	if err != nil {
		t.Fatalf("DecodeScreenshotBytes: %v", err)
	}
	b := img.Bounds()
	if b.Dx() != 2 || b.Dy() != 1 {
		t.Fatalf("unexpected bounds %v", b)
	}
	r, g, bl, _ := img.At(0, 0).RGBA()
	if r>>8 != 255 || g>>8 != 0 || bl>>8 != 128 {
		t.Fatalf("unexpected RGB %d,%d,%d", r>>8, g>>8, bl>>8)
	}
}

func TestInputControllerQMP(t *testing.T) {
	fr := &fakeVirshRunner{}
	ic := NewInputController(&libvirt.Virsh{URI: "qemu:///system", Runner: fr})
	ctx := context.Background()

	tx, ty := ScaleToTablet(640, 400, 1280, 800)
	if tx < 16000 || tx > 16500 || ty < 16000 || ty > 16500 {
		t.Fatalf("unexpected tablet scale (%d,%d)", tx, ty)
	}
	if err := ic.Click(ctx, "vm1", 100, 200, 1280, 800, "left", false); err != nil {
		t.Fatalf("Click: %v", err)
	}
	if err := ic.KeyCombo(ctx, "vm1", "ctrl+alt+delete"); err != nil {
		t.Fatalf("KeyCombo: %v", err)
	}
	if err := ic.TypeText(ctx, "vm1", "Hi!"); err != nil {
		t.Fatalf("TypeText: %v", err)
	}
	if err := ic.Scroll(ctx, "vm1", 100, 200, 1280, 800, -2); err != nil {
		t.Fatalf("Scroll: %v", err)
	}
	joined := fr.joined()
	for _, want := range []string{"input-send-event", `"delete"`, `"shift"`, `"wheel-up"`} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected %s in QMP calls:\n%s", want, joined)
		}
	}
}

func TestStorePersistence(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "studio.db")
	st, err := OpenStore(dbPath)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer func() { _ = st.Close() }()

	if err := st.SaveModel(ModelProfile{
		ID: "test:m1", Name: "Test Vision", ProviderType: "openai",
		BaseURL: "http://127.0.0.1:9999/v1", Model: "vision-1", APIKey: "secret-key",
		Vision: true, Tools: true, Source: "custom", IsDefault: true,
	}); err != nil {
		t.Fatalf("SaveModel: %v", err)
	}
	resolved, err := st.ResolveModel("")
	if err != nil || resolved.ID != "test:m1" {
		t.Fatalf("ResolveModel: %+v err=%v", resolved, err)
	}

	sess, err := st.CreateSession("My Session", "computer-use", []string{"vm1"}, resolved.ID)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	msg, err := st.AppendMessage(Message{
		SessionID: sess.ID, Role: "assistant", Content: "Done", Thinking: "checked screen",
		ToolCalls: []ToolCallRecord{{ID: "c1", Name: "vm_click", Status: "ok", VM: "vm1"}},
	})
	if err != nil || msg.ID == "" {
		t.Fatalf("AppendMessage: %v", err)
	}
	msgs, err := st.ListMessages(sess.ID)
	if err != nil || len(msgs) != 1 || len(msgs[0].ToolCalls) != 1 {
		t.Fatalf("ListMessages: %+v err=%v", msgs, err)
	}

	sw := SwarmRun{ID: "swarm-1", Title: "Test Swarm", Goal: "Run tests", Strategy: "parallel", Mode: "computer-use", Status: "running", Workers: []SwarmWorker{{ID: "w1", VM: "vm1", Status: "running"}}}
	if err := st.SaveSwarm(sw); err != nil {
		t.Fatalf("SaveSwarm: %v", err)
	}
	got, err := st.GetSwarm("swarm-1")
	if err != nil || len(got.Workers) != 1 {
		t.Fatalf("GetSwarm: %+v err=%v", got, err)
	}
}

func TestComputerUseAgentLoopWithMockVisionLLM(t *testing.T) {
	var step atomic.Int32
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := step.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model": "mock-vision",
				"choices": []any{map[string]any{
					"message": map[string]any{
						"content": "<think>Need to click the launch button.</think>Clicking launch button.",
						"tool_calls": []any{map[string]any{
							"id": "call_1",
							"function": map[string]any{
								"name":      "vm_click",
								"arguments": `{"vm":"demo-vm","x":320,"y":240,"button":"left"}`,
							},
						}},
					},
				}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "mock-vision",
			"choices": []any{map[string]any{
				"message": map[string]any{"content": "Clicked (320, 240) on demo-vm successfully."},
			}},
		})
	}))
	defer mockLLM.Close()

	fr := &fakeVirshRunner{}
	st, err := NewStudio(Options{
		DBPath: filepath.Join(t.TempDir(), "agent.db"),
		Virsh:  &libvirt.Virsh{URI: "qemu:///system", Runner: fr},
	})
	if err != nil {
		t.Fatalf("NewStudio: %v", err)
	}
	defer func() { _ = st.Close() }()
	_ = st.Store.SaveModel(ModelProfile{
		ID: "mock", Name: "Mock", ProviderType: "openai",
		BaseURL: mockLLM.URL, Model: "mock-vision", Vision: true, Tools: true, IsDefault: true,
	})

	ch, unsub := st.Hub.Subscribe()
	defer unsub()

	reply, calls, err := st.Agent.RunSync(context.Background(), PromptRequest{
		Prompt:  "Click launch button",
		Mode:    "computer-use",
		Targets: []string{"demo-vm"},
		ModelID: "mock",
	})
	if err != nil {
		t.Fatalf("RunSync: %v", err)
	}
	if !strings.Contains(reply, "Clicked (320, 240)") || len(calls) != 1 || calls[0].Name != "vm_click" {
		t.Fatalf("unexpected reply=%q calls=%+v", reply, calls)
	}
	if fr.count() == 0 {
		t.Fatalf("expected QMP click commands to be dispatched")
	}
	if !sawEventType(ch, "agent.overlay") {
		t.Fatalf("expected agent.overlay event on hub")
	}
}

func sawEventType(ch <-chan Event, want string) bool {
	for {
		select {
		case ev := <-ch:
			if ev.Type == want {
				return true
			}
		default:
			return false
		}
	}
}

func TestSwarmCoordinatorAndParallel(t *testing.T) {
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		raw, _ := json.Marshal(body)
		s := string(raw)
		content := "Worker completed successfully."
		if strings.Contains(s, "Break this goal") {
			content = `{"plan":"Split across 2 VMs","subtasks":["Check Linux VM","Check Windows VM"]}`
		} else if strings.Contains(s, "Synthesize the multi-VM") {
			content = "All 2 VMs verified green."
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model":   "mock-swarm",
			"choices": []any{map[string]any{"message": map[string]any{"content": content}}},
		})
	}))
	defer mockLLM.Close()

	st, err := NewStudio(Options{
		DBPath: filepath.Join(t.TempDir(), "swarm.db"),
		Virsh:  &libvirt.Virsh{URI: "qemu:///system", Runner: &fakeVirshRunner{}},
	})
	if err != nil {
		t.Fatalf("NewStudio: %v", err)
	}
	defer func() { _ = st.Close() }()
	_ = st.Store.SaveModel(ModelProfile{
		ID: "mock", Name: "Mock", ProviderType: "openai",
		BaseURL: mockLLM.URL, Model: "mock-swarm", Vision: true, Tools: true, IsDefault: true,
	})

	sw, err := st.Swarm.Launch(context.Background(), SwarmRequest{
		Goal:     "Verify health on both VMs",
		Strategy: "coordinator",
		Mode:     "computer-use",
		ModelID:  "mock",
		Targets:  []string{"vm-a", "vm-b"},
	})
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	done := waitForSwarmCompletion(t, st.Store, sw.ID, 5*time.Second)
	if done.Status != "completed" || len(done.Workers) != 2 {
		t.Fatalf("unexpected final swarm: %+v", done)
	}
	if done.Workers[0].Subtask != "Check Linux VM" || !strings.Contains(done.Summary, "verified green") {
		t.Fatalf("unexpected plan/summary: plan=%q summary=%q workers=%+v", done.Plan, done.Summary, done.Workers)
	}
}

func waitForSwarmCompletion(t *testing.T, store *Store, id string, timeout time.Duration) SwarmRun {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		sw, err := store.GetSwarm(id)
		if err == nil && (sw.Status == "completed" || sw.Status == "failed" || sw.Status == "cancelled") {
			return sw
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for swarm %s", id)
	return SwarmRun{}
}

func TestStudioHTTPAndWebSocketAPI(t *testing.T) {
	fr := &fakeVirshRunner{}
	st, err := NewStudio(Options{
		DBPath: filepath.Join(t.TempDir(), "http.db"),
		Virsh:  &libvirt.Virsh{URI: "qemu:///system", Runner: fr},
	})
	if err != nil {
		t.Fatalf("NewStudio: %v", err)
	}
	defer func() { _ = st.Close() }()
	_ = st.Store.SaveModel(ModelProfile{
		ID: "m-secret", Name: "Secret", ProviderType: "openai",
		BaseURL: "http://127.0.0.1:9999/v1", Model: "m1", APIKey: "sk-live-do-not-leak",
	})

	srv := httptest.NewServer(st.Handler())
	defer srv.Close()

	checkGETContains(t, srv.URL+"/", "NOCA Studio")
	checkGETContains(t, srv.URL+"/api/health", `"noca-studio"`)
	checkGETContains(t, srv.URL+"/api/media", `"media"`)
	if got := normalizeModelForEndpoint("https://openrouter.ai/api/v1", "openrouter/google/gemini-4-neon"); got != "google/gemini-4-neon" {
		t.Fatalf("normalizeModelForEndpoint = %q", got)
	}
	resp, err := http.Get(srv.URL + "/api/models")
	if err != nil {
		t.Fatalf("GET /api/models: %v", err)
	}
	var modelsBody bytes.Buffer
	_, _ = modelsBody.ReadFrom(resp.Body)
	_ = resp.Body.Close()
	if strings.Contains(modelsBody.String(), "sk-live-do-not-leak") {
		t.Fatalf("API key leaked in GET /api/models response")
	}

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial /ws: %v", err)
	}
	defer func() { _ = conn.Close() }()

	st.Hub.Publish(Event{Type: "fleet.update", VM: "vm-ws"})
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	var ev Event
	if err := conn.ReadJSON(&ev); err != nil || ev.Type != "fleet.update" || ev.VM != "vm-ws" {
		t.Fatalf("unexpected ws event: %+v err=%v", ev, err)
	}
}

func checkGETContains(t *testing.T, url, want string) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	if resp.StatusCode != 200 || !strings.Contains(buf.String(), want) {
		t.Fatalf("GET %s status=%d missing %q", url, resp.StatusCode, want)
	}
}

func TestOpenCodeEventParser(t *testing.T) {
	var textBuf, thinkBuf strings.Builder
	var calls []ToolCallRecord
	parseOpenCodeEvent(`{"type":"reasoning","part":{"text":"checking VM"}}`, &textBuf, &thinkBuf, &calls)
	parseOpenCodeEvent(`{"type":"text","part":{"text":"Done!"}}`, &textBuf, &thinkBuf, &calls)
	parseOpenCodeEvent(`{"type":"tool_use","part":{"callID":"t1","tool":"vm_exec","state":{"status":"completed","input":{"vm":"u1","command":"id"},"output":"uid=0"}}}`, &textBuf, &thinkBuf, &calls)
	if thinkBuf.String() != "checking VM" || textBuf.String() != "Done!" || len(calls) != 1 || calls[0].VM != "u1" {
		t.Fatalf("unexpected parse: text=%q think=%q calls=%+v", textBuf.String(), thinkBuf.String(), calls)
	}
}
