package server

import (
	"encoding/json"
	"image/color"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/yniverz/flowbench/internal/comfy"
	"github.com/yniverz/flowbench/internal/ollama"
	"github.com/yniverz/flowbench/internal/store"
)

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
				"{\"message\":{\"role\":\"assistant\",\"content\":\"```flowbench\\n{\\\"prompt\\\": \\\"a cat\\\"}\\n```\"},\"done\":false}",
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
	s := New(Config{Title: "t", ProxyKey: testKey, UserHeader: "X-NetBird-User", Admins: map[string]bool{"boss@example.com": true}, Ollama: oc}, c, st)
	h := s.Handler()
	if err := st.WriteWorkflow("w", []byte(`{"1": {"class_type": "CLIPTextEncode", "_meta": {"title": "in:prompt"}, "inputs": {"text": "x"}}}`)); err != nil {
		t.Fatal(err)
	}

	var models []ollama.Model
	json.Unmarshal(call(t, h, "GET", "/api/chat/models", "alice@example.com", nil, "").Body.Bytes(), &models)
	if len(models) != 2 || models[0].Name != "blind:3b" || !models[1].Has("vision") {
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
	if imgs, _ := user["images"].([]any); len(imgs) != 1 || !strings.Contains(user["content"].(string), "attached image 1") {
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
	if !strings.Contains(req["messages"].([]any)[0].(map[string]any)["content"].(string), `Target workflow: "w"`) {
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
