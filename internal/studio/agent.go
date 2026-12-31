// SPDX-License-Identifier: Apache-2.0

package studio

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/NVIDIA/NOCA/internal/libvirt"
	"github.com/google/uuid"
)

// PromptRequest launches one Computer-Use or IDE agent turn inside a Session.
type PromptRequest struct {
	SessionID       string   `json:"session_id"`
	Prompt          string   `json:"prompt"`
	Mode            string   `json:"mode"` // computer-use | opencode | noca
	Targets         []string `json:"targets"`
	ModelID         string   `json:"model_id"`
	AttachScreens   bool     `json:"attach_screens"`
	RequireApproval bool     `json:"require_approval"`
	MaxSteps        int      `json:"max_steps"`
	OpenCodeAttach  string   `json:"opencode_attach,omitempty"`
}

// ActiveRun tracks one in-flight agent run with pause/resume/inject/cancel controls.
type ActiveRun struct {
	ID        string
	SessionID string
	Cancel    context.CancelFunc

	mu         sync.Mutex
	Paused     bool
	Injected   []string
	Status     string
	Step       int
	LastAction string
}

type pendingApproval struct {
	ID        string         `json:"id"`
	SessionID string         `json:"session_id"`
	Tool      string         `json:"tool"`
	VM        string         `json:"vm,omitempty"`
	Args      map[string]any `json:"args,omitempty"`
	decision  chan bool
}

// AgentEngine runs multimodal Computer-Use, IDE tool-calling, and OpenCode sessions.
type AgentEngine struct {
	Store   *Store
	Fleet   *Fleet
	Screens *ScreenCapturer
	Input   *InputController
	LLM     *LLMClient
	Hub     *EventHub
	Swarm   *SwarmOrchestrator

	mu        sync.Mutex
	runs      map[string]*ActiveRun
	approvals map[string]*pendingApproval
}

// NewAgentEngine constructs an AgentEngine wired to Studio subsystems.
func NewAgentEngine(store *Store, fleet *Fleet, screens *ScreenCapturer, input *InputController, llm *LLMClient, hub *EventHub) *AgentEngine {
	if llm == nil {
		llm = NewLLMClient()
	}
	return &AgentEngine{
		Store:     store,
		Fleet:     fleet,
		Screens:   screens,
		Input:     input,
		LLM:       llm,
		Hub:       hub,
		runs:      map[string]*ActiveRun{},
		approvals: map[string]*pendingApproval{},
	}
}

// ActiveStatus returns live status for a running session, if any.
func (ae *AgentEngine) ActiveStatus(sessionID string) map[string]any {
	ae.mu.Lock()
	run, ok := ae.runs[sessionID]
	ae.mu.Unlock()
	if !ok {
		return map[string]any{"running": false}
	}
	run.mu.Lock()
	defer run.mu.Unlock()
	return map[string]any{
		"running":     true,
		"run_id":      run.ID,
		"status":      run.Status,
		"paused":      run.Paused,
		"step":        run.Step,
		"last_action": run.LastAction,
	}
}

// Pause toggles pause on a running session.
func (ae *AgentEngine) Pause(sessionID string, paused bool) bool {
	ae.mu.Lock()
	run, ok := ae.runs[sessionID]
	ae.mu.Unlock()
	if !ok {
		return false
	}
	run.mu.Lock()
	run.Paused = paused
	if paused {
		run.Status = "paused"
	} else {
		run.Status = "running"
	}
	status, step, lastAction := run.Status, run.Step, run.LastAction
	run.mu.Unlock()
	ae.publishState(sessionID, status, step, lastAction)
	return true
}

// Inject appends a mid-run user guidance note to an active session.
func (ae *AgentEngine) Inject(sessionID, text string) bool {
	ae.mu.Lock()
	run, ok := ae.runs[sessionID]
	ae.mu.Unlock()
	if !ok {
		return false
	}
	run.mu.Lock()
	run.Injected = append(run.Injected, text)
	run.Paused = false
	run.mu.Unlock()
	msg, _ := ae.Store.AppendMessage(Message{SessionID: sessionID, Role: "inject", Content: text})
	ae.Hub.Publish(Event{Type: "session.message", SessionID: sessionID, Data: msg})
	return true
}

// Cancel stops an active agent run for sessionID.
func (ae *AgentEngine) Cancel(sessionID string) bool {
	ae.mu.Lock()
	run, ok := ae.runs[sessionID]
	ae.mu.Unlock()
	if !ok {
		return false
	}
	run.Cancel()
	return true
}

// DecideApproval resolves an awaiting tool-approval prompt.
func (ae *AgentEngine) DecideApproval(approvalID string, approve bool) bool {
	ae.mu.Lock()
	pa, ok := ae.approvals[approvalID]
	if ok {
		delete(ae.approvals, approvalID)
	}
	ae.mu.Unlock()
	if !ok {
		return false
	}
	select {
	case pa.decision <- approve:
	default:
	}
	return true
}

// StartPrompt starts a background agent loop for req and returns the created user Message.
func (ae *AgentEngine) StartPrompt(parentCtx context.Context, req PromptRequest) (Session, Message, error) {
	sess, err := ae.ensureSession(req)
	if err != nil {
		return Session{}, Message{}, err
	}
	userMsg, err := ae.Store.AppendMessage(Message{
		SessionID: sess.ID,
		Role:      "user",
		Content:   req.Prompt,
		Meta:      map[string]any{"targets": sess.Targets, "mode": sess.Mode},
	})
	if err != nil {
		return Session{}, Message{}, err
	}
	ae.Hub.Publish(Event{Type: "session.message", SessionID: sess.ID, Data: userMsg})

	ctx, cancel := context.WithCancel(parentCtx)
	run := &ActiveRun{ID: uuid.NewString()[:8], SessionID: sess.ID, Cancel: cancel, Status: "running"}
	ae.registerRun(sess.ID, run)

	req.SessionID = sess.ID
	req.Targets = sess.Targets
	req.Mode = sess.Mode
	req.ModelID = sess.ModelID

	go ae.executeRun(ctx, run, req)
	return sess, userMsg, nil
}

// RunSync executes one Computer-Use prompt synchronously (used by Swarm workers and tests).
func (ae *AgentEngine) RunSync(ctx context.Context, req PromptRequest) (string, []ToolCallRecord, error) {
	sess, err := ae.ensureSession(req)
	if err != nil {
		return "", nil, err
	}
	_, _ = ae.Store.AppendMessage(Message{SessionID: sess.ID, Role: "user", Content: req.Prompt})
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	run := &ActiveRun{ID: uuid.NewString()[:8], SessionID: sess.ID, Cancel: cancel, Status: "running"}
	ae.registerRun(sess.ID, run)
	defer ae.unregisterRun(sess.ID, run)

	req.SessionID = sess.ID
	req.Targets = sess.Targets
	req.ModelID = sess.ModelID
	if strings.EqualFold(req.Mode, "opencode") {
		out, err := ae.runOpenCode(runCtx, run, req)
		return out, nil, err
	}
	return ae.runComputerUseLoop(runCtx, run, req)
}

func (ae *AgentEngine) ensureSession(req PromptRequest) (Session, error) {
	if req.SessionID != "" {
		if sess, err := ae.Store.GetSession(req.SessionID); err == nil {
			if len(req.Targets) > 0 {
				sess.Targets = req.Targets
			}
			if req.Mode != "" {
				sess.Mode = req.Mode
			}
			if req.ModelID != "" {
				sess.ModelID = req.ModelID
			}
			_ = ae.Store.UpdateSession(sess)
			return sess, nil
		}
	}
	title := truncateStr(strings.TrimSpace(req.Prompt), 48)
	return ae.Store.CreateSession(title, firstNonEmptyStr(req.Mode, "computer-use"), req.Targets, req.ModelID)
}

func (ae *AgentEngine) registerRun(sessionID string, run *ActiveRun) {
	ae.mu.Lock()
	if prev, ok := ae.runs[sessionID]; ok {
		prev.Cancel()
	}
	ae.runs[sessionID] = run
	ae.mu.Unlock()
}

func (ae *AgentEngine) unregisterRun(sessionID string, run *ActiveRun) {
	ae.mu.Lock()
	if cur, ok := ae.runs[sessionID]; ok && cur == run {
		delete(ae.runs, sessionID)
	}
	ae.mu.Unlock()
}

func (ae *AgentEngine) executeRun(ctx context.Context, run *ActiveRun, req PromptRequest) {
	defer ae.unregisterRun(req.SessionID, run)
	ae.publishState(req.SessionID, "running", 0, "starting")
	var err error
	switch strings.ToLower(req.Mode) {
	case "opencode":
		_, err = ae.runOpenCode(ctx, run, req)
	case "noca":
		err = ae.runNOCAHarnessPrompt(ctx, req)
	default:
		_, _, err = ae.runComputerUseLoop(ctx, run, req)
	}
	run.mu.Lock()
	step := run.Step
	run.mu.Unlock()
	if err != nil && ctx.Err() == nil {
		msg, _ := ae.Store.AppendMessage(Message{
			SessionID: req.SessionID,
			Role:      "system",
			Content:   "Error: " + err.Error(),
		})
		ae.Hub.Publish(Event{Type: "session.message", SessionID: req.SessionID, Data: msg})
		ae.publishState(req.SessionID, "error", step, err.Error())
		return
	}
	status := "idle"
	if ctx.Err() != nil {
		status = "cancelled"
	}
	ae.publishState(req.SessionID, status, step, "")
}

func (ae *AgentEngine) runComputerUseLoop(ctx context.Context, run *ActiveRun, req PromptRequest) (string, []ToolCallRecord, error) {
	profile, err := ae.Store.ResolveModel(req.ModelID)
	if err != nil {
		return "", nil, err
	}
	maxSteps := req.MaxSteps
	if maxSteps <= 0 || maxSteps > 120 {
		maxSteps = 50
	}
	history, err := ae.buildInitialConversation(ctx, req, profile.Vision)
	if err != nil {
		return "", nil, err
	}
	tools := ComputerUseToolSpecs()
	var allCalls []ToolCallRecord
	var finalReply string

	for step := 1; step <= maxSteps; step++ {
		if err := ae.waitIfPaused(ctx, run); err != nil {
			return finalReply, allCalls, err
		}
		history = ae.drainInjectedGuidance(run, history)
		run.mu.Lock()
		run.Step = step
		run.LastAction = "thinking"
		run.mu.Unlock()
		ae.publishState(req.SessionID, "thinking", step, fmt.Sprintf("model %s", profile.Model))

		resp, err := ae.LLM.Complete(ctx, profile, history, tools)
		if err != nil {
			return finalReply, allCalls, err
		}
		finalReply = resp.Content
		assistantMsg, err := ae.Store.AppendMessage(Message{
			SessionID: req.SessionID,
			Role:      "assistant",
			Content:   resp.Content,
			Thinking:  resp.Thinking,
			Meta:      map[string]any{"model": firstNonEmptyStr(resp.Model, profile.Model), "step": step},
		})
		if err == nil {
			ae.Hub.Publish(Event{Type: "session.message", SessionID: req.SessionID, Data: assistantMsg})
		}
		history = append(history, LLMMessage{Role: "assistant", Content: resp.Content, ToolCalls: resp.ToolCalls})
		if len(resp.ToolCalls) == 0 {
			return finalReply, allCalls, nil
		}
		records, nextMsgs := ae.executeToolBatch(ctx, run, req, assistantMsg, resp.ToolCalls, profile.Vision)
		allCalls = append(allCalls, records...)
		history = append(history, nextMsgs...)
	}
	return finalReply, allCalls, nil
}

func (ae *AgentEngine) buildInitialConversation(ctx context.Context, req PromptRequest, allowVision bool) ([]LLMMessage, error) {
	vms := ae.Fleet.ListVMs(ctx)
	sys := buildComputerUseSystemPrompt(req.Targets, vms)
	msgs := []LLMMessage{{Role: "system", Content: sys}}
	stored, err := ae.Store.ListMessages(req.SessionID)
	if err != nil {
		return nil, err
	}
	for _, m := range stored {
		switch m.Role {
		case "user", "assistant":
			msgs = append(msgs, LLMMessage{Role: m.Role, Content: m.Content})
		case "inject":
			msgs = append(msgs, LLMMessage{Role: "user", Content: "[User guidance]: " + m.Content})
		}
	}
	if req.AttachScreens && allowVision && len(req.Targets) > 0 {
		if parts := ae.captureTargetScreenParts(ctx, req.Targets); len(parts) > 0 {
			msgs = append(msgs, LLMMessage{Role: "user", Parts: parts})
		}
	}
	return msgs, nil
}

func (ae *AgentEngine) captureTargetScreenParts(ctx context.Context, targets []string) []LLMPart {
	var parts []LLMPart
	for _, vmName := range targets {
		f, uri, err := ae.Screens.CapturePNG(ctx, vmName, true)
		if err != nil {
			continue
		}
		parts = append(parts,
			LLMPart{Type: "text", Text: fmt.Sprintf("Current screen of VM %q (%dx%d, source=%s):", vmName, f.Width, f.Height, f.Source)},
			LLMPart{Type: "image_url", ImageURL: uri},
		)
	}
	return parts
}

func (ae *AgentEngine) waitIfPaused(ctx context.Context, run *ActiveRun) error {
	for {
		run.mu.Lock()
		paused := run.Paused
		run.mu.Unlock()
		if !paused {
			return ctx.Err()
		}
		if err := libvirt.SleepContext(ctx, 200*time.Millisecond); err != nil {
			return err
		}
	}
}

func (ae *AgentEngine) drainInjectedGuidance(run *ActiveRun, history []LLMMessage) []LLMMessage {
	run.mu.Lock()
	items := run.Injected
	run.Injected = nil
	run.mu.Unlock()
	for _, txt := range items {
		history = append(history, LLMMessage{Role: "user", Content: "[Live user guidance]: " + txt})
	}
	return history
}

func (ae *AgentEngine) executeToolBatch(
	ctx context.Context,
	run *ActiveRun,
	req PromptRequest,
	assistantMsg Message,
	calls []LLMToolCall,
	allowVision bool,
) ([]ToolCallRecord, []LLMMessage) {
	records := make([]ToolCallRecord, 0, len(calls))
	var nextMsgs []LLMMessage
	var extraVisionParts []LLMPart

	for _, tc := range calls {
		defaultVM := ""
		if len(req.Targets) > 0 {
			defaultVM = req.Targets[0]
		}
		rec, imgURI := ae.executeOneTool(ctx, run, req, tc, defaultVM)
		records = append(records, rec)
		assistantMsg.ToolCalls = records
		_ = ae.Store.UpdateMessage(assistantMsg)
		ae.Hub.Publish(Event{Type: "session.message", SessionID: req.SessionID, Data: assistantMsg})

		outText := rec.Result
		if rec.Error != "" {
			outText = "ERROR: " + rec.Error
		}
		nextMsgs = append(nextMsgs, LLMMessage{
			Role:       "tool",
			ToolCallID: tc.ID,
			Name:       tc.Name,
			Content:    outText,
		})
		if imgURI != "" && allowVision {
			extraVisionParts = append(extraVisionParts,
				LLMPart{Type: "text", Text: fmt.Sprintf("Screenshot from tool %s (%s):", tc.Name, rec.VM)},
				LLMPart{Type: "image_url", ImageURL: imgURI},
			)
		}
	}
	if len(extraVisionParts) > 0 {
		nextMsgs = append(nextMsgs, LLMMessage{Role: "user", Parts: extraVisionParts})
	}
	return records, nextMsgs
}

func (ae *AgentEngine) executeOneTool(
	ctx context.Context,
	run *ActiveRun,
	req PromptRequest,
	tc LLMToolCall,
	defaultVM string,
) (ToolCallRecord, string) {
	vmName := strArg(tc.Arguments, "vm", defaultVM)
	rec := ToolCallRecord{
		ID:     tc.ID,
		Name:   tc.Name,
		Args:   tc.Arguments,
		Status: "running",
		VM:     vmName,
	}
	run.mu.Lock()
	run.LastAction = fmt.Sprintf("%s(%s)", tc.Name, vmName)
	step, lastAction := run.Step, run.LastAction
	run.mu.Unlock()
	ae.publishState(req.SessionID, "acting", step, lastAction)

	if req.RequireApproval && isMutatingTool(tc.Name) {
		if !ae.requestApproval(ctx, req.SessionID, tc, vmName) {
			rec.Status = "denied"
			rec.Error = "denied by user"
			return rec, ""
		}
	}
	start := time.Now()
	result, imgURI, err := ae.DispatchTool(ctx, tc.Name, tc.Arguments, defaultVM)
	rec.DurationMS = time.Since(start).Milliseconds()
	if err != nil {
		rec.Status = "error"
		rec.Error = err.Error()
		return rec, ""
	}
	rec.Status = "ok"
	rec.Result = result
	rec.ImageData = imgURI
	return rec, imgURI
}

func (ae *AgentEngine) requestApproval(ctx context.Context, sessionID string, tc LLMToolCall, vmName string) bool {
	pa := &pendingApproval{
		ID:        uuid.NewString()[:8],
		SessionID: sessionID,
		Tool:      tc.Name,
		VM:        vmName,
		Args:      tc.Arguments,
		decision:  make(chan bool, 1),
	}
	ae.mu.Lock()
	ae.approvals[pa.ID] = pa
	ae.mu.Unlock()
	ae.Hub.Publish(Event{Type: "agent.approval", SessionID: sessionID, VM: vmName, Data: pa})
	ae.publishState(sessionID, "awaiting_approval", 0, tc.Name)
	select {
	case allow := <-pa.decision:
		return allow
	case <-ctx.Done():
		return false
	}
}

func isMutatingTool(name string) bool {
	switch name {
	case "vm_exec", "vm_write_file", "vm_stop", "vm_build", "vm_delete", "vm_spawn_disposable", "vm_mark_template", "swarm_launch", "host_script", "noca_task_start":
		return true
	default:
		return false
	}
}

// DispatchTool executes any Studio VM / Computer-Use / NOCA tool (shared by AgentEngine and MCP server).
func (ae *AgentEngine) DispatchTool(ctx context.Context, name string, args map[string]any, defaultVM string) (string, string, error) {
	if res, img, handled, err := ae.dispatchLifecycleTool(ctx, name, args, defaultVM); handled {
		return res, img, err
	}
	vmName := strArg(args, "vm", defaultVM)
	switch name {
	case "vm_list":
		return ae.toolVMList(ctx)
	case "vm_screenshot":
		return ae.toolVMScreenshot(ctx, vmName)
	case "vm_click":
		return ae.toolVMClick(ctx, vmName, args)
	case "vm_drag":
		return ae.toolVMDrag(ctx, vmName, args)
	case "vm_scroll":
		return ae.toolVMScroll(ctx, vmName, args)
	case "vm_type":
		return ae.toolVMType(ctx, vmName, args)
	case "vm_key":
		return ae.toolVMKey(ctx, vmName, args)
	case "vm_exec":
		return ae.toolVMExec(ctx, vmName, args)
	case "vm_read_file":
		return ae.toolVMReadFile(vmName, args)
	case "vm_write_file":
		return ae.toolVMWriteFile(vmName, args)
	case "vm_list_dir":
		return ae.toolVMListDir(ctx, vmName, args)
	case "vm_start":
		return ae.toolVMStart(ctx, vmName)
	case "vm_stop":
		return ae.toolVMStop(ctx, vmName)
	case "vm_spawn_disposable":
		return ae.toolVMSpawnDisposable(ctx, args)
	case "noca_task_start", "noca_task_status":
		return ae.toolNOCATask(ctx, name, args)
	default:
		return "", "", fmt.Errorf("unknown tool %q", name)
	}
}

func (ae *AgentEngine) toolVMList(ctx context.Context) (string, string, error) {
	b, _ := json.Marshal(ae.Fleet.ListVMs(ctx))
	return string(b), "", nil
}

func (ae *AgentEngine) toolVMScreenshot(ctx context.Context, vmName string) (string, string, error) {
	if vmName == "" {
		return "", "", fmt.Errorf("vm name is required")
	}
	f, uri, err := ae.Screens.CapturePNG(ctx, vmName, true)
	if err != nil {
		return "", "", err
	}
	return fmt.Sprintf("Captured %s (%dx%d via %s)", vmName, f.Width, f.Height, f.Source), uri, nil
}

func (ae *AgentEngine) toolVMClick(ctx context.Context, vmName string, args map[string]any) (string, string, error) {
	w, h := ae.Screens.LastDimensions(vmName)
	x, y := resolveCoord(args, "x", "y", w, h)
	btn := strArg(args, "button", "left")
	dbl := boolArg(args, "double", false)
	kind := "click"
	if dbl {
		kind = "double_click"
	}
	ae.Hub.PublishOverlay(OverlayHint{VM: vmName, Kind: kind, X: x, Y: y, Width: w, Height: h, Label: fmt.Sprintf("%s (%d,%d)", kind, x, y)})
	if err := ae.Input.Click(ctx, vmName, x, y, w, h, btn, dbl); err != nil {
		return "", "", err
	}
	return fmt.Sprintf("Clicked %s at (%d, %d) button=%s double=%v", vmName, x, y, btn, dbl), "", nil
}

func (ae *AgentEngine) toolVMDrag(ctx context.Context, vmName string, args map[string]any) (string, string, error) {
	w, h := ae.Screens.LastDimensions(vmName)
	x1, y1 := resolveCoord(args, "x1", "y1", w, h)
	x2, y2 := resolveCoord(args, "x2", "y2", w, h)
	ae.Hub.PublishOverlay(OverlayHint{VM: vmName, Kind: "drag", X: x1, Y: y1, X2: x2, Y2: y2, Width: w, Height: h, Label: fmt.Sprintf("drag (%d,%d)->(%d,%d)", x1, y1, x2, y2)})
	if err := ae.Input.Drag(ctx, vmName, x1, y1, x2, y2, w, h); err != nil {
		return "", "", err
	}
	return fmt.Sprintf("Dragged %s from (%d,%d) to (%d,%d)", vmName, x1, y1, x2, y2), "", nil
}

func (ae *AgentEngine) toolVMScroll(ctx context.Context, vmName string, args map[string]any) (string, string, error) {
	w, h := ae.Screens.LastDimensions(vmName)
	x, y := resolveCoord(args, "x", "y", w, h)
	dy := intArg(args, "dy", 3)
	ae.Hub.PublishOverlay(OverlayHint{VM: vmName, Kind: "scroll", X: x, Y: y, Width: w, Height: h, Label: fmt.Sprintf("scroll dy=%d", dy)})
	if err := ae.Input.Scroll(ctx, vmName, x, y, w, h, dy); err != nil {
		return "", "", err
	}
	return fmt.Sprintf("Scrolled %s at (%d,%d) dy=%d", vmName, x, y, dy), "", nil
}

func (ae *AgentEngine) toolVMType(ctx context.Context, vmName string, args map[string]any) (string, string, error) {
	text := strArg(args, "text", "")
	ae.Hub.PublishOverlay(OverlayHint{VM: vmName, Kind: "type", Label: "type: " + truncateStr(text, 40)})
	if err := ae.Input.TypeText(ctx, vmName, text); err != nil {
		return "", "", err
	}
	return fmt.Sprintf("Typed %d chars into %s", len(text), vmName), "", nil
}

func (ae *AgentEngine) toolVMKey(ctx context.Context, vmName string, args map[string]any) (string, string, error) {
	keys := strArg(args, "keys", "Return")
	ae.Hub.PublishOverlay(OverlayHint{VM: vmName, Kind: "key", Label: "key: " + keys})
	if err := ae.Input.KeyCombo(ctx, vmName, keys); err != nil {
		return "", "", err
	}
	return fmt.Sprintf("Sent key combo %q to %s", keys, vmName), "", nil
}

func (ae *AgentEngine) toolVMExec(ctx context.Context, vmName string, args map[string]any) (string, string, error) {
	command := strArg(args, "command", "")
	cwd := strArg(args, "cwd", "")
	gui := boolArg(args, "gui", false)
	detach := boolArg(args, "detach", false)
	timeoutSec := clampInt(intArg(args, "timeout_sec", 180), 5, 1800)
	ae.Hub.PublishOverlay(OverlayHint{VM: vmName, Kind: "exec", Label: "$ " + truncateStr(command, 50)})
	opts := libvirt.ExecOptions{
		Command:     command,
		Cwd:         cwd,
		GUI:         gui,
		Detach:      detach,
		TimeoutMS:   timeoutSec * 1000,
		SockTimeout: time.Duration(timeoutSec+15) * time.Second,
	}
	if detach {
		opts.TimeoutMS = 0
		opts.SockTimeout = 30 * time.Second
	}
	res, err := ae.Fleet.ExecGuestOpts(ctx, vmName, opts)
	if err != nil {
		return "", "", err
	}
	out, _ := json.Marshal(map[string]any{
		"exit_code": res.ExitCode,
		"pid":       res.PID,
		"stdout":    truncateStr(res.Stdout, 12000),
		"stderr":    truncateStr(res.Stderr, 4000),
	})
	return string(out), "", nil
}

func (ae *AgentEngine) toolVMReadFile(vmName string, args map[string]any) (string, string, error) {
	p := strArg(args, "path", "")
	data, err := ae.Fleet.ReadGuestFile(vmName, p)
	if err != nil {
		return "", "", err
	}
	return truncateStr(string(data), 16000), "", nil
}

func (ae *AgentEngine) toolVMWriteFile(vmName string, args map[string]any) (string, string, error) {
	p := strArg(args, "path", "")
	content := strArg(args, "content", "")
	if err := ae.Fleet.WriteGuestFile(vmName, p, []byte(content), 0o644); err != nil {
		return "", "", err
	}
	return fmt.Sprintf("Wrote %d bytes to %s:%s", len(content), vmName, p), "", nil
}

func (ae *AgentEngine) toolVMListDir(ctx context.Context, vmName string, args map[string]any) (string, string, error) {
	p := strArg(args, "path", "/")
	entries, err := ae.Fleet.ListGuestDir(ctx, vmName, p)
	if err != nil {
		return "", "", err
	}
	b, _ := json.Marshal(entries)
	return string(b), "", nil
}

func (ae *AgentEngine) toolVMStart(ctx context.Context, vmName string) (string, string, error) {
	c, err := libvirt.StartVM(ctx, ae.Fleet.Virsh, vmName, false, 60*time.Second, true)
	if err != nil {
		return "", "", err
	}
	if c != nil {
		c.Close()
	}
	ae.Hub.Publish(Event{Type: "fleet.update", VM: vmName})
	return fmt.Sprintf("Started VM %s", vmName), "", nil
}

func (ae *AgentEngine) toolVMStop(ctx context.Context, vmName string) (string, string, error) {
	if err := libvirt.StopVM(ctx, ae.Fleet.Virsh, vmName, false, 30*time.Second, true); err != nil {
		return "", "", err
	}
	ae.Hub.Publish(Event{Type: "fleet.update", VM: vmName})
	return fmt.Sprintf("Stopped VM %s", vmName), "", nil
}

func (ae *AgentEngine) toolVMSpawnDisposable(ctx context.Context, args map[string]any) (string, string, error) {
	tpl := strArg(args, "template", "")
	if tpl == "" {
		return "", "", fmt.Errorf("template name is required")
	}
	count := clampInt(intArg(args, "count", 1), 1, 256)
	var spawned []string
	for range count {
		h, err := libvirt.CreateDisposable(ctx, ae.Fleet.Virsh, tpl, libvirt.DisposableOptions{
			NoShare: true,
			Start:   true,
			Timeout: 120 * time.Second,
		})
		if err != nil {
			return "", "", err
		}
		if h.Client != nil {
			h.Client.Close()
		}
		_ = libvirt.SaveVM(h.Meta)
		spawned = append(spawned, h.Name)
		ae.Hub.Publish(Event{Type: "fleet.update", VM: h.Name})
	}
	b, _ := json.Marshal(map[string]any{"template": tpl, "spawned": spawned})
	return string(b), "", nil
}

func (ae *AgentEngine) toolNOCATask(ctx context.Context, name string, args map[string]any) (string, string, error) {
	sandboxID := strArg(args, "sandbox", "")
	taskID := strArg(args, "task_id", "studio-"+uuid.NewString()[:6])
	if sandboxID == "" {
		return "", "", fmt.Errorf("sandbox ID is required")
	}
	nocaBin := resolveNOCABin()
	var argv []string
	if name == "noca_task_start" {
		query := strArg(args, "query", "")
		argv = []string{"task", "start", sandboxID, "--task-id", taskID, "--query", query, "-o", "json"}
	} else {
		argv = []string{"task", "status", sandboxID, "--task-id", taskID, "-o", "json"}
	}
	out, err := exec.CommandContext(ctx, nocaBin, argv...).CombinedOutput()
	if err != nil {
		return "", "", fmt.Errorf("noca %s: %s: %w", strings.Join(argv, " "), strings.TrimSpace(string(out)), err)
	}
	return strings.TrimSpace(string(out)), "", nil
}

func (ae *AgentEngine) runNOCAHarnessPrompt(ctx context.Context, req PromptRequest) error {
	target := ""
	if len(req.Targets) > 0 {
		target = req.Targets[0]
	}
	res, _, err := ae.toolNOCATask(ctx, "noca_task_start", map[string]any{
		"sandbox": target,
		"query":   req.Prompt,
	})
	if err != nil {
		return err
	}
	msg, _ := ae.Store.AppendMessage(Message{
		SessionID: req.SessionID,
		Role:      "assistant",
		Content:   "Started NOCA harness task:\n```json\n" + res + "\n```",
	})
	ae.Hub.Publish(Event{Type: "session.message", SessionID: req.SessionID, Data: msg})
	return nil
}

func (ae *AgentEngine) publishState(sessionID, status string, step int, detail string) {
	ae.Hub.Publish(Event{
		Type:      "agent.state",
		SessionID: sessionID,
		Data:      map[string]any{"status": status, "step": step, "detail": detail},
	})
}

func buildComputerUseSystemPrompt(targets []string, vms []StudioVM) string {
	var b strings.Builder
	b.WriteString("You are NOCA Studio, an autonomous Multi-VM Provisioning, Computer-Use, and AI Swarm Engineer operating KVM/libvirt VMs (vmfe), Looking Glass displays, Open-IOV vGSP GPUs, and NOCA sandboxes.\n")
	b.WriteString("You can:\n")
	b.WriteString("1. Build & install brand-new Linux or Windows VMs from scratch using vm_list_presets, vm_list_media, and vm_build (including unattended Windows ISO installs with Looking Glass B8 IDD, virtio-win, and vmfe-guest).\n")
	b.WriteString("2. Manage read-only TemplateVMs (vm_list_templates, vm_mark_template, vm_clone_template) and spawn batches of fast disposable VMs (vm_spawn_disposable).\n")
	b.WriteString("3. Launch & size multi-VM AI agent swarms (swarm_launch, swarm_status) with coordinator, parallel, or pipeline strategies — deciding the right swarm_size (1..9) when asked.\n")
	b.WriteString("4. Control VMs directly via BOTH fast shell/file tools (vm_exec, vm_read_file, vm_write_file, vm_list_dir) AND visual GUI tools (vm_screenshot, vm_click, vm_drag, vm_scroll, vm_type, vm_key, vm_open_viewer).\n")
	b.WriteString("Rules:\n- Only VMs with provider=libvirt can be controlled by vm_start/vm_exec/vm_screenshot; ignore stale provider=byovm entries unless the user explicitly mentions them.\n- Call vm_list_media to inspect local ISOs and cloud disk images before creating new VMs.\n- When installing Windows with vm_build(preset='windows-desktop', install=true), Windows Setup runs in the background — work on other VMs in parallel, then call vm_wait_install(vm=...) to wait for Windows + Looking Glass B8 provisioning to finish and boot cleanly.\n- For airgapped Linux VMs: either pass airgapped=true on vm_build (with optional read-only virtio-fs shares like /host/path:/mnt/share:ro) OR provision packages first and then call vm_set_airgap(vm=..., airgapped=true) to sever all NICs at the hypervisor level. vmfe-guest works over virtio-serial even when completely airgapped.\n- Use vm_transfer_file to copy binaries or text files between 'host', airgapped Linux VMs, and Windows VMs.\n- To launch a GUI application on a Windows VM desktop visible in Looking Glass, call vm_exec with gui=true and detach=true, then verify visually with vm_screenshot.\n- Keep sparse qcow2 disk sizes sensible (25-40 GiB for Windows, 10-20 GiB for Linux unless more is requested).\n")
	if len(targets) > 0 {
		b.WriteString("Selected target VM(s): " + strings.Join(targets, ", ") + "\n")
	}
	if len(vms) > 0 {
		b.WriteString("Known fleet:\n")
		for _, v := range vms {
			fmt.Fprintf(&b, "- %s (provider=%s, os=%s, state=%s, ip=%s, agent=%v, display=%s)\n", v.Name, v.Provider, v.OS, v.State, v.IP, v.AgentReady, v.Display)
		}
	}
	return b.String()
}

// ComputerUseToolSpecs returns the OpenAI/Anthropic JSON Schema specs for all Studio VM tools.
func ComputerUseToolSpecs() []LLMToolSpec {
	base := []LLMToolSpec{
		{Name: "vm_list", Description: "List all VMs, their provider (libvirt vs byovm), OS, power state, IP, and guest agent readiness.", Parameters: objSchema(nil, nil)},
		{Name: "vm_screenshot", Description: "Capture the current live display screenshot of a VM (Looking Glass LGMP or QEMU framebuffer).", Parameters: objSchema(map[string]any{"vm": strProp("Target VM name")}, []string{"vm"})},
		{Name: "vm_click", Description: "Click at pixel (x, y) on a VM display.", Parameters: objSchema(map[string]any{"vm": strProp("Target VM name"), "x": intProp("Pixel X coordinate"), "y": intProp("Pixel Y coordinate"), "button": strProp("left|middle|right"), "double": boolProp("Double-click")}, []string{"vm", "x", "y"})},
		{Name: "vm_drag", Description: "Drag left mouse button from (x1, y1) to (x2, y2) on a VM display.", Parameters: objSchema(map[string]any{"vm": strProp("Target VM name"), "x1": intProp("Start X"), "y1": intProp("Start Y"), "x2": intProp("End X"), "y2": intProp("End Y")}, []string{"vm", "x1", "y1", "x2", "y2"})},
		{Name: "vm_scroll", Description: "Scroll mouse wheel at (x, y); negative dy scrolls up, positive scrolls down.", Parameters: objSchema(map[string]any{"vm": strProp("Target VM name"), "x": intProp("X"), "y": intProp("Y"), "dy": intProp("Scroll ticks")}, []string{"vm", "x", "y", "dy"})},
		{Name: "vm_type", Description: "Type text into the VM via keyboard events.", Parameters: objSchema(map[string]any{"vm": strProp("Target VM name"), "text": strProp("Text to type")}, []string{"vm", "text"})},
		{Name: "vm_key", Description: "Press a key or key combination (e.g. Return, Escape, ctrl+c, alt+f4, super).", Parameters: objSchema(map[string]any{"vm": strProp("Target VM name"), "keys": strProp("Key or combo")}, []string{"vm", "keys"})},
		{Name: "vm_exec", Description: "Execute a shell/program command inside the VM via vmfe-guest (supports gui=true & detach=true for launching Windows/Linux GUI apps, and timeout_sec up to 1800).", Parameters: objSchema(map[string]any{
			"vm": strProp("Target VM name"), "command": strProp("Command to run"), "cwd": strProp("Optional working directory"),
			"gui": boolProp("Launch on interactive desktop session (Windows/Linux GUI)"), "detach": boolProp("Return immediately with PID without waiting"),
			"timeout_sec": intProp("Timeout seconds (default 180, max 1800)"),
		}, []string{"vm", "command"})},
		{Name: "vm_read_file", Description: "Read a text file inside the VM via vmfe-guest.", Parameters: objSchema(map[string]any{"vm": strProp("Target VM name"), "path": strProp("Guest file path")}, []string{"vm", "path"})},
		{Name: "vm_write_file", Description: "Write text content to a file inside the VM via vmfe-guest.", Parameters: objSchema(map[string]any{"vm": strProp("Target VM name"), "path": strProp("Guest file path"), "content": strProp("File contents")}, []string{"vm", "path", "content"})},
		{Name: "vm_list_dir", Description: "List directory contents inside the VM via vmfe-guest.", Parameters: objSchema(map[string]any{"vm": strProp("Target VM name"), "path": strProp("Guest directory path")}, []string{"vm"})},
		{Name: "vm_start", Description: "Power on a stopped local libvirt VM.", Parameters: objSchema(map[string]any{"vm": strProp("Target VM name")}, []string{"vm"})},
		{Name: "vm_stop", Description: "Gracefully stop a running local libvirt VM.", Parameters: objSchema(map[string]any{"vm": strProp("Target VM name")}, []string{"vm"})},
		{Name: "vm_spawn_disposable", Description: "Spawn 1..9 fresh ephemeral disposable VMs from a TemplateVM.", Parameters: objSchema(map[string]any{"template": strProp("TemplateVM name"), "count": intProp("Number of disposables (1..9, default 1)")}, []string{"template"})},
		{Name: "noca_task_start", Description: "Start a native NOCA harness task on a linked NOCA sandbox.", Parameters: objSchema(map[string]any{"sandbox": strProp("Sandbox ID"), "query": strProp("Task prompt")}, []string{"sandbox", "query"})},
		{Name: "noca_task_status", Description: "Check status of a NOCA harness task.", Parameters: objSchema(map[string]any{"sandbox": strProp("Sandbox ID"), "task_id": strProp("Task ID")}, []string{"sandbox", "task_id"})},
	}
	return append(base, lifecycleToolSpecs()...)
}

func objSchema(props map[string]any, req []string) map[string]any {
	if props == nil {
		props = map[string]any{}
	}
	s := map[string]any{"type": "object", "properties": props}
	if len(req) > 0 {
		s["required"] = req
	}
	return s
}

func strProp(desc string) map[string]any  { return map[string]any{"type": "string", "description": desc} }
func intProp(desc string) map[string]any  { return map[string]any{"type": "integer", "description": desc} }
func boolProp(desc string) map[string]any { return map[string]any{"type": "boolean", "description": desc} }

func strArg(m map[string]any, key, fallback string) string {
	if m == nil {
		return fallback
	}
	if v, ok := m[key].(string); ok && strings.TrimSpace(v) != "" {
		return v
	}
	return fallback
}

func intArg(m map[string]any, key string, fallback int) int {
	if m == nil {
		return fallback
	}
	switch v := m[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return int(n)
		}
	}
	return fallback
}

func boolArg(m map[string]any, key string, fallback bool) bool {
	if m == nil {
		return fallback
	}
	if v, ok := m[key].(bool); ok {
		return v
	}
	return fallback
}

func resolveCoord(m map[string]any, xKey, yKey string, w, h int) (int, int) {
	x := intArg(m, xKey, w/2)
	y := intArg(m, yKey, h/2)
	return clampInt(x, 0, max(1, w-1)), clampInt(y, 0, max(1, h-1))
}

func resolveNOCABin() string {
	if p, err := exec.LookPath("noca"); err == nil {
		return p
	}
	return "./bin/noca"
}
