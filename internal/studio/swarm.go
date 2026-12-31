// SPDX-License-Identifier: Apache-2.0

package studio

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/NVIDIA/NOCA/internal/libvirt"
	"github.com/google/uuid"
)

// SwarmRequest configures a Multi-VM AI Agent Swarm execution.
type SwarmRequest struct {
	Title           string   `json:"title"`
	Goal            string   `json:"goal"`
	Strategy        string   `json:"strategy"` // parallel | coordinator | pipeline
	Mode            string   `json:"mode"`     // computer-use | opencode
	ModelID         string   `json:"model_id"`
	Targets         []string `json:"targets"`
	SpawnTemplate   string   `json:"spawn_template,omitempty"`
	SpawnCount      int      `json:"spawn_count,omitempty"`
	SwarmSize       int      `json:"swarm_size,omitempty"` // 0 = AI decides (1..4), 1..9 = explicit count
	AutoBuildPreset string   `json:"auto_build_preset,omitempty"`
	AutoCleanup     bool     `json:"auto_cleanup"`
	AttachScreens   bool     `json:"attach_screens"`
	MaxSteps        int      `json:"max_steps,omitempty"`
}

// SwarmOrchestrator coordinates concurrent AI agent workers across multiple VMs.
type SwarmOrchestrator struct {
	Store *Store
	Fleet *Fleet
	Agent *AgentEngine
	LLM   *LLMClient
	Hub   *EventHub

	mu      sync.Mutex
	cancels map[string]context.CancelFunc
}

// NewSwarmOrchestrator creates a SwarmOrchestrator.
func NewSwarmOrchestrator(store *Store, fleet *Fleet, agent *AgentEngine, llm *LLMClient, hub *EventHub) *SwarmOrchestrator {
	if llm == nil {
		llm = NewLLMClient()
	}
	return &SwarmOrchestrator{
		Store:   store,
		Fleet:   fleet,
		Agent:   agent,
		LLM:     llm,
		Hub:     hub,
		cancels: map[string]context.CancelFunc{},
	}
}

// Launch creates a persisted SwarmRun and starts execution in the background.
func (so *SwarmOrchestrator) Launch(parentCtx context.Context, req SwarmRequest) (SwarmRun, error) {
	if strings.TrimSpace(req.Goal) == "" {
		return SwarmRun{}, fmt.Errorf("swarm goal is required")
	}
	title := firstNonEmptyStr(strings.TrimSpace(req.Title), cleanShortTitle(req.Goal, 56))
	sw := SwarmRun{
		ID:       "swarm-" + uuid.NewString()[:8],
		Title:    title,
		Goal:     strings.TrimSpace(req.Goal),
		Strategy: firstNonEmptyStr(req.Strategy, "coordinator"),
		Mode:     firstNonEmptyStr(req.Mode, "computer-use"),
		ModelID:  req.ModelID,
		Status:   "planning",
		Workers:  initialSwarmWorkers(req),
	}
	if err := so.Store.SaveSwarm(sw); err != nil {
		return SwarmRun{}, err
	}
	so.Hub.Publish(Event{Type: "swarm.update", SwarmID: sw.ID, Data: sw})

	ctx, cancel := context.WithCancel(parentCtx)
	so.mu.Lock()
	so.cancels[sw.ID] = cancel
	so.mu.Unlock()

	go so.executeSwarm(ctx, sw, req)
	return sw, nil
}

func cleanShortTitle(s string, maxLen int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= maxLen {
		return s
	}
	return strings.TrimSpace(s[:maxLen-1]) + "…"
}

// Cancel aborts a running swarm and its active worker agents.
func (so *SwarmOrchestrator) Cancel(swarmID string) bool {
	so.mu.Lock()
	cancel, ok := so.cancels[swarmID]
	so.mu.Unlock()
	if !ok {
		return false
	}
	cancel()
	return true
}

// CancelAll aborts all currently running swarms (called on Studio shutdown).
func (so *SwarmOrchestrator) CancelAll() {
	so.mu.Lock()
	cancels := make([]context.CancelFunc, 0, len(so.cancels))
	for _, fn := range so.cancels {
		cancels = append(cancels, fn)
	}
	so.mu.Unlock()
	for _, fn := range cancels {
		fn()
	}
}

func initialSwarmWorkers(req SwarmRequest) []SwarmWorker {
	var workers []SwarmWorker
	for i, vmName := range req.Targets {
		workers = append(workers, SwarmWorker{
			ID:      fmt.Sprintf("w%d", i+1),
			VM:      vmName,
			Subtask: req.Goal,
			Status:  "queued",
		})
	}
	for i := range req.SpawnCount {
		workers = append(workers, SwarmWorker{
			ID:         fmt.Sprintf("w%d", len(workers)+1),
			Template:   req.SpawnTemplate,
			Disposable: true,
			Subtask:    req.Goal,
			Status:     "queued",
		})
		_ = i
	}
	return workers
}

func (so *SwarmOrchestrator) executeSwarm(ctx context.Context, sw SwarmRun, req SwarmRequest) {
	defer func() {
		so.mu.Lock()
		delete(so.cancels, sw.ID)
		so.mu.Unlock()
	}()

	var mu sync.Mutex
	save := func() {
		mu.Lock()
		copySw := sw
		copySw.Workers = append([]SwarmWorker(nil), sw.Workers...)
		mu.Unlock()
		_ = so.Store.SaveSwarm(copySw)
		so.Hub.Publish(Event{Type: "swarm.update", SwarmID: sw.ID, Data: copySw})
	}

	if len(sw.Workers) == 0 {
		if err := so.autoProvisionWorkers(ctx, &sw, req, save); err != nil {
			sw.Status = "failed"
			sw.Error = err.Error()
			sw.Summary = "Swarm setup failed: " + err.Error()
			save()
			return
		}
	}

	if sw.Strategy == "coordinator" && len(sw.Workers) > 1 {
		so.planSubtasks(ctx, &sw, req)
		save()
	}

	sw.Status = "running"
	save()

	handles := so.prepareDisposables(ctx, &sw, &mu, save)
	defer so.cleanupDisposables(handles, req.AutoCleanup)

	if sw.Strategy == "pipeline" {
		so.runPipeline(ctx, &sw, req, &mu, save)
	} else {
		so.runParallel(ctx, &sw, req, &mu, save)
	}

	if ctx.Err() != nil {
		sw.Status = "cancelled"
		save()
		return
	}

	sw.Status = "synthesizing"
	save()
	sw.Summary = so.synthesize(ctx, sw, req)
	sw.Status = finalSwarmStatus(sw.Workers)
	save()
}

func (so *SwarmOrchestrator) autoProvisionWorkers(ctx context.Context, sw *SwarmRun, req SwarmRequest, save func()) error {
	desired := req.SwarmSize
	if desired <= 0 {
		desired = so.decideAutoSwarmSize(ctx, sw.Goal, req.ModelID)
	}
	desired = clampInt(desired, 1, 256)

	// 1. Reuse already-running local libvirt VMs if available and no explicit template requested.
	if req.SpawnTemplate == "" {
		if existing := so.runningLocalVMs(ctx, desired); len(existing) >= desired {
			for i, vmName := range existing[:desired] {
				sw.Workers = append(sw.Workers, SwarmWorker{
					ID: fmt.Sprintf("w%d", i+1), VM: vmName, Subtask: sw.Goal, Status: "queued",
				})
			}
			save()
			return nil
		}
	}

	// 2. Use requested or first existing TemplateVM, or auto-build a fast base template.
	tpl := req.SpawnTemplate
	if tpl == "" {
		tpls := libvirt.ListTemplates()
		if len(tpls) > 0 {
			tpl = tpls[0].Name
		}
	}
	if tpl == "" {
		builtTpl, err := so.ensureAutoTemplate(ctx, firstNonEmptyStr(req.AutoBuildPreset, "linux-microvm"), sw)
		if err != nil {
			return err
		}
		tpl = builtTpl
	}
	for i := range desired {
		sw.Workers = append(sw.Workers, SwarmWorker{
			ID: fmt.Sprintf("w%d", i+1), Template: tpl, Disposable: true, Subtask: sw.Goal, Status: "queued",
		})
	}
	save()
	return nil
}

func (so *SwarmOrchestrator) runningLocalVMs(ctx context.Context, limit int) []string {
	var out []string
	for _, v := range so.Fleet.ListVMs(ctx) {
		if v.Provider == "libvirt" && v.State == "running" {
			out = append(out, v.Name)
			if len(out) >= limit {
				break
			}
		}
	}
	return out
}

func (so *SwarmOrchestrator) decideAutoSwarmSize(ctx context.Context, goal, modelID string) int {
	profile, err := so.Store.ResolveModel(modelID)
	if err != nil {
		return 2
	}
	resp, err := so.LLM.Complete(ctx, profile, []LLMMessage{
		{Role: "system", Content: "Decide the optimal number of parallel VMs (integer 1 to 4) for this task. Reply with JSON {\"size\":N} only."},
		{Role: "user", Content: goal},
	}, nil)
	if err != nil {
		return 2
	}
	var parsed struct {
		Size int `json:"size"`
	}
	if json.Unmarshal([]byte(extractJSONObject(resp.Content)), &parsed) == nil && parsed.Size >= 1 && parsed.Size <= 4 {
		return parsed.Size
	}
	return 2
}

func (so *SwarmOrchestrator) ensureAutoTemplate(ctx context.Context, preset string, sw *SwarmRun) (string, error) {
	tplName := "studio-" + preset
	if _, err := libvirt.LoadTemplate(tplName); err == nil {
		return tplName, nil
	}
	so.Hub.Publish(Event{Type: "build.log", VM: tplName, Data: map[string]any{"line": fmt.Sprintf("[swarm %s] Auto-building base template %q from preset %s...", sw.ID, tplName, preset)}})
	_, err := so.Agent.toolVMBuild(ctx, map[string]any{
		"preset":       preset,
		"name":         tplName + "-build",
		"template_out": tplName,
		"start":        false,
		"force":        true,
	})
	if err != nil {
		return "", fmt.Errorf("auto-build template %s: %w", tplName, err)
	}
	return tplName, nil
}

func (so *SwarmOrchestrator) planSubtasks(ctx context.Context, sw *SwarmRun, req SwarmRequest) {
	profile, err := so.Store.ResolveModel(req.ModelID)
	if err != nil {
		return
	}
	prompt := fmt.Sprintf(
		"Break this goal into %d independent, concrete subtasks (one per VM worker). "+
			"Return ONLY a JSON object {\"plan\":\"brief overview\",\"subtasks\":[\"task 1\", ...]}.\n\nGoal: %s",
		len(sw.Workers), sw.Goal,
	)
	resp, err := so.LLM.Complete(ctx, profile, []LLMMessage{
		{Role: "system", Content: "You are a multi-VM AI swarm coordinator. Output valid JSON only."},
		{Role: "user", Content: prompt},
	}, nil)
	if err != nil {
		return
	}
	var parsed struct {
		Plan     string   `json:"plan"`
		Subtasks []string `json:"subtasks"`
	}
	if err := json.Unmarshal([]byte(extractJSONObject(resp.Content)), &parsed); err != nil {
		return
	}
	sw.Plan = parsed.Plan
	for i := range sw.Workers {
		if i < len(parsed.Subtasks) && strings.TrimSpace(parsed.Subtasks[i]) != "" {
			sw.Workers[i].Subtask = strings.TrimSpace(parsed.Subtasks[i])
		}
	}
}

func (so *SwarmOrchestrator) prepareDisposables(ctx context.Context, sw *SwarmRun, mu *sync.Mutex, save func()) []*libvirt.DisposableHandle {
	var handles []*libvirt.DisposableHandle
	var wg sync.WaitGroup
	var hmu sync.Mutex

	for idx := range sw.Workers {
		if !sw.Workers[idx].Disposable {
			continue
		}
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			mu.Lock()
			sw.Workers[i].Status = "spawning"
			tpl := sw.Workers[i].Template
			mu.Unlock()
			save()
			h, err := libvirt.CreateDisposable(ctx, so.Fleet.Virsh, tpl, libvirt.DisposableOptions{
				NoShare: true,
				Start:   true,
				Timeout: 180 * time.Second,
			})
			if err != nil {
				mu.Lock()
				sw.Workers[i].Status = "failed"
				sw.Workers[i].LastError = err.Error()
				mu.Unlock()
				save()
				return
			}
			if h.Client != nil {
				h.Client.Close()
			}
			_ = libvirt.SaveVM(h.Meta)
			mu.Lock()
			sw.Workers[i].VM = h.Name
			mu.Unlock()
			hmu.Lock()
			handles = append(handles, h)
			hmu.Unlock()
			so.Hub.Publish(Event{Type: "fleet.update", VM: h.Name})
			save()
		}(idx)
	}
	wg.Wait()
	return handles
}

func (so *SwarmOrchestrator) cleanupDisposables(handles []*libvirt.DisposableHandle, autoCleanup bool) {
	if !autoCleanup {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	for _, h := range handles {
		libvirt.CleanupDisposable(ctx, so.Fleet.Virsh, h, true)
		so.Hub.Publish(Event{Type: "fleet.update", VM: h.Name})
	}
}

func (so *SwarmOrchestrator) runParallel(ctx context.Context, sw *SwarmRun, req SwarmRequest, mu *sync.Mutex, save func()) {
	var wg sync.WaitGroup
	for idx := range sw.Workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			so.runSingleWorker(ctx, sw, i, req, "", mu, save)
		}(idx)
	}
	wg.Wait()
}

func (so *SwarmOrchestrator) runPipeline(ctx context.Context, sw *SwarmRun, req SwarmRequest, mu *sync.Mutex, save func()) {
	prevOutput := ""
	for i := range sw.Workers {
		if ctx.Err() != nil {
			return
		}
		so.runSingleWorker(ctx, sw, i, req, prevOutput, mu, save)
		mu.Lock()
		prevOutput = sw.Workers[i].Output
		mu.Unlock()
	}
}

func (so *SwarmOrchestrator) runSingleWorker(
	ctx context.Context,
	sw *SwarmRun,
	i int,
	req SwarmRequest,
	priorContext string,
	mu *sync.Mutex,
	save func(),
) {
	mu.Lock()
	w := sw.Workers[i]
	if w.Status == "failed" || w.VM == "" {
		mu.Unlock()
		return
	}
	sw.Workers[i].Status = "running"
	sw.Workers[i].StartedAt = time.Now().UnixMilli()
	mu.Unlock()
	save()

	prompt := w.Subtask
	if priorContext != "" {
		prompt = fmt.Sprintf("Previous pipeline stage output:\n%s\n\nYour task on VM %q:\n%s", priorContext, w.VM, w.Subtask)
	}
	sess, _ := so.Store.CreateSession(fmt.Sprintf("[%s/%s] %s", sw.ID, w.ID, w.VM), sw.Mode, []string{w.VM}, sw.ModelID)
	mu.Lock()
	sw.Workers[i].SessionID = sess.ID
	mu.Unlock()
	save()

	out, calls, err := so.Agent.RunSync(ctx, PromptRequest{
		SessionID:     sess.ID,
		Prompt:        prompt,
		Mode:          sw.Mode,
		Targets:       []string{w.VM},
		ModelID:       sw.ModelID,
		AttachScreens: req.AttachScreens,
		MaxSteps:      req.MaxSteps,
	})
	mu.Lock()
	sw.Workers[i].CompletedAt = time.Now().UnixMilli()
	sw.Workers[i].Steps = len(calls)
	sw.Workers[i].ToolCalls = calls
	sw.Workers[i].Output = out
	if err != nil {
		if ctx.Err() != nil {
			sw.Workers[i].Status = "cancelled"
		} else {
			sw.Workers[i].Status = "failed"
			sw.Workers[i].LastError = err.Error()
			_, _ = so.Store.AppendMessage(Message{
				SessionID: sess.ID,
				Role:      "system",
				Content:   "Worker failed: " + err.Error(),
			})
		}
	} else {
		sw.Workers[i].Status = "completed"
	}
	mu.Unlock()
	save()
}

func (so *SwarmOrchestrator) synthesize(ctx context.Context, sw SwarmRun, req SwarmRequest) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Swarm Goal: %s\nStrategy: %s\n\nWorker Results:\n", sw.Goal, sw.Strategy)
	for _, w := range sw.Workers {
		fmt.Fprintf(&b, "\n### Worker %s (VM: %s, Status: %s)\nSubtask: %s\nOutput:\n%s\n", w.ID, w.VM, w.Status, w.Subtask, firstNonEmptyStr(w.Output, w.LastError))
	}
	profile, err := so.Store.ResolveModel(req.ModelID)
	if err != nil {
		return b.String()
	}
	resp, err := so.LLM.Complete(ctx, profile, []LLMMessage{
		{Role: "system", Content: "Synthesize the multi-VM AI agent swarm outputs into a concise, actionable Markdown summary with per-VM findings."},
		{Role: "user", Content: b.String()},
	}, nil)
	if err != nil || strings.TrimSpace(resp.Content) == "" {
		return b.String()
	}
	return resp.Content
}

func finalSwarmStatus(workers []SwarmWorker) string {
	anyOK, anyFail := false, false
	for _, w := range workers {
		switch w.Status {
		case "completed":
			anyOK = true
		case "failed":
			anyFail = true
		}
	}
	if anyFail && !anyOK {
		return "failed"
	}
	return "completed"
}

func extractJSONObject(s string) string {
	start := strings.Index(s, "{")
	end := strings.LastIndex(s, "}")
	if start >= 0 && end > start {
		return s[start : end+1]
	}
	return s
}
