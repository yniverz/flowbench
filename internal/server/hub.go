package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"
)

// hub fans server-sent events out to open browser tabs. Run events only go to the run's owner.
type hub struct {
	mu      sync.Mutex
	clients map[chan []byte]string // channel -> user id
}

func newHub() *hub { return &hub{clients: map[chan []byte]string{}} }

func encodeEvent(typ string, data any) []byte {
	b, err := json.Marshal(data)
	if err != nil {
		return nil
	}
	return []byte(fmt.Sprintf("event: %s\ndata: %s\n\n", typ, b))
}

// broadcast sends to every client (only for data that is not private, like the queue length).
func (h *hub) broadcast(typ string, data any) { h.send("", typ, data) }

// send delivers to the tabs of one user ("" = everyone).
func (h *hub) send(userID, typ string, data any) {
	msg := encodeEvent(typ, data)
	if msg == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for c, uid := range h.clients {
		if userID != "" && uid != userID {
			continue
		}
		select {
		case c <- msg:
		default: // slow client; it refetches on reconnect
		}
	}
}

func (h *hub) serve(w http.ResponseWriter, r *http.Request, userID string) {
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	c := make(chan []byte, 64)
	h.mu.Lock()
	h.clients[c] = userID
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.clients, c)
		h.mu.Unlock()
	}()
	_, _ = w.Write([]byte("retry: 3000\n: hello\n\n"))
	fl.Flush()
	ping := time.NewTicker(20 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case msg := <-c:
			if _, err := w.Write(msg); err != nil {
				return
			}
			fl.Flush()
		case <-ping.C:
			if _, err := w.Write([]byte(": ping\n\n")); err != nil {
				return
			}
			fl.Flush()
		}
	}
}
