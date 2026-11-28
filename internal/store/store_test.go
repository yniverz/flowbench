package store

import "testing"

func TestCleanWorkflowName(t *testing.T) {
	for in, want := range map[string]string{
		"Qwen 2.1 edit":       "Qwen 2.1 edit",
		"Qwen 2.1 edit.json":  "Qwen 2.1 edit",
		"dir/Flux 1.5.JSON":   "Flux 1.5",
		"ComfyUI_00001_.png":  "ComfyUI_00001",
		"weird/../name?.json": "name",
		"":                    "workflow",
	} {
		if got := CleanWorkflowName(in); got != want {
			t.Errorf("CleanWorkflowName(%q) = %q, want %q", in, got, want)
		}
	}
}
