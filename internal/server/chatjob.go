package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/yniverz/flowbench/internal/ollama"
	"github.com/yniverz/flowbench/internal/store"
)

// An answer is written by a background job, not by the HTTP request that asked for it: leaving the page, a dropped
// connection or a proxy timeout don't stop it. Any number of browser tabs can follow it (snapshot + deltas); only
// an explicit stop or the time limit ends it early. The finished answer is saved to the chat.

const chatJobLimit = 20 * time.Minute

// chatJobs holds the running jobs by "<user>/<chat>" – at most one per chat.
var chatJobs sync.Map

type jobEvent struct {
	Type    string             `json:"type"` // thinking | content | done | error
	Text    string             `json:"text,omitempty"`
	Error   string             `json:"error,omitempty"`
	Message *store.ChatMessage `json:"message,omitempty"`
}

type chatJob struct {
	model    string
	started  time.Time
	cancel   context.CancelFunc
	generate bool        // run the values block when the answer is done
	images   []convImage // the image numbering the model saw (for "_images")

	mu       sync.Mutex
	thinking strings.Builder
	content  strings.Builder
	firstAt  time.Time // first token (thinking or content) – before that the model may still be loading
	contAt   time.Time // first content token – thinking ends here
	stopped  bool
	revising string    // why the answer is being written again (shown while it is)
	pieces   int       // streamed pieces so far, all attempts (Ollama streams about one token per piece)
	final    *jobEvent // set when finished
	subs     map[chan jobEvent]struct{}
}

func chatKey(uid, id string) string { return uid + "/" + id }

func chatBusy(uid, id string) bool {
	_, ok := chatJobs.Load(chatKey(uid, id))
	return ok
}

func (j *chatJob) publish(ev jobEvent) {
	j.mu.Lock()
	defer j.mu.Unlock()
	now := time.Now()
	switch ev.Type {
	case "thinking":
		j.pieces++
		j.thinking.WriteString(ev.Text)
	case "content":
		j.pieces++
		j.content.WriteString(ev.Text)
		if j.contAt.IsZero() {
			j.contAt = now
		}
	case "reset": // the answer is written again (corrected) – start over
		j.thinking.Reset()
		j.content.Reset()
		j.firstAt, j.contAt = time.Time{}, time.Time{}
		j.revising = ev.Text
	default:
		j.final = &ev
	}
	if j.firstAt.IsZero() && (ev.Type == "thinking" || ev.Type == "content") {
		j.firstAt = now
	}
	for ch := range j.subs {
		sent := false
		select {
		case ch <- ev:
			sent = true
		default: // a reader that can't keep up is dropped; its browser re-attaches and gets a fresh snapshot
		}
		if !sent || j.final != nil {
			close(ch)
			delete(j.subs, ch)
		}
	}
}

// snapshot returns the answer so far and, unless the job is finished, a channel with what follows.
func (j *chatJob) subscribe() (map[string]any, chan jobEvent) {
	j.mu.Lock()
	defer j.mu.Unlock()
	snap := map[string]any{"type": "snapshot", "model": j.model, "started": j.started,
		"thinking": j.thinking.String(), "content": j.content.String()}
	if !j.firstAt.IsZero() {
		snap["first_at"] = j.firstAt
	}
	if !j.contAt.IsZero() {
		snap["content_at"] = j.contAt
	}
	if j.revising != "" {
		snap["revising"] = j.revising
	}
	snap["pieces"] = j.pieces
	if j.final != nil {
		return snap, nil
	}
	ch := make(chan jobEvent, 512)
	if j.subs == nil {
		j.subs = map[chan jobEvent]struct{}{}
	}
	j.subs[ch] = struct{}{}
	return snap, ch
}

func (j *chatJob) unsubscribe(ch chan jobEvent) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if _, ok := j.subs[ch]; ok {
		delete(j.subs, ch)
		close(ch)
	}
}

func (j *chatJob) stop() {
	j.mu.Lock()
	j.stopped = true
	j.mu.Unlock()
	j.cancel()
}

// newChatJob makes a job with its own context (not the request's), limited to chatJobLimit.
func newChatJob(model string) (*chatJob, context.Context) {
	ctx, cancel := context.WithTimeout(context.Background(), chatJobLimit)
	return &chatJob{model: model, started: time.Now().UTC(), cancel: cancel}, ctx
}

// runChatJob runs the request against Ollama and saves the answer to the chat when done.
// The caller has reserved key in chatJobs with this job.
func (s *Server) runChatJob(ctx context.Context, key string, j *chatJob, data *store.UserData, ch *store.Chat, req ollama.ChatRequest) {
	defer j.cancel()
	var err error
	var tokens, contextUsed int
	for attempt := 0; ; attempt++ {
		var use ollama.Usage
		j.mu.Lock()
		piecesBefore := j.pieces
		j.mu.Unlock()
		use, err = s.cfg.Ollama.Chat(ctx, req, func(c ollama.Chunk) error {
			if c.Thinking != "" {
				j.publish(jobEvent{Type: "thinking", Text: c.Thinking})
			}
			if c.Content != "" {
				j.publish(jobEvent{Type: "content", Text: c.Content})
			}
			return nil
		})
		if use.Prompt+use.Output > 0 {
			tokens += use.Prompt + use.Output
			contextUsed = use.Prompt + use.Output
		} else { // stopped or failed: no report from Ollama – keep what was counted while it streamed
			j.mu.Lock()
			tokens += j.pieces - piecesBefore
			j.mu.Unlock()
		}
		if err != nil || attempt >= 2 {
			break
		}
		j.mu.Lock()
		answer, stopped := j.content.String(), j.stopped
		j.mu.Unlock()
		problem := s.checkBlock(ctx, ch, answer, j.images)
		if problem == "" || stopped {
			break
		}
		// tell the model what doesn't fit and let it write the answer again; the user sees only the corrected one
		req.Messages = append(req.Messages,
			ollama.Message{Role: "assistant", Content: answer},
			ollama.Message{Role: "user", Content: "[flowbench check – not from the user] Your values can't be run: " + problem +
				" Decide again what the user wants and write your whole answer again with fitting \"_workflow\" and \"_images\". The user doesn't see this note and your first answer – don't mention either, write as if answering for the first time."})
		j.publish(jobEvent{Type: "reset", Text: problem})
	}
	j.mu.Lock()
	msg := store.ChatMessage{Role: "assistant", Content: strings.TrimSpace(j.content.String()), Thinking: strings.TrimSpace(j.thinking.String()),
		Model: j.model, At: time.Now().UTC(), Tokens: tokens, Context: contextUsed}
	stopped := j.stopped
	j.mu.Unlock()
	switch {
	case stopped:
		msg.Error = "stopped"
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		msg.Error = "took longer than " + chatJobLimit.String() + " – stopped"
	case err != nil:
		msg.Error = err.Error()
	}
	asking := msg.Error == "" && j.generate && asksQuestions(msg.Content) && valuesBlock(msg.Content) != nil
	if asking {
		msg.RunSkipped = "not generated yet – the assistant is still asking questions; answer them, or press Generate to use these values now"
	}
	if msg.Error == "" && j.generate && !asking {
		// the answer is complete: start the generation from its values (if it has a block)
		rctx, rcancel := context.WithTimeout(context.Background(), 2*time.Minute)
		withAnswer := *ch
		withAnswer.Messages = append(append([]store.ChatMessage{}, ch.Messages...), msg)
		runs, rerr := s.startChatRun(rctx, data, &withAnswer, msg.Content, j.images)
		rcancel()
		for _, run := range runs {
			msg.Runs = append(msg.Runs, run.ID)
		}
		if rerr != nil {
			msg.RunError = rerr.Error()
		}
	}
	if msg.Content != "" || msg.Thinking != "" || msg.Error != "" {
		// re-read the chat (title edits); a deleted chat stays deleted
		if cur, gerr := data.Chats.Get(ch.ID); gerr == nil {
			cur.Messages = append(ch.Messages, msg)
			cur.Model, cur.Workflow, cur.Updated = ch.Model, ch.Workflow, msg.At
			if cur.Title == "" {
				cur.Title = ch.Title
			}
			_ = data.Chats.Save(cur)
		}
	}
	// saved before the job disappears, so a reader that sees "done" (or no job) finds the answer in the chat
	chatJobs.Delete(key)
	if msg.Error != "" {
		j.publish(jobEvent{Type: "error", Error: msg.Error, Message: &msg})
	} else {
		j.publish(jobEvent{Type: "done", Message: &msg})
	}
}

// followJob streams a job to the browser as NDJSON: a snapshot, then deltas, then done/error. Pings keep proxies
// from closing a quiet connection (e.g. while a large model loads). Leaving only ends this stream, not the job.
func followJob(w http.ResponseWriter, r *http.Request, j *chatJob) {
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	fl, _ := w.(http.Flusher)
	enc := json.NewEncoder(w)
	emit := func(v any) bool {
		if err := enc.Encode(v); err != nil {
			return false
		}
		if fl != nil {
			fl.Flush()
		}
		return true
	}
	snap, ch := j.subscribe()
	if !emit(snap) {
		if ch != nil {
			j.unsubscribe(ch)
		}
		return
	}
	if ch == nil { // already finished
		j.mu.Lock()
		final := j.final
		j.mu.Unlock()
		if final != nil {
			emit(final)
		}
		return
	}
	defer j.unsubscribe(ch)
	ping := time.NewTicker(10 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ping.C:
			if !emit(map[string]string{"type": "ping"}) {
				return
			}
		case ev, ok := <-ch:
			if !ok {
				return // dropped as too slow, or finished: the browser re-checks the chat
			}
			if !emit(ev) {
				return
			}
			if ev.Type == "done" || ev.Type == "error" {
				return
			}
		}
	}
}

// chatLive follows the answer being written for a chat; 204 when none is.
func (s *Server) chatLive(w http.ResponseWriter, r *http.Request) {
	v, ok := chatJobs.Load(chatKey(ud(r).ID, r.PathValue("id")))
	if !ok {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	followJob(w, r, v.(*chatJob))
}

// chatStop stops the answer being written (what was written so far is kept).
func (s *Server) chatStop(w http.ResponseWriter, r *http.Request) {
	if v, ok := chatJobs.Load(chatKey(ud(r).ID, r.PathValue("id"))); ok {
		v.(*chatJob).stop()
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
