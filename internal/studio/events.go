// SPDX-License-Identifier: Apache-2.0

package studio

import (
	"sync"
	"time"
)

// Event is one real-time notification pushed to Studio WebSocket clients.
type Event struct {
	Type      string `json:"type"`
	SessionID string `json:"session_id,omitempty"`
	SwarmID   string `json:"swarm_id,omitempty"`
	VM        string `json:"vm,omitempty"`
	Timestamp int64  `json:"ts"`
	Data      any    `json:"data,omitempty"`
}

// OverlayHint renders a transient HUD marker (click reticle, typing, exec) on a VM display tile.
type OverlayHint struct {
	VM        string `json:"vm"`
	Kind      string `json:"kind"` // click | double_click | drag | scroll | type | key | exec | thinking
	X         int    `json:"x,omitempty"`
	Y         int    `json:"y,omitempty"`
	X2        int    `json:"x2,omitempty"`
	Y2        int    `json:"y2,omitempty"`
	Width     int    `json:"width,omitempty"`
	Height    int    `json:"height,omitempty"`
	Label     string `json:"label"`
	AgentID   string `json:"agent_id,omitempty"`
	Timestamp int64  `json:"ts"`
}

// EventHub fans out live Studio events to subscribed WebSocket / test listeners.
type EventHub struct {
	mu   sync.RWMutex
	subs map[chan Event]struct{}
}

// NewEventHub constructs an empty EventHub.
func NewEventHub() *EventHub {
	return &EventHub{subs: map[chan Event]struct{}{}}
}

// Subscribe returns a buffered channel and an unsubscribe callback.
func (h *EventHub) Subscribe() (<-chan Event, func()) {
	ch := make(chan Event, 128)
	h.mu.Lock()
	h.subs[ch] = struct{}{}
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		if _, ok := h.subs[ch]; ok {
			delete(h.subs, ch)
			close(ch)
		}
		h.mu.Unlock()
	}
}

// Publish broadcasts an event without blocking slow consumers.
func (h *EventHub) Publish(ev Event) {
	if h == nil {
		return
	}
	if ev.Timestamp == 0 {
		ev.Timestamp = time.Now().UnixMilli()
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	for ch := range h.subs {
		select {
		case ch <- ev:
		default:
		}
	}
}

// PublishOverlay broadcasts a transient visual action indicator for a VM viewport.
func (h *EventHub) PublishOverlay(ov OverlayHint) {
	if ov.Timestamp == 0 {
		ov.Timestamp = time.Now().UnixMilli()
	}
	h.Publish(Event{
		Type: "agent.overlay",
		VM:   ov.VM,
		Data: ov,
	})
}
