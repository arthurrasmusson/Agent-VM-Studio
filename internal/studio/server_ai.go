// SPDX-License-Identifier: Apache-2.0

package studio

import (
	"context"
	"fmt"
	"net/http"
	"time"
)

func (st *Studio) registerAIRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/sessions", st.handleListSessions)
	mux.HandleFunc("POST /api/sessions", st.handleCreateSession)
	mux.HandleFunc("GET /api/sessions/{id}", st.handleGetSession)
	mux.HandleFunc("DELETE /api/sessions/{id}", st.handleDeleteSession)
	mux.HandleFunc("POST /api/sessions/{id}/prompt", st.handlePromptSession)
	mux.HandleFunc("POST /api/sessions/{id}/pause", st.handlePauseSession)
	mux.HandleFunc("POST /api/sessions/{id}/inject", st.handleInjectSession)
	mux.HandleFunc("POST /api/sessions/{id}/cancel", st.handleCancelSession)
	mux.HandleFunc("POST /api/approvals/{id}", st.handleApprovalDecision)
	mux.HandleFunc("GET /api/swarms", st.handleListSwarms)
	mux.HandleFunc("POST /api/swarms", st.handleLaunchSwarm)
	mux.HandleFunc("GET /api/swarms/{id}", st.handleGetSwarm)
	mux.HandleFunc("POST /api/swarms/{id}/cancel", st.handleCancelSwarm)
	mux.HandleFunc("GET /api/models", st.handleListModels)
	mux.HandleFunc("POST /api/models", st.handleSaveModel)
	mux.HandleFunc("POST /api/models/test", st.handleTestModel)
	mux.HandleFunc("DELETE /api/models/{id}", st.handleDeleteModel)
}

func (st *Studio) handleListSessions(w http.ResponseWriter, _ *http.Request) {
	items, err := st.Store.ListSessions(100)
	if err != nil {
		writeErrResp(w, http.StatusInternalServerError, err)
		return
	}
	writeJSONResp(w, http.StatusOK, map[string]any{"sessions": items})
}

func (st *Studio) handleCreateSession(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Title   string   `json:"title"`
		Mode    string   `json:"mode"`
		Targets []string `json:"targets"`
		ModelID string   `json:"model_id"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeErrResp(w, http.StatusBadRequest, err)
		return
	}
	sess, err := st.Store.CreateSession(body.Title, body.Mode, body.Targets, body.ModelID)
	if err != nil {
		writeErrResp(w, http.StatusInternalServerError, err)
		return
	}
	st.Hub.Publish(Event{Type: "session.update", SessionID: sess.ID, Data: sess})
	writeJSONResp(w, http.StatusOK, sess)
}

func (st *Studio) handleGetSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	sess, err := st.Store.GetSession(id)
	if err != nil {
		writeErrResp(w, http.StatusNotFound, err)
		return
	}
	msgs, err := st.Store.ListMessages(id)
	if err != nil {
		writeErrResp(w, http.StatusInternalServerError, err)
		return
	}
	writeJSONResp(w, http.StatusOK, map[string]any{
		"session":  sess,
		"messages": msgs,
		"active":   st.Agent.ActiveStatus(id),
	})
}

func (st *Studio) handleDeleteSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	st.Agent.Cancel(id)
	if err := st.Store.DeleteSession(id); err != nil {
		writeErrResp(w, http.StatusInternalServerError, err)
		return
	}
	writeJSONResp(w, http.StatusOK, map[string]any{"ok": true})
}

func (st *Studio) handlePromptSession(w http.ResponseWriter, r *http.Request) {
	var req PromptRequest
	if err := decodeBody(r, &req); err != nil {
		writeErrResp(w, http.StatusBadRequest, err)
		return
	}
	if id := r.PathValue("id"); id != "" && id != "new" {
		req.SessionID = id
	}
	if req.Prompt == "" {
		writeErrResp(w, http.StatusBadRequest, fmt.Errorf("prompt is required"))
		return
	}
	sess, msg, err := st.Agent.StartPrompt(st.background, req)
	if err != nil {
		writeErrResp(w, http.StatusBadRequest, err)
		return
	}
	writeJSONResp(w, http.StatusAccepted, map[string]any{"session": sess, "message": msg})
}

func (st *Studio) handlePauseSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		Paused bool `json:"paused"`
	}
	_ = decodeBody(r, &body)
	writeJSONResp(w, http.StatusOK, map[string]any{"ok": st.Agent.Pause(id, body.Paused)})
}

func (st *Studio) handleInjectSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		Text string `json:"text"`
	}
	if err := decodeBody(r, &body); err != nil || body.Text == "" {
		writeErrResp(w, http.StatusBadRequest, fmt.Errorf("text is required"))
		return
	}
	writeJSONResp(w, http.StatusOK, map[string]any{"ok": st.Agent.Inject(id, body.Text)})
}

func (st *Studio) handleCancelSession(w http.ResponseWriter, r *http.Request) {
	writeJSONResp(w, http.StatusOK, map[string]any{"ok": st.Agent.Cancel(r.PathValue("id"))})
}

func (st *Studio) handleApprovalDecision(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Approve bool `json:"approve"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeErrResp(w, http.StatusBadRequest, err)
		return
	}
	writeJSONResp(w, http.StatusOK, map[string]any{"ok": st.Agent.DecideApproval(r.PathValue("id"), body.Approve)})
}

func (st *Studio) handleListSwarms(w http.ResponseWriter, _ *http.Request) {
	items, err := st.Store.ListSwarms(50)
	if err != nil {
		writeErrResp(w, http.StatusInternalServerError, err)
		return
	}
	writeJSONResp(w, http.StatusOK, map[string]any{"swarms": items})
}

func (st *Studio) handleLaunchSwarm(w http.ResponseWriter, r *http.Request) {
	var req SwarmRequest
	if err := decodeBody(r, &req); err != nil {
		writeErrResp(w, http.StatusBadRequest, err)
		return
	}
	sw, err := st.Swarm.Launch(st.background, req)
	if err != nil {
		writeErrResp(w, http.StatusBadRequest, err)
		return
	}
	writeJSONResp(w, http.StatusAccepted, sw)
}

func (st *Studio) handleGetSwarm(w http.ResponseWriter, r *http.Request) {
	sw, err := st.Store.GetSwarm(r.PathValue("id"))
	if err != nil {
		writeErrResp(w, http.StatusNotFound, err)
		return
	}
	writeJSONResp(w, http.StatusOK, sw)
}

func (st *Studio) handleCancelSwarm(w http.ResponseWriter, r *http.Request) {
	writeJSONResp(w, http.StatusOK, map[string]any{"ok": st.Swarm.Cancel(r.PathValue("id"))})
}

func (st *Studio) handleListModels(w http.ResponseWriter, _ *http.Request) {
	models, err := st.Store.ListModels()
	if err != nil {
		writeErrResp(w, http.StatusInternalServerError, err)
		return
	}
	redacted := make([]ModelProfile, 0, len(models))
	for _, m := range models {
		if m.APIKey != "" {
			m.APIKey = "••••••••"
		}
		redacted = append(redacted, m)
	}
	writeJSONResp(w, http.StatusOK, map[string]any{"models": redacted})
}

func (st *Studio) handleSaveModel(w http.ResponseWriter, r *http.Request) {
	var m ModelProfile
	if err := decodeBody(r, &m); err != nil {
		writeErrResp(w, http.StatusBadRequest, err)
		return
	}
	if m.Name == "" || m.Model == "" || m.BaseURL == "" {
		writeErrResp(w, http.StatusBadRequest, fmt.Errorf("name, base_url, and model are required"))
		return
	}
	if m.ProviderType == "" {
		m.ProviderType = "openai"
	}
	if m.Source == "" {
		m.Source = "custom"
	}
	if m.APIKey == "••••••••" && m.ID != "" {
		if existing, err := st.Store.ResolveModel(m.ID); err == nil && existing.ID == m.ID {
			m.APIKey = existing.APIKey
		}
	}
	if err := st.Store.SaveModel(m); err != nil {
		writeErrResp(w, http.StatusInternalServerError, err)
		return
	}
	writeJSONResp(w, http.StatusOK, map[string]any{"ok": true})
}

func (st *Studio) handleTestModel(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ModelID string `json:"model_id"`
	}
	_ = decodeBody(r, &body)
	profile, err := st.Store.ResolveModel(body.ModelID)
	if err != nil {
		writeErrResp(w, http.StatusBadRequest, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	start := time.Now()
	resp, err := st.LLM.Complete(ctx, profile, []LLMMessage{
		{Role: "user", Content: "Reply with OK."},
	}, nil)
	if err != nil {
		writeJSONResp(w, http.StatusOK, map[string]any{
			"ok":         false,
			"model_id":   profile.ID,
			"latency_ms": time.Since(start).Milliseconds(),
			"error":      err.Error(),
		})
		return
	}
	writeJSONResp(w, http.StatusOK, map[string]any{
		"ok":         true,
		"model_id":   profile.ID,
		"model":      firstNonEmptyStr(resp.Model, profile.Model),
		"latency_ms": time.Since(start).Milliseconds(),
		"reply":      truncateStr(firstNonEmptyStr(resp.Content, resp.Thinking), 120),
	})
}

func (st *Studio) handleDeleteModel(w http.ResponseWriter, r *http.Request) {
	if err := st.Store.DeleteModel(r.PathValue("id")); err != nil {
		writeErrResp(w, http.StatusInternalServerError, err)
		return
	}
	writeJSONResp(w, http.StatusOK, map[string]any{"ok": true})
}
