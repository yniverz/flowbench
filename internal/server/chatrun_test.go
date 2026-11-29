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

	"github.com/yniverz/flowbench/internal/comfy"
	"github.com/yniverz/flowbench/internal/ollama"
	"github.com/yniverz/flowbench/internal/store"
	"github.com/yniverz/flowbench/internal/workflow"
)

func TestValuesBlock(t *testing.T) {
	text := "Sure.\n```flowbench\n{\"prompt\": \"old\"}\n```\nor better:\n```flowbench\n{\"prompt\": \"a cat\", \"width\": 1344,}\n```\nDone."
	v := valuesBlock(text)
	if v == nil || v["prompt"] != "a cat" {
		t.Fatalf("block: %v", v)
	}
	if valuesBlock("just a question?") != nil || valuesBlock("```json\n{\"prompt\":1}\n```") != nil {
		t.Fatal("found a block where there is none")
	}
	min, max := 256.0, 2048.0
	wf := &workflow.Workflow{Inputs: []workflow.Input{
		{Name: "prompt", Kind: "textarea"}, {Name: "width", Kind: "int", Min: &min, Max: &max},
		{Name: "seed", Kind: "seed"}, {Name: "sampler", Kind: "select", Options: []string{"euler"}}, {Name: "ref", Kind: "image"},
	}}
	got, skipped := chatRunValues(wf, map[string]any{"prompt": "p", "width": json.Number("4000"), "seed": json.Number("1"),
		"sampler": "dpm", "ref": "x", "nope": "y"})
	if got["prompt"] != "p" || got["width"] != int64(2048) || len(got) != 2 || len(skipped) != 1 || skipped[0] != "sampler" {
		t.Fatalf("values %v skipped %v", got, skipped)
	}
}

// fakeComfy accepts prompts and records them.
func fakeComfy(t *testing.T) (*httptest.Server, func() []map[string]any) {
	var mu sync.Mutex
	var prompts []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/prompt":
			var b map[string]any
			json.NewDecoder(r.Body).Decode(&b)
			mu.Lock()
			prompts = append(prompts, b["prompt"].(map[string]any))
			n := len(prompts)
			mu.Unlock()
			io.WriteString(w, `{"prompt_id":"p`+string(rune('0'+n))+`","number":1}`)
		case "/upload/image":
			io.WriteString(w, `{"name":"x.png","subfolder":"flowbench","type":"input"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, func() []map[string]any { mu.Lock(); defer mu.Unlock(); return prompts }
}

func TestChatGeneratesItself(t *testing.T) {
	fo, _ := fakeOllama(t) // answers with a ```flowbench {"prompt": "a cat"} block
	fc, prompts := fakeComfy(t)
	st, _ := store.Open(t.TempDir(), "", store.UserIDFor("boss@example.com"))
	st.WriteWorkflow("w", []byte(`{"1": {"class_type": "CLIPTextEncode", "_meta": {"title": "in:prompt"}, "inputs": {"text": "x"}},
		"2": {"class_type": "SaveImage", "inputs": {"images": ["1", 0], "filename_prefix": "f"}}}`))
	c, _ := comfy.New(fc.URL)
	oc, _ := ollama.New(fo.URL)
	s := New(Config{Title: "t", ProxyKey: testKey, UserHeader: "X-NetBird-User", Ollama: oc}, c, st)
	h := s.Handler()
	var ch store.Chat
	json.Unmarshal(call(t, h, "POST", "/api/chats", "alice@example.com", strings.NewReader(`{"model":"seer:9b","workflow":"w"}`), "application/json").Body.Bytes(), &ch)

	// auto-generate on (default): the answer's block becomes a run, linked both ways
	call(t, h, "POST", "/api/chats/"+ch.ID+"/messages", "alice@example.com", strings.NewReader(`{"content":"a cat","model":"seer:9b","workflow":"w"}`), "application/json")
	json.Unmarshal(call(t, h, "GET", "/api/chats/"+ch.ID, "alice@example.com", nil, "").Body.Bytes(), &ch)
	ans := ch.Messages[1]
	if len(ans.Runs) != 1 || ans.RunError != "" {
		t.Fatalf("answer runs %v error %q", ans.Runs, ans.RunError)
	}
	ps := prompts()
	if len(ps) != 1 || ps[0]["1"].(map[string]any)["inputs"].(map[string]any)["text"] != "a cat" {
		t.Fatalf("prompt sent to ComfyUI: %v", ps)
	}
	var run store.Run
	json.Unmarshal(call(t, h, "GET", "/api/runs/"+ans.Runs[0], "alice@example.com", nil, "").Body.Bytes(), &run)
	if run.Chat != ch.ID || run.Workflow != "w" {
		t.Fatalf("run: %+v", run)
	}

	// auto-generate off: no run; the Generate button runs it by hand
	call(t, h, "POST", "/api/chats/"+ch.ID+"/messages", "alice@example.com", strings.NewReader(`{"content":"again","model":"seer:9b","workflow":"w","generate":false}`), "application/json")
	json.Unmarshal(call(t, h, "GET", "/api/chats/"+ch.ID, "alice@example.com", nil, "").Body.Bytes(), &ch)
	if len(ch.Messages[3].Runs) != 0 || len(prompts()) != 1 {
		t.Fatalf("generated although auto-generate was off: %v", ch.Messages[3].Runs)
	}
	rec := call(t, h, "POST", "/api/chats/"+ch.ID+"/messages/3/run", "alice@example.com", nil, "")
	json.Unmarshal(call(t, h, "GET", "/api/chats/"+ch.ID, "alice@example.com", nil, "").Body.Bytes(), &ch)
	if rec.Code != 200 || len(ch.Messages[3].Runs) != 1 || len(prompts()) != 2 {
		t.Fatalf("generate button: %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, h, "POST", "/api/chats/"+ch.ID+"/messages/2/run", "alice@example.com", nil, ""); rec.Code != 400 {
		t.Fatalf("ran a user message: %d", rec.Code)
	}
	if rec := call(t, h, "POST", "/api/chats/"+ch.ID+"/messages/3/run", "bob@example.com", nil, ""); rec.Code == 200 {
		t.Fatal("bob ran alice's chat")
	}
}

func TestResultGoesBackToTheModel(t *testing.T) {
	st, _ := store.Open(t.TempDir(), "", store.UserIDFor("boss@example.com"))
	u, _ := st.User(store.UserIDFor("alice@example.com"))
	id := "20261129-120000-abcdef"
	u.Runs.Create(&store.Run{ID: id, Workflow: "w", Status: store.StatusQueued})
	png := pngBytes(t, color.RGBA{9, 9, 9, 255})
	o, err := u.Runs.WriteOutput(id, 1, "9", "out.png", png)
	if err != nil {
		t.Fatal(err)
	}
	u.Runs.Update(id, true, func(r *store.Run) { r.Status = store.StatusDone; r.Outputs = []store.Output{o} })
	msgs := []store.ChatMessage{
		{Role: "user", Content: "a cat"},
		{Role: "assistant", Content: "```flowbench\n{\"prompt\":\"a cat\"}\n```", Runs: []string{id}},
		{Role: "user", Content: "darker please"},
	}
	h := chatHistory(msgs, u, true)
	last := h[len(h)-1]
	if len(last.Images) != 1 || !strings.Contains(last.Content, "[image 1: result generated from your values") || !strings.HasSuffix(last.Content, "darker please") {
		t.Fatalf("last user message: %q, %d images", last.Content, len(last.Images))
	}
	if len(h[0].Images) != 0 {
		t.Fatal("result attached to the wrong message")
	}
	// without vision: only a note
	h = chatHistory(msgs, u, false)
	if len(h[len(h)-1].Images) != 0 || !strings.Contains(h[len(h)-1].Content, "cannot see images") {
		t.Fatalf("no-vision note: %q", h[len(h)-1].Content)
	}
}

func TestSystemPromptHasNoExamplePrompt(t *testing.T) {
	st, _ := store.Open(t.TempDir(), "", "local")
	st.WriteWorkflow("w", []byte(`{"1": {"class_type": "CLIPTextEncode", "_meta": {"title": "in:prompt"}, "inputs": {"text": "A misty alpine lake at sunrise"}},
		"2": {"class_type": "EmptyLatentImage", "_meta": {"title": "in:width"}, "inputs": {"width": 1328, "height": 1328, "batch_size": 1}}}`))
	c, _ := comfy.New("http://127.0.0.1:1")
	s := New(Config{Title: "t"}, c, st)
	p := s.chatSystemPrompt(context.Background(), "w", true)
	if strings.Contains(p, "misty alpine") {
		t.Fatal("the workflow's example prompt leaked into the system prompt")
	}
	if !strings.Contains(p, `default: "1328"`) {
		t.Fatalf("numeric default missing:\n%s", p)
	}
}

func TestChatSwitchesWorkflowAndPicksImages(t *testing.T) {
	fc, prompts := fakeComfy(t)
	st, _ := store.Open(t.TempDir(), "", store.UserIDFor("boss@example.com"))
	st.WriteWorkflow("t2i", []byte(`{"1": {"class_type": "CLIPTextEncode", "_meta": {"title": "in:prompt"}, "inputs": {"text": "x"}},
		"2": {"class_type": "SaveImage", "inputs": {"images": ["1", 0]}}}`))
	st.WriteWorkflow("edit", []byte(`{"1": {"class_type": "LoadImage", "_meta": {"title": "in:image"}, "inputs": {"image": "a.png"}},
		"2": {"class_type": "CLIPTextEncode", "_meta": {"title": "in:prompt"}, "inputs": {"text": "x"}},
		"3": {"class_type": "SaveImage", "inputs": {"images": ["1", 0]}}}`))
	c, _ := comfy.New(fc.URL)
	s := New(Config{Title: "t"}, c, st)
	u, _ := st.User(store.LocalUserID)

	// image 1 = an attachment, image 2 = a result of the first answer
	att, err := u.Library.Add("photo.png", "", pngBytes(t, color.RGBA{1, 2, 3, 255}), "")
	if err != nil {
		t.Fatal(err)
	}
	runID := "20261129-120000-abcdef"
	u.Runs.Create(&store.Run{ID: runID, Workflow: "t2i", Status: store.StatusQueued})
	o, _ := u.Runs.WriteOutput(runID, 1, "2", "out.png", pngBytes(t, color.RGBA{200, 0, 0, 255}))
	u.Runs.Update(runID, true, func(r *store.Run) { r.Status = store.StatusDone; r.Outputs = []store.Output{o} })
	ch := &store.Chat{ID: "20261129-120100-abcdef", Workflow: "t2i", Messages: []store.ChatMessage{
		{Role: "user", Content: "like this", Files: []string{att.ID}},
		{Role: "assistant", Content: "```flowbench\n{\"prompt\":\"a cat\"}\n```", Runs: []string{runID}},
		{Role: "user", Content: "put a hat on the cat in the result"},
	}}
	imgs, _ := conversationImages(ch.Messages, u)
	if len(imgs) != 2 || imgs[0].LibID != att.ID || imgs[1].RunID != runID {
		t.Fatalf("numbering: %+v", imgs)
	}
	// the model switches to the edit workflow and picks the result (image 2)
	answer := "Switching to edit.\n```flowbench\n{\"_workflow\": \"edit\", \"_images\": [2], \"_why_result\": \"the cat in the result\", \"prompt\": \"add a hat\"}\n```"
	runs, err := s.startChatRun(context.Background(), u, ch, answer, imgs)
	if err != nil || len(runs) != 1 || runs[0].Workflow != "edit" {
		t.Fatalf("runs %+v err %v", runs, err)
	}
	libID := runs[0].Images["image"]
	im, err := u.Library.Get(libID)
	if err != nil || im.Source != "run:"+runID || im.Set != "chat" {
		t.Fatalf("input image: %+v %v", im, err)
	}
	if p := prompts(); p[len(p)-1]["2"].(map[string]any)["inputs"].(map[string]any)["text"] != "add a hat" {
		t.Fatalf("prompt: %v", p[len(p)-1])
	}
	// without _images the user's own attachment is used, not the newer result; a wrong number is refused; unknown workflows too
	runs, _ = s.startChatRun(context.Background(), u, ch, "```flowbench\n{\"_workflow\": \"edit\", \"prompt\": \"x\"}\n```", imgs)
	if runs[0].Images["image"] != att.ID {
		t.Fatal("fallback should be the user's attachment, not the generated result")
	}
	if _, err := s.startChatRun(context.Background(), u, ch, "```flowbench\n{\"_workflow\": \"edit\", \"_images\": [7]}\n```", imgs); err == nil {
		t.Fatal("image 7 does not exist")
	}
	if _, err := s.startChatRun(context.Background(), u, ch, "```flowbench\n{\"_workflow\": \"nope\"}\n```", imgs); err == nil {
		t.Fatal("unknown workflow accepted")
	}
	// the catalogue offers the other workflow
	p := s.workflowCatalogue(context.Background(), "t2i")
	if !strings.Contains(p, `SELECTED by the user: "t2i"`) || !strings.Contains(p, `- "edit"`) || !strings.Contains(p, "image (image)") {
		t.Fatalf("catalogue:\n%s", p)
	}
}

func TestNoWorkflowRules(t *testing.T) {
	// without "_workflow" the selected workflow runs – flowbench has no built-in routing rules
	fo, _ := fakeOllama(t) // answers with a block that names no workflow
	fc, _ := fakeComfy(t)
	st, _ := store.Open(t.TempDir(), "", store.UserIDFor("boss@example.com"))
	st.WriteWorkflow("t2i", []byte(`{"1": {"class_type": "TextEncodeQwenImage21", "_meta": {"title": "in:prompt"}, "inputs": {"text": "x"}},
		"2": {"class_type": "SaveImage", "inputs": {"images": ["1", 0]}}}`))
	st.WriteWorkflow("edit", []byte(`{"1": {"class_type": "LoadImage", "_meta": {"title": "in:image"}, "inputs": {"image": "a.png"}},
		"2": {"class_type": "TextEncodeQwenImage21", "_meta": {"title": "in:prompt"}, "inputs": {"text": "x"}},
		"3": {"class_type": "SaveImage", "inputs": {"images": ["1", 0]}}}`))
	c, _ := comfy.New(fc.URL)
	oc, _ := ollama.New(fo.URL)
	s := New(Config{Title: "t", ProxyKey: testKey, UserHeader: "X-NetBird-User", Ollama: oc}, c, st)
	h := s.Handler()
	img := upload(t, h, "alice@example.com", pngBytes(t, color.RGBA{5, 6, 7, 255}))
	var ch store.Chat
	json.Unmarshal(call(t, h, "POST", "/api/chats", "alice@example.com", strings.NewReader(`{"model":"seer:9b","workflow":"t2i"}`), "application/json").Body.Bytes(), &ch)
	call(t, h, "POST", "/api/chats/"+ch.ID+"/messages", "alice@example.com",
		strings.NewReader(`{"content":"change this","files":["`+img+`"],"model":"seer:9b","workflow":"t2i"}`), "application/json")
	json.Unmarshal(call(t, h, "GET", "/api/chats/"+ch.ID, "alice@example.com", nil, "").Body.Bytes(), &ch)
	var run store.Run
	json.Unmarshal(call(t, h, "GET", "/api/runs/"+ch.Messages[1].Runs[0], "alice@example.com", nil, "").Body.Bytes(), &run)
	if run.Workflow != "t2i" {
		t.Fatalf("run workflow %q", run.Workflow)
	}
	p := s.chatSystemPrompt(context.Background(), "t2i", true)
	if !strings.Contains(p, "EDIT ONLY ORIGINALS") || !strings.Contains(p, `"_why_result"`) {
		t.Fatal("no rule about editing only originals")
	}
	if strings.Contains(p, "WHICH WORKFLOW") || !strings.Contains(p, `"_workflow": "<exact name>"`) || !strings.Contains(p, `SELECTED by the user: "t2i"`) {
		t.Fatalf("system prompt:\n%s", p)
	}
}

func TestAsksQuestions(t *testing.T) {
	asking := "A few questions:\n\n1. **Fabric:** Do you want it red?\n2. **Pose:** Standing or sitting?\n\n```flowbench\n{\"prompt\":\"x\"}\n```"
	if !asksQuestions(asking) {
		t.Fatal("numbered questions before the block not detected")
	}
	done := "Here you go:\n```flowbench\n{\"prompt\":\"x\"}\n```\nVariations:\n1. Want snow?\n2. Or night?"
	if asksQuestions(done) {
		t.Fatal("variation questions after the block must not hold back the generation")
	}
	if asksQuestions("Is this what you want?\n```flowbench\n{}\n```") {
		t.Fatal("a single question is not a question round")
	}
}

// scriptedOllama answers each chat request with the next scripted text and records the requests.
func scriptedOllama(t *testing.T, answers ...string) (*httptest.Server, func() []map[string]any) {
	var mu sync.Mutex
	var reqs []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tags":
			io.WriteString(w, `{"models":[{"name":"m:9b","size":1}]}`)
		case "/api/show":
			io.WriteString(w, `{"capabilities":["completion","vision"]}`)
		case "/api/chat":
			var req map[string]any
			json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			reqs = append(reqs, req)
			a := answers[min(len(reqs), len(answers))-1]
			mu.Unlock()
			b, _ := json.Marshal(a)
			io.WriteString(w, `{"message":{"content":`+string(b)+`},"done":false}`+"\n"+`{"message":{"content":""},"done":true,"prompt_eval_count":100,"eval_count":20}`+"\n")
		}
	}))
	t.Cleanup(srv.Close)
	return srv, func() []map[string]any { mu.Lock(); defer mu.Unlock(); return reqs }
}

func TestWrongBlockIsCorrected(t *testing.T) {
	wrong := "Here.\n```flowbench\n{\"_workflow\": \"t2i\", \"_images\": [1], \"prompt\": \"a hat\"}\n```"
	right := "Editing your photo.\n```flowbench\n{\"_workflow\": \"edit\", \"_images\": [1], \"prompt\": \"add a hat\"}\n```"
	fo, reqs := scriptedOllama(t, wrong, right)
	fc, _ := fakeComfy(t)
	st, _ := store.Open(t.TempDir(), "", store.UserIDFor("boss@example.com"))
	st.WriteWorkflow("t2i", []byte(`{"1": {"class_type": "TextEncodeQwenImage21", "_meta": {"title": "in:prompt"}, "inputs": {"text": "x"}},
		"2": {"class_type": "SaveImage", "inputs": {"images": ["1", 0]}}}`))
	st.WriteWorkflow("edit", []byte(`{"1": {"class_type": "LoadImage", "_meta": {"title": "in:image"}, "inputs": {"image": "a.png"}},
		"2": {"class_type": "TextEncodeQwenImage21", "_meta": {"title": "in:prompt"}, "inputs": {"text": "x"}},
		"3": {"class_type": "SaveImage", "inputs": {"images": ["1", 0]}}}`))
	c, _ := comfy.New(fc.URL)
	oc, _ := ollama.New(fo.URL)
	s := New(Config{Title: "t", ProxyKey: testKey, UserHeader: "X-NetBird-User", Ollama: oc}, c, st)
	h := s.Handler()
	img := upload(t, h, "alice@example.com", pngBytes(t, color.RGBA{5, 6, 7, 255}))
	var ch store.Chat
	json.Unmarshal(call(t, h, "POST", "/api/chats", "alice@example.com", strings.NewReader(`{"model":"m:9b","workflow":"t2i"}`), "application/json").Body.Bytes(), &ch)
	rec := call(t, h, "POST", "/api/chats/"+ch.ID+"/messages", "alice@example.com",
		strings.NewReader(`{"content":"put a hat on it","files":["`+img+`"],"model":"m:9b","workflow":"t2i"}`), "application/json")
	if !strings.Contains(rec.Body.String(), `"type":"reset"`) {
		t.Fatalf("no correction round: %s", rec.Body)
	}
	r := reqs()
	if len(r) != 2 {
		t.Fatalf("%d requests to the model", len(r))
	}
	msgs := r[1]["messages"].([]any)
	note := msgs[len(msgs)-1].(map[string]any)["content"].(string)
	if msgs[len(msgs)-1].(map[string]any)["role"] != "system" || len(msgs) != len(r[0]["messages"].([]any))+1 {
		t.Fatalf("the correction must be the conversation plus one note (no draft): %d vs %d messages", len(msgs), len(r[0]["messages"].([]any)))
	}
	if !strings.Contains(note, `"t2i" takes no images`) || !strings.Contains(note, `"edit" (image inputs: image)`) {
		t.Fatalf("correction note: %s", note)
	}
	json.Unmarshal(call(t, h, "GET", "/api/chats/"+ch.ID, "alice@example.com", nil, "").Body.Bytes(), &ch)
	if len(ch.Messages) != 2 || !strings.HasPrefix(ch.Messages[1].Content, "Editing your photo") {
		t.Fatalf("stored answer: %+v", ch.Messages)
	}
	if ch.Messages[1].Tokens != 240 || ch.Messages[1].Context != 120 {
		t.Fatalf("tokens %d context %d, want 240 (both attempts) and 120 (the last one)", ch.Messages[1].Tokens, ch.Messages[1].Context)
	}
	var run store.Run
	json.Unmarshal(call(t, h, "GET", "/api/runs/"+ch.Messages[1].Runs[0], "alice@example.com", nil, "").Body.Bytes(), &run)
	if run.Workflow != "edit" || run.Images["image"] != img {
		t.Fatalf("run %q %v", run.Workflow, run.Images)
	}
}

func TestOriginalsOnly(t *testing.T) {
	block := func(imgs, why string) string {
		w := ""
		if why != "" {
			w = `, "_why_result": "` + why + `"`
		}
		return "```flowbench\n{\"_workflow\": \"edit\", \"_images\": " + imgs + w + ", \"prompt\": \"hat and scarf\"}\n```"
	}
	for _, tc := range []struct {
		name     string
		userMsg  string
		answers  []string
		requests int
		wantOrig bool
	}{
		{"model switches to the original after the reminder", "now also a scarf", []string{block("[2]", ""), block("[1]", "")}, 2, true},
		{"model insists without the user's words → original anyway", "now also a scarf", []string{block("[2]", "")}, 3, true},
		{"user asked for the result → kept", "take this one and also add a scarf", []string{block("[2]", "take this one")}, 1, false},
		{"made-up quote doesn't count", "now also a scarf", []string{block("[2]", "use the result please")}, 3, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fo, reqs := scriptedOllama(t, tc.answers...)
			fc, _ := fakeComfy(t)
			st, _ := store.Open(t.TempDir(), "", store.UserIDFor("boss@example.com"))
			st.WriteWorkflow("edit", []byte(`{"1": {"class_type": "LoadImage", "_meta": {"title": "in:image"}, "inputs": {"image": "a.png"}},
				"2": {"class_type": "TextEncodeQwenImage21", "_meta": {"title": "in:prompt"}, "inputs": {"text": "x"}},
				"3": {"class_type": "SaveImage", "inputs": {"images": ["1", 0]}}}`))
			c, _ := comfy.New(fc.URL)
			oc, _ := ollama.New(fo.URL)
			s := New(Config{Title: "t", ProxyKey: testKey, UserHeader: "X-NetBird-User", Ollama: oc}, c, st)
			h := s.Handler()
			img := upload(t, h, "alice@example.com", pngBytes(t, color.RGBA{5, 6, 7, 255}))
			u, _ := st.User(store.UserIDFor("alice@example.com"))
			// earlier round: the original was edited once (the result is image 2)
			runID := "20261130-100000-abcdef"
			u.Runs.Create(&store.Run{ID: runID, Workflow: "edit", Status: store.StatusQueued})
			o, _ := u.Runs.WriteOutput(runID, 1, "3", "out.png", pngBytes(t, color.RGBA{200, 0, 0, 255}))
			u.Runs.Update(runID, true, func(r *store.Run) { r.Status = store.StatusDone; r.Outputs = []store.Output{o} })
			ch, _ := u.Chats.New("m:9b", "edit")
			ch.Messages = []store.ChatMessage{
				{Role: "user", Content: "add a hat", Files: []string{img}},
				{Role: "assistant", Content: block("[1]", ""), Runs: []string{runID}},
			}
			u.Chats.Save(ch)
			body, _ := json.Marshal(map[string]any{"content": tc.userMsg, "model": "m:9b", "workflow": "edit"})
			call(t, h, "POST", "/api/chats/"+ch.ID+"/messages", "alice@example.com", strings.NewReader(string(body)), "application/json")
			r := reqs()
			if len(r) != tc.requests {
				t.Fatalf("%d model requests, want %d", len(r), tc.requests)
			}
			if len(r) > 1 {
				msgs := r[1]["messages"].([]any)
				if note := msgs[len(msgs)-1].(map[string]any)["content"].(string); !strings.Contains(note, "Edit only originals (image 1)") {
					t.Fatalf("reminder: %s", note)
				}
			}
			got, _ := u.Chats.Get(ch.ID)
			run, _ := u.Runs.Get(got.Messages[3].Runs[0])
			if isOrig := run.Images["image"] == img; isOrig != tc.wantOrig {
				t.Fatalf("input is the original: %v, want %v", isOrig, tc.wantOrig)
			}
		})
	}
}
