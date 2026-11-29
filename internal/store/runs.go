package store

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// Run statuses.
const (
	StatusQueued      = "queued"
	StatusRunning     = "running"
	StatusDone        = "done"
	StatusError       = "error"
	StatusInterrupted = "interrupted"
)

// Output is one file a run produced.
type Output struct {
	File   string `json:"file"`
	Thumb  string `json:"thumb,omitempty"`
	Node   string `json:"node"`
	Kind   string `json:"kind"` // image, video, audio, other
	Bytes  int64  `json:"bytes,omitempty"`
	Width  int    `json:"width,omitempty"`
	Height int    `json:"height,omitempty"`
}

// Run is one queued prompt and its result.
type Run struct {
	ID       string            `json:"id"`
	PromptID string            `json:"prompt_id"`
	Batch    string            `json:"batch,omitempty"`
	Workflow string            `json:"workflow"`
	Values   map[string]any    `json:"values"`
	Images   map[string]string `json:"images,omitempty"` // input name -> library id
	Status   string            `json:"status"`
	Error    string            `json:"error,omitempty"`
	Created  time.Time         `json:"created"`
	Started  *time.Time        `json:"started,omitempty"`
	Finished *time.Time        `json:"finished,omitempty"`
	Outputs  []Output          `json:"outputs"`
	Note     string            `json:"note,omitempty"`
	Starred  bool              `json:"starred,omitempty"`
	Timings  map[string]int64  `json:"timings,omitempty"` // node id -> ms it ran (for time estimates)
	Chat     string            `json:"chat,omitempty"`    // prompt chat that started it (Assist)

	// live progress, not stored
	Progress *Progress `json:"progress,omitempty"`
}

// Progress of a running prompt.
type Progress struct {
	Node    string  `json:"node"`
	Label   string  `json:"label"` // title or type of the running node
	Value   int     `json:"value"` // step of the running node
	Max     int     `json:"max"`
	Done    int     `json:"done"`     // nodes finished
	Total   int     `json:"total"`    // nodes in the prompt
	StepETA float64 `json:"step_eta"` // seconds left in the running node's steps, -1 = unknown
	ETA     float64 `json:"eta"`      // seconds left overall, -1 = unknown
	Percent float64 `json:"percent"`  // overall estimate 0–100, -1 = unknown
	Basis   string  `json:"basis"`    // "history" (earlier runs), "steps" (current node only) or ""
	At      int64   `json:"at"`       // unix ms the estimate was made
	Ahead   int     `json:"ahead"`    // while queued: prompts (of any user) ahead of this one
}

// Active reports whether the run may still change.
func (r *Run) Active() bool { return r.Status == StatusQueued || r.Status == StatusRunning }

// Runs keeps the run history on disk.
type Runs struct {
	dir      string
	mu       sync.RWMutex
	items    map[string]*Run
	byPrompt map[string]string
	OnChange func(Run)
}

var runIDRe = regexp.MustCompile(`^[0-9]{8}-[0-9]{6}-[0-9a-f]{6}$`)

// ValidRunID reports whether s looks like a run id (safe as a directory name).
func ValidRunID(s string) bool { return runIDRe.MatchString(s) }

func openRuns(dir string) (*Runs, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	r := &Runs{dir: dir, items: map[string]*Run{}, byPrompt: map[string]string{}}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if !e.IsDir() || !ValidRunID(e.Name()) {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name(), "run.json"))
		if err != nil {
			continue
		}
		var run Run
		if json.Unmarshal(b, &run) == nil && run.ID == e.Name() {
			r.items[run.ID] = &run
			if run.PromptID != "" {
				r.byPrompt[run.PromptID] = run.ID
			}
		}
	}
	return r, nil
}

// NewID returns a new sortable run id.
func NewID() string {
	b := make([]byte, 3)
	_, _ = rand.Read(b)
	return time.Now().UTC().Format("20060102-150405") + "-" + hex.EncodeToString(b)
}

// Dir of a run's files.
func (r *Runs) Dir(id string) string { return filepath.Join(r.dir, id) }

// Create stores a new run.
func (r *Runs) Create(run *Run) error {
	if err := os.MkdirAll(r.Dir(run.ID), 0o755); err != nil {
		return err
	}
	r.mu.Lock()
	r.items[run.ID] = run
	if run.PromptID != "" {
		r.byPrompt[run.PromptID] = run.ID
	}
	err := r.save(run)
	c := *run
	r.mu.Unlock()
	r.notify(c)
	return err
}

// Update changes a run under the lock and saves it. persist=false skips the disk write (progress).
func (r *Runs) Update(id string, persist bool, fn func(*Run)) (Run, bool) {
	r.mu.Lock()
	run, ok := r.items[id]
	if !ok {
		r.mu.Unlock()
		return Run{}, false
	}
	fn(run)
	if run.PromptID != "" {
		r.byPrompt[run.PromptID] = run.ID
	}
	if persist {
		_ = r.save(run)
	}
	c := *run
	r.mu.Unlock()
	r.notify(c)
	return c, true
}

func (r *Runs) notify(c Run) {
	if r.OnChange != nil {
		r.OnChange(c)
	}
}

func (r *Runs) save(run *Run) error {
	p := run.Progress
	run.Progress = nil
	b, _ := json.MarshalIndent(run, "", "  ")
	run.Progress = p
	return writeFileAtomic(filepath.Join(r.Dir(run.ID), "run.json"), b)
}

// ByPrompt returns the run id of a ComfyUI prompt id.
func (r *Runs) ByPrompt(promptID string) (string, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	id, ok := r.byPrompt[promptID]
	return id, ok
}

// Get returns a copy of one run.
func (r *Runs) Get(id string) (Run, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	run, ok := r.items[id]
	if !ok {
		return Run{}, false
	}
	return *run, true
}

// List returns runs, newest first.
func (r *Runs) List() []Run {
	r.mu.RLock()
	out := make([]Run, 0, len(r.items))
	for _, run := range r.items {
		out = append(out, *run)
	}
	r.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Created.Equal(out[j].Created) {
			return out[i].Created.After(out[j].Created)
		}
		return out[i].ID > out[j].ID
	})
	return out
}

// Delete removes a run and its files.
func (r *Runs) Delete(id string) error {
	r.mu.Lock()
	run, ok := r.items[id]
	if ok {
		delete(r.items, id)
		delete(r.byPrompt, run.PromptID)
	}
	r.mu.Unlock()
	if !ok {
		return ErrNotFound
	}
	return os.RemoveAll(r.Dir(id))
}

// SavePrompt stores the exact graph sent to ComfyUI next to the run.
func (r *Runs) SavePrompt(id string, graph any) error {
	b, err := json.MarshalIndent(graph, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(r.Dir(id), "prompt.json"), b)
}

// WriteOutput stores an output file (and a thumbnail for images) and returns its entry.
func (r *Runs) WriteOutput(id string, n int, node, filename string, data []byte) (Output, error) {
	ext := strings.ToLower(filepath.Ext(filename))
	if ext == "" || len(ext) > 6 {
		ext = ".bin"
	}
	o := Output{File: "out-" + itoa(n) + ext, Node: node, Kind: "other", Bytes: int64(len(data))}
	if err := writeFileAtomic(filepath.Join(r.Dir(id), o.File), data); err != nil {
		return o, err
	}
	switch ext {
	case ".png", ".jpg", ".jpeg", ".webp", ".gif":
		o.Kind = "image"
		if _, w, h, err := decodeConfig(data); err == nil {
			o.Width, o.Height = w, h
		}
		if thumb, err := makeThumb(data, 512); err == nil {
			o.Thumb = "out-" + itoa(n) + ".thumb.jpg"
			_ = writeFileAtomic(filepath.Join(r.Dir(id), o.Thumb), thumb)
		}
	case ".mp4", ".webm", ".mov":
		o.Kind = "video"
	case ".mp3", ".flac", ".opus", ".ogg", ".wav", ".m4a", ".aac":
		o.Kind = "audio"
	}
	return o, nil
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

// SortRunsNewestFirst orders runs like Runs.List does.
func SortRunsNewestFirst(runs []Run) {
	sort.Slice(runs, func(i, j int) bool {
		if !runs[i].Created.Equal(runs[j].Created) {
			return runs[i].Created.After(runs[j].Created)
		}
		return runs[i].ID > runs[j].ID
	})
}
