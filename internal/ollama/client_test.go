package ollama

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// fake is an Ollama server with some models that answers a chat with its own name.
func fake(t *testing.T, name string, models ...string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/tags", func(w http.ResponseWriter, _ *http.Request) {
		var l []map[string]any
		for _, m := range models {
			l = append(l, map[string]any{"name": m})
		}
		json.NewEncoder(w).Encode(map[string]any{"models": l})
	})
	mux.HandleFunc("POST /api/show", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"capabilities":["completion"]}`)
	})
	mux.HandleFunc("GET /api/version", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `{"version":"1"}`) })
	mux.HandleFunc("GET /api/ps", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"models":[{"name":%q}]}`, models[0])
	})
	mux.HandleFunc("POST /api/chat", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"message":{"content":%q},"done":true}`+"\n", name)
	})
	s := httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return s
}

func names(ms []Model) string {
	var n []string
	for _, m := range ms {
		n = append(n, m.Name)
	}
	return strings.Join(n, " ")
}

func answeredBy(t *testing.T, c *Client, model string) string {
	t.Helper()
	got := ""
	if _, err := c.Chat(context.Background(), ChatRequest{Model: model}, func(k Chunk) error { got += k.Content; return nil }); err != nil {
		t.Fatalf("%s: %v", model, err)
	}
	return got
}

func TestSeveralServers(t *testing.T) {
	a, b := fake(t, "A", "big", "both"), fake(t, "B", "small", "both")
	c, err := New(a.URL + ", " + b.URL + "/,")
	if err != nil {
		t.Fatal(err)
	}
	ms, err := c.Models(context.Background())
	if err != nil || names(ms) != "big both small" {
		t.Fatalf("models = %q, %v", names(ms), err)
	}
	for model, want := range map[string]string{"big": "A", "small": "B", "both": "A"} {
		if got := answeredBy(t, c, model); got != want {
			t.Errorf("%s was answered by %s, want %s", model, got, want)
		}
	}
	st, err := c.Status(context.Background())
	if err != nil || len(st.Loaded) != 2 || st.Version != "1" {
		t.Errorf("status = %+v, %v", st, err)
	}
}

func TestServerDown(t *testing.T) {
	a, b := fake(t, "A", "big"), fake(t, "B", "small")
	a.Close()
	c, _ := New(a.URL + "," + b.URL)
	ms, err := c.Models(context.Background())
	if err != nil || names(ms) != "small" {
		t.Fatalf("models = %q, %v", names(ms), err)
	}
	if got := answeredBy(t, c, "small"); got != "B" {
		t.Errorf("answered by %q", got)
	}
	if _, err := c.Chat(context.Background(), ChatRequest{Model: "big"}, func(Chunk) error { return nil }); err == nil {
		t.Error("a model on a server that is down must fail")
	}
	if st, err := c.Status(context.Background()); err != nil || len(st.Loaded) != 1 {
		t.Errorf("status = %+v, %v", st, err)
	}
	b.Close()
	c, _ = New(a.URL + "," + b.URL)
	if _, err := c.Models(context.Background()); err == nil {
		t.Error("no server answers: want an error")
	}
	if _, err := c.Status(context.Background()); err == nil {
		t.Error("no server answers: want a status error")
	}
}

func TestNewRejects(t *testing.T) {
	for _, bad := range []string{"", " , ", "ollama:11434", "http://ok:1,ftp://x"} {
		if _, err := New(bad); err == nil {
			t.Errorf("New(%q) must fail", bad)
		}
	}
}
