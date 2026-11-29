package store

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// ChatMessage is one message of a prompt chat. Files are library item ids (images or audio) the user attached.
type ChatMessage struct {
	Role       string   `json:"role"` // user | assistant
	Content    string   `json:"content"`
	Thinking   string   `json:"thinking,omitempty"`
	Files      []string `json:"files,omitempty"`
	Model      string   `json:"model,omitempty"`
	Error      string   `json:"error,omitempty"` // the answer failed or was stopped
	Runs       []string `json:"runs,omitempty"`  // runs started from this answer's values (Assist generates itself)
	RunError   string   `json:"run_error,omitempty"`
	RunSkipped string   `json:"run_skipped,omitempty"` // auto-generate held back (e.g. the answer still asks questions)
	// tokens this answer cost (all attempts, incl. corrections) and how full the context was for the last one
	Tokens  int       `json:"tokens,omitempty"`
	Context int       `json:"context,omitempty"`
	At      time.Time `json:"at"`
}

// Chat is a conversation with the prompt assistant about one target workflow.
type Chat struct {
	ID       string        `json:"id"`
	Title    string        `json:"title"`
	Model    string        `json:"model"`
	Workflow string        `json:"workflow"`
	ForkOf   string        `json:"fork_of,omitempty"` // chat this one was forked from
	ForkAt   int           `json:"fork_at,omitempty"` // number of messages taken over from it
	Created  time.Time     `json:"created"`
	Updated  time.Time     `json:"updated"`
	Messages []ChatMessage `json:"messages"`
}

// ChatSummary is a chat without its messages (for the list).
type ChatSummary struct {
	ID       string    `json:"id"`
	Title    string    `json:"title"`
	Model    string    `json:"model"`
	Workflow string    `json:"workflow"`
	Updated  time.Time `json:"updated"`
	Messages int       `json:"messages"`
}

// Chats stores one user's chats as users/<id>/chats/<chat>.json.
type Chats struct {
	dir string
	mu  sync.Mutex
}

func openChats(dir string) (*Chats, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	return &Chats{dir: dir}, nil
}

func (c *Chats) path(id string) (string, error) {
	if !ValidRunID(id) { // same id format as runs
		return "", ErrNotFound
	}
	return filepath.Join(c.dir, id+".json"), nil
}

// New creates an empty chat.
func (c *Chats) New(model, workflow string) (*Chat, error) {
	now := time.Now().UTC()
	ch := &Chat{ID: NewID(), Model: model, Workflow: workflow, Created: now, Updated: now, Messages: []ChatMessage{}}
	return ch, c.Save(ch)
}

// Fork copies the first n messages of a chat into a new chat (the original stays as it is).
func (c *Chats) Fork(id string, n int) (*Chat, error) {
	src, err := c.Get(id)
	if err != nil {
		return nil, err
	}
	if n < 0 || n > len(src.Messages) {
		return nil, errors.New("invalid message position")
	}
	now := time.Now().UTC()
	title := src.Title
	if title == "" {
		title = "New idea"
	}
	ch := &Chat{ID: NewID(), Title: strings.TrimSuffix(title, " (fork)") + " (fork)", Model: src.Model, Workflow: src.Workflow,
		ForkOf: src.ID, ForkAt: n, Created: now, Updated: now, Messages: append([]ChatMessage{}, src.Messages[:n]...)}
	return ch, c.Save(ch)
}

// Rewind keeps only the first n messages of a chat.
func (c *Chats) Rewind(id string, n int) (*Chat, error) {
	ch, err := c.Get(id)
	if err != nil {
		return nil, err
	}
	if n < 0 || n > len(ch.Messages) {
		return nil, errors.New("invalid message position")
	}
	ch.Messages = ch.Messages[:n]
	ch.Updated = time.Now().UTC()
	return ch, c.Save(ch)
}

// Get loads a chat.
func (c *Chats) Get(id string) (*Chat, error) {
	p, err := c.path(id)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	b, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	var ch Chat
	if err := json.Unmarshal(b, &ch); err != nil {
		return nil, err
	}
	if ch.Messages == nil {
		ch.Messages = []ChatMessage{}
	}
	return &ch, nil
}

// Save writes a chat.
func (c *Chats) Save(ch *Chat) error {
	p, err := c.path(ch.ID)
	if err != nil {
		return err
	}
	b, err := json.MarshalIndent(ch, "", " ")
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return writeFileAtomic(p, b)
}

// Delete removes a chat (the attached library files stay in the library).
func (c *Chats) Delete(id string) error {
	p, err := c.path(id)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := os.Remove(p); errors.Is(err, os.ErrNotExist) {
		return ErrNotFound
	} else {
		return err
	}
}

// List returns all chats, newest activity first.
func (c *Chats) List() []ChatSummary {
	entries, _ := os.ReadDir(c.dir)
	out := []ChatSummary{}
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || e.IsDir() || !ValidRunID(id) {
			continue
		}
		ch, err := c.Get(id)
		if err != nil {
			continue
		}
		out = append(out, ChatSummary{ID: ch.ID, Title: ch.Title, Model: ch.Model, Workflow: ch.Workflow, Updated: ch.Updated, Messages: len(ch.Messages)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Updated.After(out[j].Updated) })
	return out
}

// Count returns the number of chats (for the admins' activity overview – no content).
func (c *Chats) Count() int { return len(c.List()) }

// ScaledOutput returns a run's output image as a JPEG no larger than maxSide (to show it to a vision model).
func (r *Runs) ScaledOutput(id, file string, maxSide int) ([]byte, error) {
	if !ValidRunID(id) || file == "" || strings.ContainsAny(file, "/\\") || strings.HasPrefix(file, ".") {
		return nil, ErrNotFound
	}
	data, err := os.ReadFile(filepath.Join(r.Dir(id), file))
	if err != nil {
		return nil, err
	}
	return makeThumb(data, maxSide)
}

// Scaled returns a library image as a JPEG no larger than maxSide (for sending to a vision model).
func (l *Library) Scaled(im *Image, maxSide int) ([]byte, error) {
	data, err := os.ReadFile(l.Path(im))
	if err != nil {
		return nil, err
	}
	return makeThumb(data, maxSide)
}
