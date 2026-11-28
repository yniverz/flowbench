package server

import (
	"sort"
	"time"

	"github.com/yniverz/flowbench/internal/comfy"
	"github.com/yniverz/flowbench/internal/store"
	"github.com/yniverz/flowbench/internal/workflow"
)

// tracker follows one prompt through ComfyUI: which node runs, its step progress and how long each node took.
type tracker struct {
	workflow string
	total    int
	labels   map[string]string // node id -> human label
	done     map[string]bool   // nodes started or cached
	timings  map[string]int64  // node id -> ms, for nodes that ran

	started   time.Time
	current   string
	nodeStart time.Time
	value     int
	max       int
	stepAt    time.Time // first progress sample of the current step series
	stepVal   int
}

func newTracker(wfName string, g workflow.Graph, info map[string]*comfy.NodeInfo) *tracker {
	t := &tracker{workflow: wfName, total: len(g), labels: map[string]string{}, done: map[string]bool{}, timings: map[string]int64{}}
	for id, node := range g {
		label := workflow.StripMarkers(workflow.Title(node))
		class := workflow.ClassType(node)
		if label == "" {
			if ni := info[class]; ni != nil && ni.DisplayName != "" {
				label = ni.DisplayName
			} else {
				label = class
			}
		}
		t.labels[id] = label
	}
	return t
}

func (t *tracker) start(now time.Time) {
	if t.started.IsZero() {
		t.started = now
	}
}

func (t *tracker) cached(nodes []string) {
	for _, n := range nodes {
		t.done[n] = true
	}
}

// executing marks node as running (node "" = prompt finished).
func (t *tracker) executing(node string, now time.Time) {
	t.start(now)
	if t.current != "" {
		t.timings[t.current] += now.Sub(t.nodeStart).Milliseconds()
	}
	t.current, t.nodeStart = node, now
	t.value, t.max, t.stepAt, t.stepVal = 0, 0, time.Time{}, 0
	if node != "" {
		t.done[node] = true
	}
}

func (t *tracker) progress(node string, value, max int, now time.Time) {
	t.start(now)
	if node != "" && node != t.current {
		t.executing(node, now)
	}
	if t.stepAt.IsZero() || value < t.stepVal || max != t.max {
		t.stepAt, t.stepVal = now, value
	}
	t.value, t.max = value, max
}

// snapshot builds the progress shown to the browser. est holds expected ms per node from earlier runs (may be nil).
func (t *tracker) snapshot(now time.Time, est map[string]int64) *store.Progress {
	p := &store.Progress{
		Node: t.current, Label: t.labels[t.current], Value: t.value, Max: t.max, Total: t.total,
		ETA: -1, StepETA: -1, Percent: -1, At: now.UnixMilli(),
	}
	p.Done = len(t.done)
	if t.current != "" {
		p.Done-- // the running node is not finished yet
	}
	if t.max > 0 && t.value > t.stepVal && !t.stepAt.IsZero() {
		per := now.Sub(t.stepAt).Seconds() / float64(t.value-t.stepVal)
		p.StepETA = per * float64(t.max-t.value)
	}
	if len(est) > 0 && !t.started.IsZero() {
		var remaining float64
		for node, ms := range est {
			if !t.done[node] && t.labels[node] != "" {
				remaining += float64(ms) / 1000
			}
		}
		if t.current != "" {
			if p.StepETA >= 0 {
				remaining += p.StepETA
			} else if exp, ok := est[t.current]; ok {
				remaining += max(0, float64(exp)/1000-now.Sub(t.nodeStart).Seconds())
			}
		}
		elapsed := now.Sub(t.started).Seconds()
		p.ETA = remaining
		if elapsed+remaining > 0 {
			p.Percent = 100 * elapsed / (elapsed + remaining)
		}
		p.Basis = "history"
	} else if p.StepETA >= 0 {
		p.Basis = "steps"
	}
	return p
}

// estimates returns the expected duration per node for a workflow: the median of its last three finished runs.
func estimates(runs []store.Run, wfName string) map[string]int64 {
	var samples []map[string]int64
	for _, r := range runs { // newest first
		if r.Workflow == wfName && r.Status == store.StatusDone && len(r.Timings) > 0 {
			samples = append(samples, r.Timings)
			if len(samples) == 3 {
				break
			}
		}
	}
	if len(samples) == 0 {
		return nil
	}
	out := map[string]int64{}
	nodes := map[string]bool{}
	for _, s := range samples {
		for n := range s {
			nodes[n] = true
		}
	}
	for n := range nodes {
		var vals []int64
		for _, s := range samples {
			if v, ok := s[n]; ok {
				vals = append(vals, v)
			}
		}
		sort.Slice(vals, func(i, j int) bool { return vals[i] < vals[j] })
		out[n] = vals[len(vals)/2]
	}
	return out
}
