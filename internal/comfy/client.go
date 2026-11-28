// Package comfy is a small client for the ComfyUI HTTP and websocket API.
package comfy

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// Client talks to one ComfyUI instance.
type Client struct {
	base     *url.URL
	http     *http.Client
	ClientID string

	mu      sync.Mutex
	info    map[string]*NodeInfo
	infoAt  time.Time
	infoTTL time.Duration

	stateMu   sync.RWMutex
	connected bool
}

// New returns a client for the ComfyUI base URL (e.g. http://192.168.1.50:8188).
func New(base string) (*Client, error) {
	u, err := url.Parse(strings.TrimRight(base, "/"))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("invalid ComfyUI URL %q", base)
	}
	id := make([]byte, 8)
	_, _ = rand.Read(id)
	return &Client{
		base:     u,
		http:     &http.Client{Timeout: 5 * time.Minute},
		ClientID: "flowbench-" + hex.EncodeToString(id),
		infoTTL:  10 * time.Minute,
	}, nil
}

func (c *Client) url(path string, q url.Values) string {
	u := *c.base
	u.Path = strings.TrimRight(u.Path, "/") + path
	if q != nil {
		u.RawQuery = q.Encode()
	}
	return u.String()
}

// APIError is returned for non-2xx answers; Body holds the (truncated) response.
type APIError struct {
	Status int
	Body   string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("ComfyUI answered %d: %s", e.Status, e.Body)
}

func (c *Client) do(ctx context.Context, method, path string, q url.Values, body io.Reader, contentType string, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, c.url(path, q), body)
	if err != nil {
		return err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return &APIError{Status: resp.StatusCode, Body: string(b)}
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	dec := json.NewDecoder(resp.Body)
	dec.UseNumber()
	return dec.Decode(out)
}

func (c *Client) postJSON(ctx context.Context, path string, in, out any) error {
	b, err := json.Marshal(in)
	if err != nil {
		return err
	}
	return c.do(ctx, http.MethodPost, path, nil, bytes.NewReader(b), "application/json", out)
}

// ObjectInfo returns the node class definitions, cached for a few minutes unless force is set.
func (c *Client) ObjectInfo(ctx context.Context, force bool) (map[string]*NodeInfo, error) {
	c.mu.Lock()
	if !force && c.info != nil && time.Since(c.infoAt) < c.infoTTL {
		info := c.info
		c.mu.Unlock()
		return info, nil
	}
	c.mu.Unlock()
	var info map[string]*NodeInfo
	if err := c.do(ctx, http.MethodGet, "/object_info", nil, nil, "", &info); err != nil {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.info != nil { // stale is better than nothing
			return c.info, nil
		}
		return nil, err
	}
	c.mu.Lock()
	c.info, c.infoAt = info, time.Now()
	c.mu.Unlock()
	return info, nil
}

// CachedObjectInfo returns the last fetched node definitions without network access (may be nil).
func (c *Client) CachedObjectInfo() map[string]*NodeInfo {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.info
}

// SystemStats is the subset of /system_stats flowbench shows.
type SystemStats struct {
	System struct {
		ComfyUIVersion string `json:"comfyui_version"`
		RAMTotal       int64  `json:"ram_total"`
		RAMFree        int64  `json:"ram_free"`
	} `json:"system"`
	Devices []struct {
		Name      string `json:"name"`
		Type      string `json:"type"`
		VRAMTotal int64  `json:"vram_total"`
		VRAMFree  int64  `json:"vram_free"`
	} `json:"devices"`
}

// SystemStats fetches /system_stats.
func (c *Client) SystemStats(ctx context.Context) (*SystemStats, error) {
	var s SystemStats
	if err := c.do(ctx, http.MethodGet, "/system_stats", nil, nil, "", &s); err != nil {
		return nil, err
	}
	return &s, nil
}

// QueueState lists the prompt IDs running and waiting in ComfyUI.
type QueueState struct {
	Running []string
	Pending []string
}

// Queue fetches /queue.
func (c *Client) Queue(ctx context.Context) (*QueueState, error) {
	var raw struct {
		Running [][]json.RawMessage `json:"queue_running"`
		Pending [][]json.RawMessage `json:"queue_pending"`
	}
	if err := c.do(ctx, http.MethodGet, "/queue", nil, nil, "", &raw); err != nil {
		return nil, err
	}
	// items are [number, prompt_id, …]; ComfyUI runs the lowest number first, the list itself is unordered
	ids := func(items [][]json.RawMessage) []string {
		type entry struct {
			n  float64
			id string
		}
		var es []entry
		for _, it := range items {
			if len(it) > 1 {
				var e entry
				_ = json.Unmarshal(it[0], &e.n)
				if json.Unmarshal(it[1], &e.id) == nil {
					es = append(es, e)
				}
			}
		}
		sort.SliceStable(es, func(i, j int) bool { return es[i].n < es[j].n })
		out := make([]string, len(es))
		for i, e := range es {
			out[i] = e.id
		}
		return out
	}
	return &QueueState{Running: ids(raw.Running), Pending: ids(raw.Pending)}, nil
}

// PromptError is ComfyUI's validation answer for a rejected prompt.
type PromptError struct {
	Message    string
	NodeErrors map[string]string // node id -> messages
}

func (e *PromptError) Error() string {
	var b strings.Builder
	b.WriteString(e.Message)
	for id, msg := range e.NodeErrors {
		fmt.Fprintf(&b, "; node %s: %s", id, msg)
	}
	return b.String()
}

// Queue a prompt (API-format graph). Returns the prompt id.
func (c *Client) Prompt(ctx context.Context, graph any) (string, error) {
	var out struct {
		PromptID string `json:"prompt_id"`
	}
	err := c.postJSON(ctx, "/prompt", map[string]any{"prompt": graph, "client_id": c.ClientID}, &out)
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return "", parsePromptError(apiErr)
	}
	if err != nil {
		return "", err
	}
	if out.PromptID == "" {
		return "", errors.New("ComfyUI returned no prompt id")
	}
	return out.PromptID, nil
}

func parsePromptError(e *APIError) error {
	var body struct {
		Error struct {
			Message string `json:"message"`
			Details string `json:"details"`
		} `json:"error"`
		NodeErrors map[string]struct {
			Errors []struct {
				Message string `json:"message"`
				Details string `json:"details"`
			} `json:"errors"`
			ClassType string `json:"class_type"`
		} `json:"node_errors"`
	}
	if json.Unmarshal([]byte(e.Body), &body) != nil || body.Error.Message == "" {
		return e
	}
	pe := &PromptError{Message: body.Error.Message, NodeErrors: map[string]string{}}
	if body.Error.Details != "" {
		pe.Message += ": " + body.Error.Details
	}
	for id, ne := range body.NodeErrors {
		var msgs []string
		for _, er := range ne.Errors {
			m := er.Message
			if er.Details != "" {
				m += " (" + er.Details + ")"
			}
			msgs = append(msgs, m)
		}
		pe.NodeErrors[id] = ne.ClassType + ": " + strings.Join(msgs, ", ")
	}
	return pe
}

// FileRef points at a file ComfyUI produced.
type FileRef struct {
	Filename  string `json:"filename"`
	Subfolder string `json:"subfolder"`
	Type      string `json:"type"`
}

// HistoryEntry is the result of a finished prompt.
type HistoryEntry struct {
	Status      string // success, error
	Completed   bool
	Interrupted bool
	Error       string
	Files       []NodeFile
}

// NodeFile is one output file and the node that produced it.
type NodeFile struct {
	Node string
	FileRef
}

// History returns the entry for a prompt, or nil if ComfyUI has none (yet).
func (c *Client) History(ctx context.Context, promptID string) (*HistoryEntry, error) {
	var raw map[string]struct {
		Outputs map[string]map[string]json.RawMessage `json:"outputs"`
		Status  struct {
			StatusStr string              `json:"status_str"`
			Completed bool                `json:"completed"`
			Messages  [][]json.RawMessage `json:"messages"`
		} `json:"status"`
	}
	if err := c.do(ctx, http.MethodGet, "/history/"+url.PathEscape(promptID), nil, nil, "", &raw); err != nil {
		return nil, err
	}
	h, ok := raw[promptID]
	if !ok {
		return nil, nil
	}
	e := &HistoryEntry{Status: h.Status.StatusStr, Completed: h.Status.Completed}
	for _, m := range h.Status.Messages {
		if len(m) < 2 {
			continue
		}
		var typ string
		_ = json.Unmarshal(m[0], &typ)
		if typ == "execution_interrupted" {
			e.Interrupted = true
		}
		if typ == "execution_error" {
			var d struct {
				NodeID    string `json:"node_id"`
				NodeType  string `json:"node_type"`
				Exception string `json:"exception_message"`
			}
			_ = json.Unmarshal(m[1], &d)
			e.Error = fmt.Sprintf("%s (node %s %s)", strings.TrimSpace(d.Exception), d.NodeID, d.NodeType)
		}
	}
	nodes := make([]string, 0, len(h.Outputs))
	for id := range h.Outputs {
		nodes = append(nodes, id)
	}
	sortNodeIDs(nodes)
	for _, id := range nodes {
		for _, val := range h.Outputs[id] {
			var refs []FileRef
			if json.Unmarshal(val, &refs) != nil {
				continue
			}
			for _, r := range refs {
				if r.Filename != "" {
					e.Files = append(e.Files, NodeFile{Node: id, FileRef: r})
				}
			}
		}
	}
	return e, nil
}

// View streams an output file.
func (c *Client) View(ctx context.Context, f FileRef) (io.ReadCloser, error) {
	q := url.Values{"filename": {f.Filename}, "subfolder": {f.Subfolder}, "type": {f.Type}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url("/view", q), nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, &APIError{Status: resp.StatusCode, Body: "view " + f.Filename}
	}
	return resp.Body, nil
}

// UploadImage stores an input image in ComfyUI (subfolder "flowbench") and returns the value a LoadImage node
// expects. It uploads every time on purpose: ComfyUI's input folder can be emptied behind our back (updates,
// reinstalls, cleanups), and a remembered upload then fails validation with "Invalid image file".
func (c *Client) UploadImage(ctx context.Context, name string, open func() (io.ReadCloser, error)) (string, error) {
	ref := "flowbench/" + name
	f, err := open()
	if err != nil {
		return "", err
	}
	defer f.Close()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("image", name)
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(fw, f); err != nil {
		return "", err
	}
	_ = mw.WriteField("subfolder", "flowbench")
	_ = mw.WriteField("type", "input")
	_ = mw.WriteField("overwrite", "true")
	if err := mw.Close(); err != nil {
		return "", err
	}
	if err := c.do(ctx, http.MethodPost, "/upload/image", nil, &buf, mw.FormDataContentType(), nil); err != nil {
		return "", err
	}
	return ref, nil
}

// Interrupt stops the running prompt (only if it is promptID, when given).
func (c *Client) Interrupt(ctx context.Context, promptID string) error {
	body := map[string]any{}
	if promptID != "" {
		body["prompt_id"] = promptID
	}
	return c.postJSON(ctx, "/interrupt", body, nil)
}

// DeleteQueued removes waiting prompts from the queue.
func (c *Client) DeleteQueued(ctx context.Context, ids ...string) error {
	return c.postJSON(ctx, "/queue", map[string]any{"delete": ids}, nil)
}

// Connected reports whether the websocket to ComfyUI is up.
func (c *Client) Connected() bool {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return c.connected
}

func (c *Client) setConnected(v bool) {
	c.stateMu.Lock()
	c.connected = v
	c.stateMu.Unlock()
}

// Event is one websocket message from ComfyUI.
type Event struct {
	Type string          `json:"type"`
	Data json.RawMessage `json:"data"`
}

// Listen keeps a websocket to ComfyUI open until ctx ends and calls fn for every text event.
// onConnect is called after each (re)connect, so callers can reconcile state they may have missed.
func (c *Client) Listen(ctx context.Context, fn func(Event), onConnect func()) {
	backoff := time.Second
	for ctx.Err() == nil {
		err := c.listenOnce(ctx, fn, onConnect)
		c.setConnected(false)
		if ctx.Err() != nil {
			return
		}
		slog.Warn("ComfyUI websocket closed", "err", err, "retry_in", backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}
}

func (c *Client) listenOnce(ctx context.Context, fn func(Event), onConnect func()) error {
	u := *c.base
	if u.Scheme == "https" {
		u.Scheme = "wss"
	} else {
		u.Scheme = "ws"
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/ws"
	u.RawQuery = url.Values{"clientId": {c.ClientID}}.Encode()
	dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	conn, _, err := websocket.Dial(dialCtx, u.String(), nil)
	cancel()
	if err != nil {
		return err
	}
	defer conn.CloseNow()
	conn.SetReadLimit(64 << 20) // preview images arrive as binary frames
	c.setConnected(true)
	slog.Info("ComfyUI websocket connected", "url", c.base.String())
	if onConnect != nil {
		go onConnect()
	}
	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			return err
		}
		if typ != websocket.MessageText {
			continue
		}
		var ev Event
		if json.Unmarshal(data, &ev) == nil && ev.Type != "" {
			fn(ev)
		}
	}
}
