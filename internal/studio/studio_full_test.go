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
	"sync/atomic"
	"testing"
	"time"

	"github.com/NVIDIA/NOCA/internal/libvirt"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func buildSyntheticLGMP(format uint32, w, h, pitch int, pixelBytes []byte) []byte {
	const msgTableOff = 128
	const payloadOff = 192
	payloadSz := kvmfrFrameHdrSz + pitch*h
	buf := make([]byte, payloadOff+payloadSz)
	binary.LittleEndian.PutUint32(buf[0:4], lgmpMagic)
	binary.LittleEndian.PutUint32(buf[12:16], 1)
	binary.LittleEndian.PutUint32(buf[36:40], 1)
	binary.LittleEndian.PutUint32(buf[44:48], 1)
	binary.LittleEndian.PutUint32(buf[48:52], msgTableOff)
	binary.LittleEndian.PutUint32(buf[msgTableOff+4:msgTableOff+8], uint32(payloadSz))
	binary.LittleEndian.PutUint32(buf[msgTableOff+8:msgTableOff+12], payloadOff)
	binary.LittleEndian.PutUint32(buf[payloadOff+0:payloadOff+4], format)
	binary.LittleEndian.PutUint32(buf[payloadOff+12:payloadOff+16], uint32(w))
	binary.LittleEndian.PutUint32(buf[payloadOff+16:payloadOff+20], uint32(h))
	binary.LittleEndian.PutUint32(buf[payloadOff+32:payloadOff+36], uint32(pitch))
	binary.LittleEndian.PutUint32(buf[payloadOff+36:payloadOff+40], kvmfrFrameHdrSz)
	copy(buf[payloadOff+kvmfrFrameHdrSz:], pixelBytes)
	return buf
}

func TestLGMPAllPixelFormats(t *testing.T) {
	// RGBA32
	rgbaBuf := buildSyntheticLGMP(kvmfrFmtRGBA32, 1, 1, 4, []byte{11, 22, 33, 255})
	f, err := ParseLGMPFrame(rgbaBuf)
	if err != nil || f.Image.RGBAAt(0, 0).R != 11 || f.Image.RGBAAt(0, 0).B != 33 {
		t.Fatalf("RGBA32 decode failed: err=%v px=%+v", err, f.Image)
	}
	// RGB24
	rgbBuf := buildSyntheticLGMP(kvmfrFmtRGB24, 1, 1, 3, []byte{44, 55, 66})
	f, err = ParseLGMPFrame(rgbBuf)
	if err != nil || f.Image.RGBAAt(0, 0).G != 55 {
		t.Fatalf("RGB24 decode failed: err=%v", err)
	}
	// RGBA10 (10-bit packed)
	var packed [4]byte
	v := uint32(200<<2) | uint32(100<<12) | uint32(50<<22)
	binary.LittleEndian.PutUint32(packed[:], v)
	r10Buf := buildSyntheticLGMP(kvmfrFmtRGBA10, 1, 1, 4, packed[:])
	f, err = ParseLGMPFrame(r10Buf)
	if err != nil || f.Image.RGBAAt(0, 0).R != 200 || f.Image.RGBAAt(0, 0).G != 100 || f.Image.RGBAAt(0, 0).B != 50 {
		t.Fatalf("RGBA10 decode failed: err=%v px=%+v", err, f.Image.RGBAAt(0, 0))
	}
	// Unsupported format rejected cleanly
	badBuf := buildSyntheticLGMP(99, 1, 1, 4, []byte{0, 0, 0, 0})
	if _, err := ParseLGMPFrame(badBuf); err != ErrLGMPInactive {
		t.Fatalf("expected ErrLGMPInactive for unknown format, got %v", err)
	}
}

func TestOpenRouterFloatUsageAndAnthropicProtocol(t *testing.T) {
	// OpenRouter returns float cost and nested token details inside usage.
	raw := []byte(`{"model":"deepseek/deepseek-v4.1-flash-1214","choices":[{"message":{"content":"OK","reasoning":"brief thought"}}],"usage":{"prompt_tokens":10,"cost":0.00000544,"prompt_tokens_details":{"cached_tokens":0}}}`)
	resp, err := decodeOpenAIResponse(raw)
	if err != nil || resp.Content != "OK" || resp.Thinking != "brief thought" {
		t.Fatalf("decodeOpenAIResponse float usage: resp=%+v err=%v", resp, err)
	}

	anthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("anthropic-version") == "" {
			t.Errorf("missing anthropic-version header")
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "claude-sonnet-4-5",
			"content": []any{
				map[string]any{"type": "thinking", "thinking": "checking"},
				map[string]any{"type": "text", "text": "Ready"},
				map[string]any{"type": "tool_use", "id": "tu_1", "name": "vm_list", "input": map[string]any{}},
			},
		})
	}))
	defer anthSrv.Close()

	client := NewLLMClient()
	aresp, err := client.Complete(context.Background(), ModelProfile{
		ProviderType: "anthropic", BaseURL: anthSrv.URL, Model: "claude-sonnet-4-5", Tools: true, Vision: true,
	}, []LLMMessage{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: "hi"},
	}, ComputerUseToolSpecs()[:1])
	if err != nil || aresp.Content != "Ready" || aresp.Thinking != "checking" || len(aresp.ToolCalls) != 1 {
		t.Fatalf("anthropic complete failed: resp=%+v err=%v", aresp, err)
	}
}

func TestAgentApprovalDenyAndInject(t *testing.T) {
	var calls atomic.Int32
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model": "mock",
				"choices": []any{map[string]any{"message": map[string]any{
					"content": "Trying host script.",
					"tool_calls": []any{map[string]any{
						"id":       "tc_1",
						"function": map[string]any{"name": "host_script", "arguments": `{"script":"echo should-not-run"}`},
					}},
				}}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model":   "mock",
			"choices": []any{map[string]any{"message": map[string]any{"content": "Understood, skipped denied tool."}}},
		})
	}))
	defer mockLLM.Close()

	st, err := NewStudio(Options{
		DBPath: filepath.Join(t.TempDir(), "approve.db"),
		Virsh:  &libvirt.Virsh{URI: "qemu:///system", Runner: &fakeVirshRunner{}},
	})
	if err != nil {
		t.Fatalf("NewStudio: %v", err)
	}
	defer func() { _ = st.Close() }()
	_ = st.Store.SaveModel(ModelProfile{
		ID: "mock", Name: "Mock", ProviderType: "openai", BaseURL: mockLLM.URL, Model: "mock", Tools: true, IsDefault: true,
	})

	ch, unsub := st.Hub.Subscribe()
	defer unsub()

	go func() {
		for ev := range ch {
			if ev.Type == "agent.approval" {
				if pa, ok := ev.Data.(*pendingApproval); ok {
					st.Agent.DecideApproval(pa.ID, false)
					return
				}
			}
		}
	}()

	reply, recs, err := st.Agent.RunSync(context.Background(), PromptRequest{
		Prompt:          "Run host script",
		Mode:            "computer-use",
		ModelID:         "mock",
		RequireApproval: true,
	})
	if err != nil {
		t.Fatalf("RunSync: %v", err)
	}
	if len(recs) != 1 || recs[0].Status != "denied" || !strings.Contains(reply, "denied") {
		t.Fatalf("expected denied tool call, got reply=%q recs=%+v", reply, recs)
	}
}

func TestSwarmPipelineHandoffAndAutoSize(t *testing.T) {
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		raw, _ := json.Marshal(body)
		s := string(raw)
		content := "STAGE_1_TOKEN"
		if strings.Contains(s, "STAGE_1_TOKEN") && !strings.Contains(s, "Synthesize") {
			content = "STAGE_2_RECEIVED_STAGE_1"
		} else if strings.Contains(s, "Synthesize") {
			content = "Pipeline summary complete."
		} else if strings.Contains(s, "optimal number of parallel VMs") {
			content = `{"size":3}`
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model":   "mock",
			"choices": []any{map[string]any{"message": map[string]any{"content": content}}},
		})
	}))
	defer mockLLM.Close()

	st, err := NewStudio(Options{
		DBPath: filepath.Join(t.TempDir(), "pipe.db"),
		Virsh:  &libvirt.Virsh{URI: "qemu:///system", Runner: &fakeVirshRunner{}},
	})
	if err != nil {
		t.Fatalf("NewStudio: %v", err)
	}
	defer func() { _ = st.Close() }()
	_ = st.Store.SaveModel(ModelProfile{
		ID: "mock", Name: "Mock", ProviderType: "openai", BaseURL: mockLLM.URL, Model: "mock", Tools: true, IsDefault: true,
	})

	if sz := st.Swarm.decideAutoSwarmSize(context.Background(), "benchmark 3 distros", "mock"); sz != 3 {
		t.Fatalf("decideAutoSwarmSize = %d, want 3", sz)
	}

	sw, err := st.Swarm.Launch(context.Background(), SwarmRequest{
		Goal: "Build then test", Strategy: "pipeline", Mode: "computer-use",
		ModelID: "mock", Targets: []string{"vm-build", "vm-test"},
	})
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	done := waitForSwarmCompletion(t, st.Store, sw.ID, 5*time.Second)
	if done.Status != "completed" || done.Workers[1].Output != "STAGE_2_RECEIVED_STAGE_1" {
		t.Fatalf("pipeline handoff failed: %+v", done.Workers)
	}
}

func TestMCPServerInMemoryToolsAndCall(t *testing.T) {
	st, err := NewStudio(Options{
		DBPath: filepath.Join(t.TempDir(), "mcp.db"),
		Virsh:  &libvirt.Virsh{URI: "qemu:///system", Runner: &fakeVirshRunner{}},
	})
	if err != nil {
		t.Fatalf("NewStudio: %v", err)
	}
	defer func() { _ = st.Close() }()

	srv := NewMCPServer(st.Agent, st.Swarm)
	t1, t2 := mcp.NewInMemoryTransports()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	go func() { _ = srv.Run(ctx, t1) }()

	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1.0"}, nil)
	cs, err := client.Connect(ctx, t2, nil)
	if err != nil {
		t.Fatalf("mcp Connect: %v", err)
	}
	defer func() { _ = cs.Close() }()

	tools, err := cs.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil || len(tools.Tools) < 15 {
		t.Fatalf("ListTools: len=%d err=%v", len(tools.Tools), err)
	}
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "vm_list_presets"})
	if err != nil || res.IsError {
		t.Fatalf("CallTool vm_list_presets: res=%+v err=%v", res, err)
	}
}

func TestModelTestEndpointHTTP(t *testing.T) {
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model":   "mock-1",
			"choices": []any{map[string]any{"message": map[string]any{"content": "OK"}}},
		})
	}))
	defer mockLLM.Close()

	st, err := NewStudio(Options{
		DBPath: filepath.Join(t.TempDir(), "mtest.db"),
		Virsh:  &libvirt.Virsh{URI: "qemu:///system", Runner: &fakeVirshRunner{}},
	})
	if err != nil {
		t.Fatalf("NewStudio: %v", err)
	}
	defer func() { _ = st.Close() }()
	_ = st.Store.SaveModel(ModelProfile{
		ID: "mock-test", Name: "Mock", ProviderType: "openai", BaseURL: mockLLM.URL, Model: "mock-1", IsDefault: true,
	})

	srv := httptest.NewServer(st.Handler())
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/api/models/test", "application/json", bytes.NewBufferString(`{"model_id":"mock-test"}`))
	if err != nil {
		t.Fatalf("POST /api/models/test: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var doc map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil || doc["ok"] != true {
		t.Fatalf("unexpected /api/models/test response: %+v err=%v", doc, err)
	}
}
