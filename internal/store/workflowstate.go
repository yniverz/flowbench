package store

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
)

// Deactivated workflows stay in the workflow directory but are hidden from the Generate form. The list lives in the
// data directory (workflow-state.json), so a read-only workflow mount works too.

type workflowState struct {
	Disabled []string `json:"disabled"`
}

func (s *Store) statePath() string { return filepath.Join(s.dataDir, "workflow-state.json") }

// readState must be called with s.mu held.
func (s *Store) readState() (map[string]bool, error) {
	out := map[string]bool{}
	b, err := os.ReadFile(s.statePath())
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	var st workflowState
	if err := json.Unmarshal(b, &st); err != nil {
		return nil, err
	}
	for _, n := range st.Disabled {
		out[n] = true
	}
	return out, nil
}

// writeState must be called with s.mu held.
func (s *Store) writeState(disabled map[string]bool) error {
	st := workflowState{Disabled: []string{}}
	for n, off := range disabled {
		if off {
			st.Disabled = append(st.Disabled, n)
		}
	}
	sort.Strings(st.Disabled)
	b, _ := json.MarshalIndent(st, "", "  ")
	return writeFileAtomic(s.statePath(), b)
}

// DisabledWorkflows returns the names of deactivated workflows.
func (s *Store) DisabledWorkflows() map[string]bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.readState()
	if err != nil {
		return map[string]bool{}
	}
	return m
}

// WorkflowDisabled reports whether a workflow is deactivated.
func (s *Store) WorkflowDisabled(name string) bool { return s.DisabledWorkflows()[name] }

// SetWorkflowDisabled (de)activates a workflow.
func (s *Store) SetWorkflowDisabled(name string, disabled bool) error {
	if _, err := s.ReadWorkflow(name); err != nil {
		return err
	}
	return s.updateState(func(m map[string]bool) { m[name] = disabled })
}

// dropWorkflowState forgets the flag of a removed workflow.
func (s *Store) dropWorkflowState(name string) error {
	return s.updateState(func(m map[string]bool) { delete(m, name) })
}

func (s *Store) updateState(fn func(map[string]bool)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.readState()
	if err != nil {
		return err
	}
	fn(m)
	return s.writeState(m)
}
