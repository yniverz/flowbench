package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Store bundles everything below the data directory.
type Store struct {
	WorkflowDir string
	Library     *Library
	Runs        *Runs
}

// Open creates the layout below dataDir if needed. workflowDir may live elsewhere (e.g. a read-only mount).
func Open(dataDir, workflowDir string) (*Store, error) {
	if workflowDir == "" {
		workflowDir = filepath.Join(dataDir, "workflows")
	}
	if err := os.MkdirAll(workflowDir, 0o755); err != nil {
		return nil, err
	}
	lib, err := openLibrary(filepath.Join(dataDir, "library"))
	if err != nil {
		return nil, err
	}
	runs, err := openRuns(filepath.Join(dataDir, "runs"))
	if err != nil {
		return nil, err
	}
	return &Store{WorkflowDir: workflowDir, Library: lib, Runs: runs}, nil
}

var wfNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 _.+-]{0,79}$`)

// ValidWorkflowName reports whether name is safe as a file name.
func ValidWorkflowName(name string) bool {
	return wfNameRe.MatchString(name) && !strings.Contains(name, "..")
}

// CleanWorkflowName turns a file name into a workflow name. Only a .json or .png extension is removed, so a name
// like "Model 2.1 edit" keeps its dot.
func CleanWorkflowName(name string) string {
	name = filepath.Base(name)
	if ext := filepath.Ext(name); strings.EqualFold(ext, ".json") || strings.EqualFold(ext, ".png") {
		name = name[:len(name)-len(ext)]
	}
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-', r == '.', r == '+':
			b.WriteRune(r)
		case r == ' ':
			b.WriteRune(' ')
		default:
			b.WriteRune('_')
		}
	}
	s := strings.Trim(strings.Join(strings.Fields(b.String()), " "), "._-+ ")
	if len(s) > 80 {
		s = s[:80]
	}
	if s == "" {
		s = "workflow"
	}
	return s
}

// WorkflowFile describes one file in the workflow directory.
type WorkflowFile struct {
	Name     string
	Modified time.Time
}

// Workflows lists the *.json files in the workflow directory, sorted by name.
func (s *Store) Workflows() ([]WorkflowFile, error) {
	entries, err := os.ReadDir(s.WorkflowDir)
	if err != nil {
		return nil, err
	}
	var out []WorkflowFile
	for _, e := range entries {
		n := e.Name()
		if e.IsDir() || !strings.HasSuffix(n, ".json") || strings.HasPrefix(n, ".") {
			continue
		}
		name := strings.TrimSuffix(n, ".json")
		if !ValidWorkflowName(name) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, WorkflowFile{Name: name, Modified: info.ModTime()})
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	return out, nil
}

func (s *Store) workflowPath(name string) (string, error) {
	if !ValidWorkflowName(name) {
		return "", fmt.Errorf("invalid workflow name %q", name)
	}
	return filepath.Join(s.WorkflowDir, name+".json"), nil
}

// ReadWorkflow returns the file content.
func (s *Store) ReadWorkflow(name string) ([]byte, error) {
	p, err := s.workflowPath(name)
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotFound
	}
	return b, err
}

// WriteWorkflow stores a workflow (replacing an existing one of that name).
func (s *Store) WriteWorkflow(name string, data []byte) error {
	p, err := s.workflowPath(name)
	if err != nil {
		return err
	}
	return writeFileAtomic(p, data)
}

// FreeWorkflowName returns name, or name-2, name-3, … if taken.
func (s *Store) FreeWorkflowName(name string) string {
	for i := 1; ; i++ {
		n := name
		if i > 1 {
			n = fmt.Sprintf("%s-%d", name, i)
		}
		if p, err := s.workflowPath(n); err == nil {
			if _, err := os.Stat(p); errors.Is(err, os.ErrNotExist) {
				return n
			}
		}
	}
}

// TrashWorkflow moves a workflow to .trash/ in the workflow directory.
func (s *Store) TrashWorkflow(name string) error {
	p, err := s.workflowPath(name)
	if err != nil {
		return err
	}
	if _, err := os.Stat(p); errors.Is(err, os.ErrNotExist) {
		return ErrNotFound
	}
	trash := filepath.Join(s.WorkflowDir, ".trash")
	if err := os.MkdirAll(trash, 0o755); err != nil {
		return err
	}
	return os.Rename(p, filepath.Join(trash, name+"."+time.Now().UTC().Format("20060102-150405")+".json"))
}
