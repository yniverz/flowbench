package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/yniverz/flowbench/internal/comfy"
	"github.com/yniverz/flowbench/internal/store"
	"github.com/yniverz/flowbench/internal/workflow"
)

// runner submits prompts and follows them through ComfyUI's websocket events.
type runner struct {
	c   *comfy.Client
	st  *store.Store
	hub *hub

	mu         sync.Mutex // held while submitting, so events never arrive for unknown prompts
	total      map[string]int
	done       map[string]map[string]bool
	finalizing map[string]bool
	queueLeft  int
}

func newRunner(c *comfy.Client, st *store.Store, h *hub) *runner {
	return &runner{c: c, st: st, hub: h, total: map[string]int{}, done: map[string]map[string]bool{}, finalizing: map[string]bool{}}
}

func (r *runner) start(ctx context.Context) {
	go r.c.Listen(ctx, r.onEvent, func() { r.reconcile(ctx) })
	go func() {
		t := time.NewTicker(5 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				r.reconcile(ctx)
			}
		}
	}()
}

type submitRequest struct {
	Workflow string            `json:"workflow"`
	Values   map[string]any    `json:"values"`
	Random   []string          `json:"random"`
	Images   map[string]string `json:"images"` // input name -> library id
	Count    int               `json:"count"`
}

func (r *runner) submit(ctx context.Context, wf *workflow.Workflow, req submitRequest, info map[string]*comfy.NodeInfo) ([]store.Run, error) {
	if req.Count < 1 {
		req.Count = 1
	}
	if req.Count > 50 {
		return nil, fmt.Errorf("at most 50 runs at once")
	}
	refs := map[string]string{}
	libIDs := map[string]string{}
	for name, id := range req.Images {
		if id == "" {
			continue
		}
		in := wf.Input(name)
		if in == nil || in.Kind != "image" {
			return nil, fmt.Errorf("%q is not an image input of this workflow", name)
		}
		im, err := r.st.Library.Get(id)
		if err != nil {
			return nil, fmt.Errorf("image for %q is no longer in the library", name)
		}
		path := r.st.Library.Path(im)
		ref, err := r.c.UploadImage(ctx, im.ID+"."+im.Ext, func() (io.ReadCloser, error) { return os.Open(path) })
		if err != nil {
			return nil, fmt.Errorf("upload %s to ComfyUI: %w", im.Name, err)
		}
		refs[name] = ref
		libIDs[name] = id
	}
	random := map[string]bool{}
	for _, n := range req.Random {
		random[n] = true
	}
	batch := ""
	if req.Count > 1 {
		batch = store.NewID()
	}
	var runs []store.Run
	for i := 0; i < req.Count; i++ {
		g, used, err := wf.Build(req.Values, random, refs, info)
		if err != nil {
			return runs, err
		}
		r.mu.Lock()
		promptID, err := r.c.Prompt(ctx, g)
		if err != nil {
			r.mu.Unlock()
			return runs, err
		}
		run := &store.Run{
			ID: store.NewID(), PromptID: promptID, Batch: batch, Workflow: wf.Name, Values: used, Images: libIDs,
			Status: store.StatusQueued, Created: time.Now().UTC(), Outputs: []store.Output{},
		}
		r.total[promptID] = len(g)
		err = r.st.Runs.Create(run)
		r.mu.Unlock()
		if err != nil {
			return runs, err
		}
		_ = r.st.Runs.SavePrompt(run.ID, g)
		runs = append(runs, *run)
	}
	return runs, nil
}

func (r *runner) onEvent(ev comfy.Event) {
	var d struct {
		PromptID string          `json:"prompt_id"`
		Node     *string         `json:"node"`
		Nodes    []string        `json:"nodes"`
		Value    int             `json:"value"`
		Max      int             `json:"max"`
		Status   json.RawMessage `json:"status"`
	}
	_ = json.Unmarshal(ev.Data, &d)
	if ev.Type == "status" {
		var st struct {
			ExecInfo struct {
				QueueRemaining int `json:"queue_remaining"`
			} `json:"exec_info"`
		}
		_ = json.Unmarshal(d.Status, &st)
		r.mu.Lock()
		r.queueLeft = st.ExecInfo.QueueRemaining
		r.mu.Unlock()
		r.hub.broadcast("queue", map[string]int{"remaining": st.ExecInfo.QueueRemaining})
		return
	}
	if d.PromptID == "" {
		return
	}
	r.mu.Lock() // wait for a submit in progress to register the run
	id, ok := r.st.Runs.ByPrompt(d.PromptID)
	total := r.total[d.PromptID]
	if r.done[d.PromptID] == nil {
		r.done[d.PromptID] = map[string]bool{}
	}
	done := r.done[d.PromptID]
	switch ev.Type {
	case "execution_cached":
		for _, n := range d.Nodes {
			done[n] = true
		}
	case "executing":
		if d.Node != nil {
			done[*d.Node] = true
		}
	}
	nDone := len(done)
	r.mu.Unlock()
	if !ok {
		return
	}
	switch ev.Type {
	case "execution_start":
		now := time.Now().UTC()
		r.st.Runs.Update(id, true, func(run *store.Run) {
			run.Status = store.StatusRunning
			run.Started = &now
			run.Progress = &store.Progress{Total: total}
		})
	case "execution_cached", "executing":
		if ev.Type == "executing" && d.Node == nil {
			r.finalize(id, d.PromptID)
			return
		}
		node := ""
		if d.Node != nil {
			node = *d.Node
		}
		r.st.Runs.Update(id, false, func(run *store.Run) {
			if run.Status == store.StatusQueued {
				now := time.Now().UTC()
				run.Status, run.Started = store.StatusRunning, &now
			}
			p := run.Progress
			if p == nil {
				p = &store.Progress{Total: total}
			}
			if node != "" && node != p.Node {
				p.Node, p.Value, p.Max = node, 0, 0
			}
			p.Done = nDone
			run.Progress = p
		})
	case "progress":
		r.st.Runs.Update(id, false, func(run *store.Run) {
			p := run.Progress
			if p == nil {
				p = &store.Progress{Total: total}
			}
			p.Value, p.Max = d.Value, d.Max
			if d.Node != nil {
				p.Node = *d.Node
			}
			run.Progress = p
		})
	case "execution_success", "execution_error", "execution_interrupted":
		r.finalize(id, d.PromptID)
	}
}

// finalize fetches the history entry of a finished prompt and stores its outputs (once).
func (r *runner) finalize(id, promptID string) {
	r.mu.Lock()
	if r.finalizing[promptID] {
		r.mu.Unlock()
		return
	}
	r.finalizing[promptID] = true
	r.mu.Unlock()
	go func() {
		defer func() {
			r.mu.Lock()
			delete(r.finalizing, promptID)
			delete(r.total, promptID)
			delete(r.done, promptID)
			r.mu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		var h *comfy.HistoryEntry
		var err error
		for attempt := 0; attempt < 10; attempt++ {
			h, err = r.c.History(ctx, promptID)
			if err == nil && h != nil && (h.Completed || h.Status != "") {
				break
			}
			time.Sleep(500 * time.Millisecond)
		}
		if err != nil || h == nil {
			slog.Warn("no history for finished prompt", "run", id, "err", err)
			return // reconcile will try again
		}
		run, ok := r.st.Runs.Get(id)
		if !ok || !run.Active() {
			return
		}
		var outputs []store.Output
		for i, f := range h.Files {
			body, err := r.c.View(ctx, f.FileRef)
			if err != nil {
				slog.Warn("fetch output", "run", id, "file", f.Filename, "err", err)
				continue
			}
			data, err := io.ReadAll(io.LimitReader(body, 512<<20))
			body.Close()
			if err != nil {
				continue
			}
			o, err := r.st.Runs.WriteOutput(id, i+1, f.Node, f.Filename, data)
			if err != nil {
				slog.Warn("store output", "run", id, "err", err)
				continue
			}
			outputs = append(outputs, o)
		}
		now := time.Now().UTC()
		r.st.Runs.Update(id, true, func(run *store.Run) {
			run.Outputs = append(run.Outputs[:0], outputs...)
			run.Finished = &now
			run.Progress = nil
			switch {
			case h.Interrupted:
				run.Status = store.StatusInterrupted
			case h.Status == "error" || h.Error != "":
				run.Status = store.StatusError
				run.Error = h.Error
				if run.Error == "" {
					run.Error = "ComfyUI reported an error"
				}
			default:
				run.Status = store.StatusDone
				if len(outputs) == 0 {
					run.Error = "finished without output files"
				}
			}
		})
	}()
}

// reconcile brings active runs in line with ComfyUI's queue and history (missed events, restarts).
func (r *runner) reconcile(ctx context.Context) {
	var active []store.Run
	for _, run := range r.st.Runs.List() {
		if run.Active() {
			active = append(active, run)
		}
	}
	if len(active) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	q, err := r.c.Queue(ctx)
	if err != nil {
		return
	}
	running, pending := map[string]bool{}, map[string]bool{}
	for _, id := range q.Running {
		running[id] = true
	}
	for _, id := range q.Pending {
		pending[id] = true
	}
	for _, run := range active {
		switch {
		case running[run.PromptID]:
			if run.Status == store.StatusQueued {
				now := time.Now().UTC()
				r.st.Runs.Update(run.ID, true, func(x *store.Run) { x.Status, x.Started = store.StatusRunning, &now })
			}
		case pending[run.PromptID]:
		default:
			h, err := r.c.History(ctx, run.PromptID)
			if err != nil {
				continue
			}
			if h != nil {
				r.finalize(run.ID, run.PromptID)
			} else if time.Since(run.Created) > 30*time.Second {
				now := time.Now().UTC()
				r.st.Runs.Update(run.ID, true, func(x *store.Run) {
					x.Status, x.Finished, x.Progress = store.StatusError, &now, nil
					x.Error = "ComfyUI no longer knows this prompt (restarted or history cleared?)"
				})
			}
		}
	}
}

// cancel stops a running prompt or removes a waiting one.
func (r *runner) cancel(ctx context.Context, run store.Run) error {
	if !run.Active() {
		return nil
	}
	q, err := r.c.Queue(ctx)
	if err != nil {
		return err
	}
	for _, id := range q.Running {
		if id == run.PromptID {
			return r.c.Interrupt(ctx, run.PromptID)
		}
	}
	if err := r.c.DeleteQueued(ctx, run.PromptID); err != nil {
		return err
	}
	now := time.Now().UTC()
	r.st.Runs.Update(run.ID, true, func(x *store.Run) {
		x.Status, x.Finished, x.Progress = store.StatusInterrupted, &now, nil
	})
	return nil
}
