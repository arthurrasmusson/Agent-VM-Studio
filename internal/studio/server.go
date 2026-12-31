// SPDX-License-Identifier: Apache-2.0

package studio

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/NVIDIA/NOCA/internal/libvirt"
	"github.com/gorilla/websocket"
)

//go:embed web/*
var webAssets embed.FS

// Studio ties together all backend subsystems for NOCA Studio.
type Studio struct {
	Store   *Store
	Virsh   *libvirt.Virsh
	Viewers *ViewerManager
	Fleet   *Fleet
	Screens *ScreenCapturer
	Input   *InputController
	LLM     *LLMClient
	Hub     *EventHub
	Agent              *AgentEngine
	Swarm              *SwarmOrchestrator
	BootstrapSessionID string

	mu         sync.Mutex
	server     *http.Server
	addr       string
	upgrader   websocket.Upgrader
	background context.Context
	bgCancel   context.CancelFunc
}

// Options configures NewStudio.
type Options struct {
	DBPath string
	Virsh  *libvirt.Virsh
	LLM    *LLMClient
}

// NewStudio initializes the complete NOCA Studio backend.
func NewStudio(opts Options) (*Studio, error) {
	store, err := OpenStore(opts.DBPath)
	if err != nil {
		return nil, err
	}
	v := opts.Virsh
	if v == nil {
		v = libvirt.NewVirsh()
	}
	llm := opts.LLM
	if llm == nil {
		llm = NewLLMClient()
	}
	hub := NewEventHub()
	viewers := NewViewerManager(v)
	fleet := NewFleet(v, viewers)
	screens := NewScreenCapturer(v)
	input := NewInputController(v)
	agent := NewAgentEngine(store, fleet, screens, input, llm, hub)
	swarm := NewSwarmOrchestrator(store, fleet, agent, llm, hub)
	agent.Swarm = swarm
	bgCtx, bgCancel := context.WithCancel(context.Background())

	return &Studio{
		Store:   store,
		Virsh:   v,
		Viewers: viewers,
		Fleet:   fleet,
		Screens: screens,
		Input:   input,
		LLM:     llm,
		Hub:     hub,
		Agent:   agent,
		Swarm:   swarm,
		upgrader: websocket.Upgrader{
			CheckOrigin: func(r *http.Request) bool { return isLoopbackOrigin(r.Header.Get("Origin")) },
		},
		background: bgCtx,
		bgCancel:   bgCancel,
	}, nil
}

// Close shuts down active viewers, swarms, background tasks, HTTP server, and SQLite store.
func (st *Studio) Close() error {
	st.bgCancel()
	if st.Swarm != nil {
		st.Swarm.CancelAll()
	}
	st.Viewers.StopAll()
	st.mu.Lock()
	srv := st.server
	st.mu.Unlock()
	if srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = srv.Shutdown(ctx)
		cancel()
	}
	return st.Store.Close()
}

// Handler builds the complete HTTP/WebSocket router.
func (st *Studio) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/health", st.handleHealth)
	mux.HandleFunc("GET /ws", st.handleWS)

	st.registerVMRoutes(mux)
	st.registerAIRoutes(mux)

	sub, err := fs.Sub(webAssets, "web")
	if err == nil {
		mux.Handle("GET /", http.FileServer(http.FS(sub)))
	}
	return mux
}

// ListenAndStart binds addr (e.g. "127.0.0.1:0" or "127.0.0.1:7740") and starts serving in background.
func (st *Studio) ListenAndStart(addr string) (string, error) {
	if strings.TrimSpace(addr) == "" {
		addr = "127.0.0.1:0"
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return "", fmt.Errorf("listen %s: %w", addr, err)
	}
	srv := &http.Server{
		Handler:           st.Handler(),
		ReadHeaderTimeout: 15 * time.Second,
	}
	st.mu.Lock()
	st.server = srv
	st.addr = ln.Addr().String()
	st.mu.Unlock()

	go func() {
		_ = srv.Serve(ln)
	}()
	return "http://" + ln.Addr().String(), nil
}

func (st *Studio) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSONResp(w, http.StatusOK, map[string]any{"ok": true, "app": "noca-studio"})
}

func (st *Studio) handleWS(w http.ResponseWriter, r *http.Request) {
	conn, err := st.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()

	ch, unsub := st.Hub.Subscribe()
	defer unsub()

	done := drainWSReads(conn)
	st.pumpWSEvents(conn, ch, done)
}

func drainWSReads(conn *websocket.Conn) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}()
	return done
}

func (st *Studio) pumpWSEvents(conn *websocket.Conn, ch <-chan Event, done <-chan struct{}) {
	ticker := time.NewTicker(25 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-st.background.Done():
			return
		case ev, ok := <-ch:
			if !ok || writeWSJSON(conn, ev) != nil {
				return
			}
		case <-ticker.C:
			if writeWSPing(conn) != nil {
				return
			}
		}
	}
}

func writeWSJSON(conn *websocket.Conn, ev Event) error {
	_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	return conn.WriteJSON(ev)
}

func writeWSPing(conn *websocket.Conn) error {
	_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	return conn.WriteMessage(websocket.PingMessage, nil)
}

func isLoopbackOrigin(origin string) bool {
	if origin == "" || origin == "null" {
		return true
	}
	return strings.HasPrefix(origin, "http://127.0.0.1") ||
		strings.HasPrefix(origin, "http://localhost") ||
		strings.HasPrefix(origin, "http://[::1]")
}

func writeJSONResp(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeErrResp(w http.ResponseWriter, status int, err error) {
	writeJSONResp(w, status, map[string]any{"error": err.Error()})
}

func decodeBody(r *http.Request, dst any) error {
	defer func() { _ = r.Body.Close() }()
	dec := json.NewDecoder(r.Body)
	return dec.Decode(dst)
}
