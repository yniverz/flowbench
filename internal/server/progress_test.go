package server

import (
	"math"
	"testing"
	"time"

	"github.com/yniverz/flowbench/internal/store"
	"github.com/yniverz/flowbench/internal/workflow"
)

func TestTrackerETA(t *testing.T) {
	g, err := workflow.Parse([]byte(`{
	  "1": {"class_type": "Loader", "inputs": {}, "_meta": {"title": "Load model"}},
	  "2": {"class_type": "KSampler", "inputs": {"model": ["1", 0]}},
	  "3": {"class_type": "SaveImage", "inputs": {"images": ["2", 0]}}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Unix(1000, 0)
	tr := newTracker("wf", g, nil)
	tr.executing("1", t0)
	tr.executing("2", t0.Add(10*time.Second))
	tr.progress("2", 1, 21, t0.Add(12*time.Second))
	tr.progress("2", 11, 21, t0.Add(22*time.Second)) // 1 s per step

	// no history: only the step estimate of the running node
	p := tr.snapshot(t0.Add(22*time.Second), nil)
	if p.Label != "KSampler" || p.Done != 1 || p.Total != 3 || p.Basis != "steps" || math.Abs(p.StepETA-10) > 0.01 || p.ETA != -1 {
		t.Fatalf("no history: %+v", p)
	}

	// with history: steps of node 2 + expected time of node 3
	est := map[string]int64{"1": 10000, "2": 30000, "3": 2000}
	p = tr.snapshot(t0.Add(22*time.Second), est)
	if p.Basis != "history" || math.Abs(p.ETA-12) > 0.01 || math.Abs(p.Percent-100*22.0/34) > 0.1 {
		t.Fatalf("history: %+v", p)
	}

	tr.executing("3", t0.Add(32*time.Second))
	tr.executing("", t0.Add(33*time.Second))
	if tr.timings["1"] != 10000 || tr.timings["2"] != 22000 || tr.timings["3"] != 1000 {
		t.Fatalf("timings %v", tr.timings)
	}
}

func TestEstimatesMedian(t *testing.T) {
	runs := []store.Run{
		{Workflow: "wf", Status: store.StatusDone, Timings: map[string]int64{"2": 30000}},
		{Workflow: "other", Status: store.StatusDone, Timings: map[string]int64{"2": 1}},
		{Workflow: "wf", Status: store.StatusError, Timings: map[string]int64{"2": 1}},
		{Workflow: "wf", Status: store.StatusDone, Timings: map[string]int64{"2": 90000}},
		{Workflow: "wf", Status: store.StatusDone, Timings: map[string]int64{"2": 20000, "1": 5000}},
		{Workflow: "wf", Status: store.StatusDone, Timings: map[string]int64{"2": 99999}}, // 4th, ignored
	}
	est := estimates(runs, "wf")
	if est["2"] != 30000 || est["1"] != 5000 {
		t.Fatalf("est %v", est)
	}
	if estimates(runs, "none") != nil {
		t.Fatal("expected nil")
	}
}
