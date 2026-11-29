package server

import (
	"context"
	"encoding/json"
	"image/color"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yniverz/flowbench/internal/comfy"
	"github.com/yniverz/flowbench/internal/ollama"
	"github.com/yniverz/flowbench/internal/store"
)

// blockFor answers like a well-behaved model: a values block for the workflow the system prompt says the user selected.
func blockFor(req map[string]any) string {
	sys, _ := req["messages"].([]any)[0].(map[string]any)["content"].(string)
	name := ""
	if i := strings.Index(sys, `SELECTED by the user: "`); i >= 0 {
		rest := sys[i+len(`SELECTED by the user: "`):]
		name = rest[:strings.Index(rest, `"`)]
	}
	b, _ := json.Marshal("```flowbench\n{\"_workflow\": \"" + name + "\", \"_images\": [], \"prompt\": \"a cat\"}\n```")
	return string(b)
}

// fakeOllama answers /api/tags, /api/show and a streamed /api/chat, and records the last chat request.
func fakeOllama(t *testing.T) (*httptest.Server, func() map[string]any) {
	var mu sync.Mutex
	var last map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tags":
			io.WriteString(w, `{"models":[{"name":"seer:9b","size":6,"details":{"parameter_size":"9B"}},{"name":"blind:3b","size":2}]}`)
		case "/api/show":
			var b map[string]string
			json.NewDecoder(r.Body).Decode(&b)
			if b["model"] == "seer:9b" {
				io.WriteString(w, `{"capabilities":["completion","vision","thinking"]}`)
			} else {
				io.WriteString(w, `{"capabilities":["completion"]}`)
			}
		case "/api/version":
			io.WriteString(w, `{"version":"0.40.16"}`)
		case "/api/ps":
			io.WriteString(w, `{"models":[{"name":"seer:9b","size":100,"size_vram":75,"expires_at":"2026-11-29T23:00:00Z","context_length":32768,"details":{"parameter_size":"9.7B","quantization_level":"Q4_K_M"}}]}`)
		case "/api/chat":
			var req map[string]any
			json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			last = req
			mu.Unlock()
			for _, l := range []string{
				`{"message":{"role":"assistant","content":"","thinking":"hmm"},"done":false}`,
				`{"message":{"role":"assistant","content":"Here you go:\n"},"done":false}`,
				"{\"message\":{\"role\":\"assistant\",\"content\":" + blockFor(req) + "},\"done\":false}",
				`{"message":{"role":"assistant","content":""},"done":true}`,
			} {
				io.WriteString(w, l+"\n")
				w.(http.Flusher).Flush()
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, func() map[string]any { mu.Lock(); defer mu.Unlock(); return last }
}

func TestChat(t *testing.T) {
	fo, lastReq := fakeOllama(t)
	st, err := store.Open(t.TempDir(), "", store.UserIDFor("boss@example.com"))
	if err != nil {
		t.Fatal(err)
	}
	c, _ := comfy.New("http://127.0.0.1:1")
	oc, _ := ollama.New(fo.URL)
	s := New(Config{Title: "t", ProxyKey: testKey, UserHeader: "X-NetBird-User", Admins: map[string]bool{"boss@example.com": true}, Ollama: oc, ChatModel: "blind:3b"}, c, st)
	h := s.Handler()
	if err := st.WriteWorkflow("w", []byte(`{"1": {"class_type": "CLIPTextEncode", "_meta": {"title": "in:prompt"}, "inputs": {"text": "x"}}}`)); err != nil {
		t.Fatal(err)
	}

	var models []ollama.Model
	json.Unmarshal(call(t, h, "GET", "/api/chat/models", "alice@example.com", nil, "").Body.Bytes(), &models)
	if len(models) != 2 || models[0].Name != "blind:3b" || !models[1].Has("vision") || !models[0].Default || models[1].Default {
		t.Fatalf("models: %+v", models)
	}
	var ost ollama.Status
	json.Unmarshal(call(t, h, "GET", "/api/chat/status", "alice@example.com", nil, "").Body.Bytes(), &ost)
	if ost.Version != "0.40.16" || len(ost.Loaded) != 1 || ost.Loaded[0].SizeVRAM != 75 || ost.Loaded[0].Quant != "Q4_K_M" {
		t.Fatalf("status: %+v", ost)
	}
	img := upload(t, h, "alice@example.com", pngBytes(t, color.RGBA{1, 2, 3, 255}))

	rec := call(t, h, "POST", "/api/chats", "alice@example.com", strings.NewReader(`{"model":"seer:9b","workflow":"w"}`), "application/json")
	var ch store.Chat
	json.Unmarshal(rec.Body.Bytes(), &ch)
	if ch.ID == "" {
		t.Fatalf("create: %s", rec.Body)
	}
	rec = call(t, h, "POST", "/api/chats/"+ch.ID+"/messages", "alice@example.com",
		strings.NewReader(`{"content":"a cat like this","files":["`+img+`"],"model":"seer:9b","workflow":"w","think":true}`), "application/json")
	lines := strings.Split(strings.TrimSpace(rec.Body.String()), "\n")
	if rec.Code != 200 || !strings.Contains(lines[len(lines)-1], `"type":"done"`) {
		t.Fatalf("send: %d %s", rec.Code, rec.Body)
	}
	req := lastReq()
	msgs := req["messages"].([]any)
	if req["think"] != true || len(msgs) != 2 || msgs[0].(map[string]any)["role"] != "system" {
		t.Fatalf("request to ollama: %v", req)
	}
	user := msgs[1].(map[string]any)
	if imgs, _ := user["images"].([]any); len(imgs) != 1 || !strings.Contains(user["content"].(string), "[image 1: attached") {
		t.Fatalf("image not sent: %v", user["content"])
	}

	// stored, private, and a model without vision gets no images and no think flag
	json.Unmarshal(call(t, h, "GET", "/api/chats/"+ch.ID, "alice@example.com", nil, "").Body.Bytes(), &ch)
	if len(ch.Messages) != 2 || ch.Messages[1].Thinking != "hmm" || !strings.Contains(ch.Messages[1].Content, `"a cat"`) || ch.Title != "a cat like this" {
		t.Fatalf("stored chat: %+v", ch)
	}
	if rec := call(t, h, "GET", "/api/chats/"+ch.ID, "bob@example.com", nil, ""); rec.Code != 404 {
		t.Fatalf("bob read alice's chat: %d", rec.Code)
	}
	call(t, h, "POST", "/api/chats/"+ch.ID+"/messages", "alice@example.com", strings.NewReader(`{"content":"more","model":"blind:3b","workflow":"w"}`), "application/json")
	req = lastReq()
	if _, ok := req["think"]; ok {
		t.Fatal("think sent to a model without thinking")
	}
	for _, m := range req["messages"].([]any) {
		if _, ok := m.(map[string]any)["images"]; ok {
			t.Fatal("images sent to a model without vision")
		}
	}
	var sum []store.ChatSummary
	json.Unmarshal(call(t, h, "GET", "/api/chats", "alice@example.com", nil, "").Body.Bytes(), &sum)
	if !strings.Contains(req["messages"].([]any)[0].(map[string]any)["content"].(string), `SELECTED by the user: "w"`) {
		t.Fatal("system prompt without the target workflow")
	}
	if rec := call(t, h, "POST", "/api/chats/"+ch.ID+"/messages", "alice@example.com", strings.NewReader(`{"content":"x","model":"blind:3b","workflow":""}`), "application/json"); rec.Code != 400 {
		t.Fatalf("message without a workflow: %d", rec.Code)
	}
	if len(sum) != 1 || sum[0].Messages != 4 {
		t.Fatalf("list: %+v", sum)
	}
	// fork keeps the original, rewind cuts the chat
	var fork store.Chat
	json.Unmarshal(call(t, h, "POST", "/api/chats/"+ch.ID+"/fork", "alice@example.com", strings.NewReader(`{"keep":1}`), "application/json").Body.Bytes(), &fork)
	if fork.ID == "" || fork.ID == ch.ID || len(fork.Messages) != 1 || fork.ForkOf != ch.ID || fork.Messages[0].Content != "a cat like this" {
		t.Fatalf("fork: %+v", fork)
	}
	if rec := call(t, h, "POST", "/api/chats/"+ch.ID+"/fork", "bob@example.com", strings.NewReader(`{"keep":1}`), "application/json"); rec.Code == 200 {
		t.Fatal("bob forked alice's chat")
	}
	var cut store.Chat
	json.Unmarshal(call(t, h, "POST", "/api/chats/"+ch.ID+"/rewind", "alice@example.com", strings.NewReader(`{"keep":2}`), "application/json").Body.Bytes(), &cut)
	if len(cut.Messages) != 2 {
		t.Fatalf("rewind: %d messages", len(cut.Messages))
	}
	if rec := call(t, h, "POST", "/api/chats/"+ch.ID+"/rewind", "alice@example.com", strings.NewReader(`{"keep":9}`), "application/json"); rec.Code != 400 {
		t.Fatalf("rewind past the end: %d", rec.Code)
	}
	if rec := call(t, h, "DELETE", "/api/chats/"+ch.ID, "alice@example.com", nil, ""); rec.Code != 200 {
		t.Fatalf("delete: %d", rec.Code)
	}
}

// slowOllama streams one token per tick until told to finish, so a test can leave and come back mid-answer.
func slowOllama(t *testing.T, finish <-chan struct{}) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tags":
			io.WriteString(w, `{"models":[{"name":"m:1b","size":1}]}`)
		case "/api/show":
			io.WriteString(w, `{"capabilities":["completion"]}`)
		case "/api/chat":
			for {
				select {
				case <-finish:
					io.WriteString(w, `{"message":{"content":" end"},"done":true}`+"\n")
					return
				case <-r.Context().Done():
					return
				case <-time.After(20 * time.Millisecond):
					io.WriteString(w, `{"message":{"content":"x"},"done":false}`+"\n")
					w.(http.Flusher).Flush()
				}
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestChatAnswerSurvivesLeaving(t *testing.T) {
	finish := make(chan struct{})
	fo := slowOllama(t, finish)
	st, _ := store.Open(t.TempDir(), "", store.UserIDFor("boss@example.com"))
	st.WriteWorkflow("w", []byte(`{"1": {"class_type": "CLIPTextEncode", "_meta": {"title": "in:prompt"}, "inputs": {"text": "x"}}}`))
	c, _ := comfy.New("http://127.0.0.1:1")
	oc, _ := ollama.New(fo.URL)
	s := New(Config{Title: "t", ProxyKey: testKey, UserHeader: "X-NetBird-User", Ollama: oc}, c, st)
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	h := s.Handler()

	var ch store.Chat
	json.Unmarshal(call(t, h, "POST", "/api/chats", "alice@example.com", strings.NewReader(`{"model":"m:1b","workflow":"w"}`), "application/json").Body.Bytes(), &ch)
	do := func(ctx context.Context, method, path, body string) *http.Response {
		req, _ := http.NewRequestWithContext(ctx, method, srv.URL+path, strings.NewReader(body))
		req.Header.Set("X-Flowbench-Key", testKey)
		req.Header.Set("X-Flowbench", "1")
		req.Header.Set("X-NetBird-User", "alice@example.com")
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	// send, read a little, then leave (like closing the tab)
	ctx, leave := context.WithCancel(context.Background())
	res := do(ctx, "POST", "/api/chats/"+ch.ID+"/messages", `{"content":"hi","model":"m:1b","workflow":"w"}`)
	buf := make([]byte, 64)
	res.Body.Read(buf)
	leave()
	res.Body.Close()
	time.Sleep(150 * time.Millisecond)

	// still writing; another tab attaches and gets the text so far
	var got struct {
		Writing bool `json:"writing"`
	}
	json.Unmarshal(call(t, h, "GET", "/api/chats/"+ch.ID, "alice@example.com", nil, "").Body.Bytes(), &got)
	if !got.Writing {
		t.Fatal("the answer stopped when the browser left")
	}
	if rec := call(t, h, "POST", "/api/chats/"+ch.ID+"/rewind", "alice@example.com", strings.NewReader(`{"keep":0}`), "application/json"); rec.Code != 409 {
		t.Fatalf("rewind while writing: %d", rec.Code)
	}
	live := do(context.Background(), "GET", "/api/chats/"+ch.ID+"/live", "")
	defer live.Body.Close()
	dec := json.NewDecoder(live.Body)
	var snap struct {
		Type    string `json:"type"`
		Content string `json:"content"`
	}
	if err := dec.Decode(&snap); err != nil || snap.Type != "snapshot" || !strings.Contains(snap.Content, "x") {
		t.Fatalf("snapshot: %+v %v", snap, err)
	}
	close(finish)
	var ev struct {
		Type string `json:"type"`
	}
	for dec.Decode(&ev) == nil && ev.Type != "done" {
	}
	if ev.Type != "done" {
		t.Fatalf("last event %q", ev.Type)
	}
	var final store.Chat
	json.Unmarshal(call(t, h, "GET", "/api/chats/"+ch.ID, "alice@example.com", nil, "").Body.Bytes(), &final)
	if len(final.Messages) != 2 || !strings.HasSuffix(final.Messages[1].Content, "end") || final.Messages[1].Error != "" {
		t.Fatalf("saved answer: %+v", final.Messages)
	}
	if rec := call(t, h, "GET", "/api/chats/"+ch.ID+"/live", "alice@example.com", nil, ""); rec.Code != 204 {
		t.Fatalf("live after done: %d", rec.Code)
	}
}

func TestChatStop(t *testing.T) {
	fo := slowOllama(t, make(chan struct{})) // never finishes by itself
	st, _ := store.Open(t.TempDir(), "", store.UserIDFor("boss@example.com"))
	st.WriteWorkflow("w", []byte(`{"1": {"class_type": "CLIPTextEncode", "_meta": {"title": "in:prompt"}, "inputs": {"text": "x"}}}`))
	c, _ := comfy.New("http://127.0.0.1:1")
	oc, _ := ollama.New(fo.URL)
	s := New(Config{Title: "t", ProxyKey: testKey, UserHeader: "X-NetBird-User", Ollama: oc}, c, st)
	h := s.Handler()
	var ch store.Chat
	json.Unmarshal(call(t, h, "POST", "/api/chats", "alice@example.com", strings.NewReader(`{"model":"m:1b","workflow":"w"}`), "application/json").Body.Bytes(), &ch)
	done := make(chan string)
	go func() {
		rec := call(t, h, "POST", "/api/chats/"+ch.ID+"/messages", "alice@example.com", strings.NewReader(`{"content":"hi","model":"m:1b","workflow":"w"}`), "application/json")
		done <- rec.Body.String()
	}()
	time.Sleep(150 * time.Millisecond)
	call(t, h, "POST", "/api/chats/"+ch.ID+"/stop", "alice@example.com", nil, "")
	select {
	case body := <-done:
		if !strings.Contains(body, `"type":"error"`) || !strings.Contains(body, "stopped") {
			t.Fatalf("stream end: %s", body[max(0, len(body)-200):])
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stop did not end the answer")
	}
	var final store.Chat
	json.Unmarshal(call(t, h, "GET", "/api/chats/"+ch.ID, "alice@example.com", nil, "").Body.Bytes(), &final)
	if len(final.Messages) != 2 || final.Messages[1].Error != "stopped" || !strings.Contains(final.Messages[1].Content, "x") {
		t.Fatalf("stopped answer: %+v", final.Messages)
	}
}
