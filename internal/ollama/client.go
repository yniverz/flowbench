// Package ollama is a small client for the parts of the Ollama API flowbench's prompt chat needs:
// listing models with their capabilities and streaming chat completions.
package ollama

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

// Client talks to one Ollama server.
type Client struct {
	base *url.URL
	http *http.Client

	mu       sync.Mutex
	models   []Model
	modelsAt time.Time
}

// New returns a client for an Ollama base URL such as http://127.0.0.1:11434.
func New(raw string) (*Client, error) {
	u, err := url.Parse(strings.TrimRight(raw, "/"))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("invalid Ollama URL %q", raw)
	}
	// no overall timeout: answers stream for minutes; loading a large model can take a while before the first byte
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = 10 * time.Minute
	return &Client{base: u, http: &http.Client{Transport: tr}}, nil
}

// Model is an installed model.
type Model struct {
	Name         string   `json:"name"`
	Size         int64    `json:"size"`
	Params       string   `json:"params,omitempty"`
	Capabilities []string `json:"capabilities"`
	Default      bool     `json:"default,omitempty"` // the configured default model (FLOWBENCH_OLLAMA_MODEL)
}

// Has reports whether the model has a capability ("vision", "thinking", "tools", "completion").
func (m Model) Has(c string) bool {
	for _, x := range m.Capabilities {
		if x == c {
			return true
		}
	}
	return false
}

func (c *Client) do(ctx context.Context, method, path string, body any) (*http.Response, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base.String()+path, rd)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode >= 300 {
		defer res.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(b, &e) == nil && e.Error != "" {
			return nil, errors.New(e.Error)
		}
		return nil, fmt.Errorf("ollama: %s", res.Status)
	}
	return res, nil
}

// Models lists the installed models with their capabilities (cached for a minute).
func (c *Client) Models(ctx context.Context) ([]Model, error) {
	c.mu.Lock()
	if c.models != nil && time.Since(c.modelsAt) < time.Minute {
		out := c.models
		c.mu.Unlock()
		return out, nil
	}
	c.mu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	res, err := c.do(ctx, http.MethodGet, "/api/tags", nil)
	if err != nil {
		return nil, err
	}
	var tags struct {
		Models []struct {
			Name    string `json:"name"`
			Size    int64  `json:"size"`
			Details struct {
				ParameterSize string `json:"parameter_size"`
			} `json:"details"`
		} `json:"models"`
	}
	err = json.NewDecoder(res.Body).Decode(&tags)
	res.Body.Close()
	if err != nil {
		return nil, err
	}
	out := make([]Model, 0, len(tags.Models))
	for _, t := range tags.Models {
		m := Model{Name: t.Name, Size: t.Size, Params: t.Details.ParameterSize, Capabilities: []string{}}
		if r, err := c.do(ctx, http.MethodPost, "/api/show", map[string]string{"model": t.Name}); err == nil {
			var show struct {
				Capabilities []string `json:"capabilities"`
			}
			if json.NewDecoder(r.Body).Decode(&show) == nil && show.Capabilities != nil {
				m.Capabilities = show.Capabilities
			}
			r.Body.Close()
		}
		if m.Has("embedding") && !m.Has("completion") {
			continue // embedding-only models cannot chat
		}
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	c.mu.Lock()
	c.models, c.modelsAt = out, time.Now()
	c.mu.Unlock()
	return out, nil
}

// Model returns one installed model.
func (c *Client) Model(ctx context.Context, name string) (Model, error) {
	ms, err := c.Models(ctx)
	if err != nil {
		return Model{}, err
	}
	for _, m := range ms {
		if m.Name == name {
			return m, nil
		}
	}
	return Model{}, fmt.Errorf("model %q is not installed on the Ollama server", name)
}

// Message is one chat message. Images are base64-encoded.
type Message struct {
	Role    string   `json:"role"`
	Content string   `json:"content"`
	Images  []string `json:"images,omitempty"`
}

// ChatRequest is a streaming chat completion request.
type ChatRequest struct {
	Model    string    `json:"model"`
	Messages []Message `json:"messages"`
	Think    *bool     `json:"think,omitempty"` // only for models with the "thinking" capability
}

// Chunk is a piece of the streamed answer.
type Chunk struct {
	Thinking string
	Content  string
}

// Usage is what one request cost: Prompt = tokens of the whole prompt (Ollama counts cached ones too, so
// Prompt+Output is how full the context was), Output = tokens written (thinking included).
type Usage struct {
	Prompt int `json:"prompt"`
	Output int `json:"output"`
}

// Chat streams the answer; onChunk is called for every piece. It returns when the answer is complete,
// the context is cancelled or the server fails; the usage is known only when it completed.
func (c *Client) Chat(ctx context.Context, req ChatRequest, onChunk func(Chunk) error) (Usage, error) {
	var use Usage
	body := struct {
		ChatRequest
		Stream bool `json:"stream"`
	}{req, true}
	res, err := c.do(ctx, http.MethodPost, "/api/chat", body)
	if err != nil {
		return use, err
	}
	defer res.Body.Close()
	sc := bufio.NewScanner(res.Body)
	sc.Buffer(make([]byte, 64<<10), 8<<20)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var ev struct {
			Message struct {
				Content  string `json:"content"`
				Thinking string `json:"thinking"`
			} `json:"message"`
			Done        bool   `json:"done"`
			Error       string `json:"error"`
			PromptCount int    `json:"prompt_eval_count"`
			EvalCount   int    `json:"eval_count"`
		}
		if err := json.Unmarshal(line, &ev); err != nil {
			return use, fmt.Errorf("ollama: bad stream line: %w", err)
		}
		if ev.Error != "" {
			return use, errors.New(ev.Error)
		}
		if ev.Message.Content != "" || ev.Message.Thinking != "" {
			if err := onChunk(Chunk{Thinking: ev.Message.Thinking, Content: ev.Message.Content}); err != nil {
				return use, err
			}
		}
		if ev.Done {
			use.Prompt, use.Output = ev.PromptCount, ev.EvalCount
			return use, nil
		}
	}
	if err := sc.Err(); err != nil {
		return use, err
	}
	return use, errors.New("ollama: the answer ended early")
}

// Loaded is a model currently held in memory by the Ollama server.
type Loaded struct {
	Name          string    `json:"name"`
	Size          int64     `json:"size"`      // total memory it takes
	SizeVRAM      int64     `json:"size_vram"` // of that on the GPU; the rest runs on the CPU (much slower)
	ExpiresAt     time.Time `json:"expires_at"`
	ContextLength int       `json:"context_length,omitempty"`
	Params        string    `json:"params,omitempty"`
	Quant         string    `json:"quant,omitempty"`
}

// Status is what the server tells about itself. Ollama reports no GPU totals or load, only its own models.
type Status struct {
	Version string   `json:"version"`
	Loaded  []Loaded `json:"loaded"`
}

// Status returns the server version and the loaded models.
func (c *Client) Status(ctx context.Context) (Status, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var st Status
	res, err := c.do(ctx, http.MethodGet, "/api/version", nil)
	if err != nil {
		return st, err
	}
	var v struct {
		Version string `json:"version"`
	}
	_ = json.NewDecoder(res.Body).Decode(&v)
	res.Body.Close()
	st.Version = v.Version
	res, err = c.do(ctx, http.MethodGet, "/api/ps", nil)
	if err != nil {
		return st, err
	}
	defer res.Body.Close()
	var ps struct {
		Models []struct {
			Name          string    `json:"name"`
			Size          int64     `json:"size"`
			SizeVRAM      int64     `json:"size_vram"`
			ExpiresAt     time.Time `json:"expires_at"`
			ContextLength int       `json:"context_length"`
			Details       struct {
				ParameterSize     string `json:"parameter_size"`
				QuantizationLevel string `json:"quantization_level"`
			} `json:"details"`
		} `json:"models"`
	}
	if err := json.NewDecoder(res.Body).Decode(&ps); err != nil {
		return st, err
	}
	st.Loaded = []Loaded{}
	for _, m := range ps.Models {
		st.Loaded = append(st.Loaded, Loaded{Name: m.Name, Size: m.Size, SizeVRAM: m.SizeVRAM, ExpiresAt: m.ExpiresAt,
			ContextLength: m.ContextLength, Params: m.Details.ParameterSize, Quant: m.Details.QuantizationLevel})
	}
	return st, nil
}
