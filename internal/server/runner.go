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

// runner submits prompts and follows them through ComfyUI's websocket events. ComfyUI's queue is shared by all
// users; every prompt is mapped back to its owner, whose private run history receives the progress and results.
type runner struct {
	c   *comfy.Client
	st  *store.Store
	hub *hub

	mu         sync.Mutex                  // held while submitting, so events never arrive for unknown prompts
	tracks     map[string]*tracker         // prompt id -> live state
	est        map[string]map[string]int64 // prompt id -> expected ms per node (from earlier runs)
	owner      map[string]string           // prompt id -> user id
	finalizing map[string]bool
}

func newRunner(c *comfy.Client, st *store.Store, h *hub) *runner {
	return &runner{c: c, st: st, hub: h, tracks: map[string]*tracker{}, est: map[string]map[string]int64{},
		owner: map[string]string{}, finalizing: map[string]bool{}}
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
	Chat     string            `json:"-"` // set by the prompt chat, never by clients
}

func (r *runner) submit(ctx context.Context, u *store.UserData, wf *workflow.Workflow, req submitRequest, info map[string]*comfy.NodeInfo) ([]store.Run, error) {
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
		if in == nil || !workflow.IsFileKind(in.Kind) {
			return nil, fmt.Errorf("%q is not an image or audio input of this workflow", name)
		}
		im, err := u.Library.Get(id)
		if err != nil {
			return nil, fmt.Errorf("the file for %q is no longer in the library", name)
		}
		if im.Kind != in.Kind {
			return nil, fmt.Errorf("%q needs an %s file, %s is an %s file", name, in.Kind, im.Name, im.Kind)
		}
		path := u.Library.Path(im)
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
			Status: store.StatusQueued, Created: time.Now().UTC(), Outputs: []store.Output{}, Chat: req.Chat,
		}
		r.tracks[promptID] = newTracker(wf.Name, g, info)
		r.owner[promptID] = u.ID
		err = u.Runs.Create(run)
		r.mu.Unlock()
		if err != nil {
			return runs, err
		}
		_ = u.Runs.SavePrompt(run.ID, g)
		runs = append(runs, *run)
	}
	return runs, nil
}

// locate finds the owner and run of a prompt (from memory, else by searching all users – e.g. after a restart).
func (r *runner) locate(promptID string) (*store.UserData, string, bool) {
	r.mu.Lock()
	uid := r.owner[promptID]
	r.mu.Unlock()
	if uid != "" {
		if u, err := r.st.User(uid); err == nil {
			if id, ok := u.Runs.ByPrompt(promptID); ok {
				return u, id, true
			}
		}
	}
	for _, u := range r.st.AllUserData() {
		if id, ok := u.Runs.ByPrompt(promptID); ok {
			r.mu.Lock()
			r.owner[promptID] = u.ID
			r.mu.Unlock()
			return u, id, true
		}
	}
	return nil, "", false
}

// allRuns returns every user's runs (for timing estimates – only node durations are used).
func (r *runner) allRuns() []store.Run {
	var all []store.Run
	for _, u := range r.st.AllUserData() {
		all = append(all, u.Runs.List()...)
	}
	store.SortRunsNewestFirst(all)
	return all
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
		r.hub.broadcast("queue", map[string]int{"remaining": st.ExecInfo.QueueRemaining})
		return
	}
	if d.PromptID == "" {
		return
	}
	now := time.Now().UTC()
	r.mu.Lock() // wait for a submit in progress to register the run
	t := r.tracks[d.PromptID]
	r.mu.Unlock()
	if t == nil {
		return // not ours, or from before a restart (reconcile picks those up)
	}
	u, id, ok := r.locate(d.PromptID)
	if !ok {
		return
	}
	node := ""
	if d.Node != nil {
		node = *d.Node
	}
	if ev.Type == "execution_start" {
		est := estimates(r.allRuns(), t.workflow)
		r.mu.Lock()
		r.est[d.PromptID] = est
		r.mu.Unlock()
	}
	r.mu.Lock()
	switch ev.Type {
	case "execution_start":
		t.start(now)
	case "execution_cached":
		t.cached(d.Nodes)
	case "executing":
		t.executing(node, now)
	case "progress":
		t.progress(node, d.Value, d.Max, now)
	}
	snap := t.snapshot(now, r.est[d.PromptID])
	r.mu.Unlock()

	switch ev.Type {
	case "execution_start", "execution_cached", "executing", "progress":
		if ev.Type == "executing" && d.Node == nil {
			r.finalize(u, id, d.PromptID)
			return
		}
		u.Runs.Update(id, ev.Type == "execution_start", func(run *store.Run) {
			if run.Status == store.StatusQueued {
				run.Status, run.Started = store.StatusRunning, &now
			}
			run.Progress = snap
		})
	case "execution_success", "execution_error", "execution_interrupted":
		r.finalize(u, id, d.PromptID)
	}
}

// finalize fetches the history entry of a finished prompt and stores its outputs in the owner's runs (once).
func (r *runner) finalize(u *store.UserData, id, promptID string) {
	r.mu.Lock()
	if r.finalizing[promptID] {
		r.mu.Unlock()
		return
	}
	r.finalizing[promptID] = true
	r.mu.Unlock()
	go func() {
		var timings map[string]int64
		r.mu.Lock()
		if t := r.tracks[promptID]; t != nil {
			t.executing("", time.Now()) // close the last node
			timings = t.timings
		}
		r.mu.Unlock()
		defer func() {
			r.mu.Lock()
			delete(r.finalizing, promptID)
			delete(r.tracks, promptID)
			delete(r.est, promptID)
			delete(r.owner, promptID)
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
		run, ok := u.Runs.Get(id)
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
			o, err := u.Runs.WriteOutput(id, i+1, f.Node, f.Filename, data)
			if err != nil {
				slog.Warn("store output", "run", id, "err", err)
				continue
			}
			outputs = append(outputs, o)
		}
		now := time.Now().UTC()
		u.Runs.Update(id, true, func(run *store.Run) {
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
				if len(timings) > 0 {
					run.Timings = timings
				}
				if len(outputs) == 0 {
					run.Error = "finished without output files"
				}
			}
		})
	}()
}

// reconcile brings every user's active runs in line with ComfyUI's queue and history (missed events, restarts)
// and tells waiting runs how many prompts are ahead of them (of any user – only the count is shown).
func (r *runner) reconcile(ctx context.Context) {
	type activeRun struct {
		u   *store.UserData
		run store.Run
	}
	var active []activeRun
	for _, u := range r.st.AllUserData() {
		for _, run := range u.Runs.List() {
			if run.Active() {
				active = append(active, activeRun{u, run})
			}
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
	running := map[string]bool{}
	for _, id := range q.Running {
		running[id] = true
	}
	position := map[string]int{} // pending prompt -> prompts ahead of it (running ones included)
	for i, id := range q.Pending {
		position[id] = len(q.Running) + i
	}
	for _, a := range active {
		run := a.run
		ahead, isPending := position[run.PromptID]
		switch {
		case running[run.PromptID]:
			if run.Status == store.StatusQueued {
				now := time.Now().UTC()
				a.u.Runs.Update(run.ID, true, func(x *store.Run) { x.Status, x.Started = store.StatusRunning, &now })
			}
		case isPending:
			if run.Progress == nil || run.Progress.Ahead != ahead {
				a.u.Runs.Update(run.ID, false, func(x *store.Run) {
					if x.Status == store.StatusQueued {
						x.Progress = &store.Progress{Ahead: ahead, ETA: -1, StepETA: -1, Percent: -1}
					}
				})
			}
		default:
			h, err := r.c.History(ctx, run.PromptID)
			if err != nil {
				continue
			}
			if h != nil {
				r.finalize(a.u, run.ID, run.PromptID)
			} else if time.Since(run.Created) > 30*time.Second {
				now := time.Now().UTC()
				a.u.Runs.Update(run.ID, true, func(x *store.Run) {
					x.Status, x.Finished, x.Progress = store.StatusError, &now, nil
					x.Error = "ComfyUI no longer knows this prompt (restarted or history cleared?)"
				})
			}
		}
	}
}

// runningOwner returns the user id of the prompt ComfyUI is working on ("" if none or unknown).
func (r *runner) runningOwner(ctx context.Context) (promptID, userID string, err error) {
	q, err := r.c.Queue(ctx)
	if err != nil || len(q.Running) == 0 {
		return "", "", err
	}
	promptID = q.Running[0]
	if u, _, ok := r.locate(promptID); ok {
		return promptID, u.ID, nil
	}
	return promptID, "", nil
}

// cancel stops a running prompt or removes a waiting one.
func (r *runner) cancel(ctx context.Context, u *store.UserData, run store.Run) error {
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
	r.mu.Lock()
	delete(r.tracks, run.PromptID)
	delete(r.owner, run.PromptID)
	r.mu.Unlock()
	now := time.Now().UTC()
	u.Runs.Update(run.ID, true, func(x *store.Run) {
		x.Status, x.Finished, x.Progress = store.StatusInterrupted, &now, nil
	})
	return nil
}
