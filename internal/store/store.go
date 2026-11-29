package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// Store bundles everything below the data directory:
//
//	workflows/            shared workflows (admins manage them)
//	workflow-state.json   which workflows are deactivated (hidden from the Generate form)
//	users.json            known users, roles, first/last seen
//	users/<id>/library/   a user's images – private
//	users/<id>/runs/      a user's runs and results – private
//	users/<id>/chats/     a user's prompt chats – private
type Store struct {
	WorkflowDir string
	Users       *Registry
	dataDir     string

	mu       sync.Mutex
	userData map[string]*UserData
	OnRun    func(userID string, r Run) // called on every run change, with the owner
}

// UserData is one user's private library and run history.
type UserData struct {
	ID      string
	Dir     string
	Library *Library
	Runs    *Runs
	Chats   *Chats
}

// Open creates the layout below dataDir if needed. workflowDir may live elsewhere (e.g. a read-only mount).
// Data from the single-user layout (data/library, data/runs) is moved to the user migrateTo, if given.
func Open(dataDir, workflowDir, migrateTo string) (*Store, error) {
	if workflowDir == "" {
		workflowDir = filepath.Join(dataDir, "workflows")
	}
	if err := os.MkdirAll(workflowDir, 0o755); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(dataDir, "users"), 0o755); err != nil {
		return nil, err
	}
	reg, err := openRegistry(filepath.Join(dataDir, "users.json"))
	if err != nil {
		return nil, err
	}
	s := &Store{WorkflowDir: workflowDir, Users: reg, dataDir: dataDir, userData: map[string]*UserData{}}
	if err := s.migrate(migrateTo); err != nil {
		return nil, err
	}
	// open every user that has data, so active runs are followed after a restart
	entries, _ := os.ReadDir(filepath.Join(dataDir, "users"))
	for _, e := range entries {
		if e.IsDir() && ValidUserID(e.Name()) {
			if _, err := s.User(e.Name()); err != nil {
				return nil, err
			}
		}
	}
	return s, nil
}

// migrate moves the old single-user library and runs into users/<migrateTo>/.
func (s *Store) migrate(migrateTo string) error {
	var old []string
	for _, name := range []string{"library", "runs"} {
		if fi, err := os.Stat(filepath.Join(s.dataDir, name)); err == nil && fi.IsDir() {
			old = append(old, name)
		}
	}
	if len(old) == 0 {
		return nil
	}
	if migrateTo == "" || !ValidUserID(migrateTo) {
		return fmt.Errorf("found data from the single-user layout (%s) but no user to move it to – set FLOWBENCH_ADMINS", strings.Join(old, ", "))
	}
	dst := filepath.Join(s.dataDir, "users", migrateTo)
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	for _, name := range old {
		target := filepath.Join(dst, name)
		if _, err := os.Stat(target); err == nil {
			return fmt.Errorf("cannot migrate %s: %s already exists", name, target)
		}
		if err := os.Rename(filepath.Join(s.dataDir, name), target); err != nil {
			return err
		}
	}
	return nil
}

var userIDRe = regexp.MustCompile(`^[a-z0-9]{1,32}$`)

// ValidUserID reports whether s is a user id (safe as a directory name).
func ValidUserID(s string) bool { return userIDRe.MatchString(s) }

// User returns (and opens on first use) a user's private data.
func (s *Store) User(id string) (*UserData, error) {
	if !ValidUserID(id) {
		return nil, fmt.Errorf("invalid user id %q", id)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if u, ok := s.userData[id]; ok {
		return u, nil
	}
	dir := filepath.Join(s.dataDir, "users", id)
	lib, err := openLibrary(filepath.Join(dir, "library"))
	if err != nil {
		return nil, err
	}
	runs, err := openRuns(filepath.Join(dir, "runs"))
	if err != nil {
		return nil, err
	}
	chats, err := openChats(filepath.Join(dir, "chats"))
	if err != nil {
		return nil, err
	}
	runs.OnChange = func(r Run) {
		if s.OnRun != nil {
			s.OnRun(id, r)
		}
	}
	u := &UserData{ID: id, Dir: dir, Library: lib, Runs: runs, Chats: chats}
	s.userData[id] = u
	return u, nil
}

// AllUserData returns every opened user's data.
func (s *Store) AllUserData() []*UserData {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*UserData, 0, len(s.userData))
	for _, u := range s.userData {
		out = append(out, u)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// DiskUsage sums the sizes of all files of a user.
func (u *UserData) DiskUsage() int64 {
	var total int64
	_ = filepath.WalkDir(u.Dir, func(_ string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if fi, err := d.Info(); err == nil {
				total += fi.Size()
			}
		}
		return nil
	})
	return total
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
	if err := os.Rename(p, filepath.Join(trash, name+"."+time.Now().UTC().Format("20060102-150405")+".json")); err != nil {
		return err
	}
	_ = s.dropWorkflowState(name)
	return nil
}
