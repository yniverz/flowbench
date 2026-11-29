package server

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/yniverz/flowbench/internal/ollama"
	"github.com/yniverz/flowbench/internal/store"
	"github.com/yniverz/flowbench/internal/workflow"
)

// The prompt chat: a conversation with a local language model (Ollama) that asks questions about what the user wants
// to make and then writes the values for a workflow's form (prompt, lyrics, sizes, …) in a ```flowbench block.

const (
	chatImageSide = 1024 // images are scaled down before they go to the model
	chatMaxImages = 8    // only the most recent attached images are sent along
)

func (s *Server) chatOn(w http.ResponseWriter) bool {
	if s.cfg.Ollama == nil {
		writeErr(w, http.StatusNotFound, errors.New("the prompt chat is not configured (FLOWBENCH_OLLAMA_URL)"))
		return false
	}
	return true
}

func (s *Server) chatModels(w http.ResponseWriter, r *http.Request) {
	if !s.chatOn(w) {
		return
	}
	ms, err := s.cfg.Ollama.Models(r.Context())
	if err != nil {
		writeErr(w, http.StatusBadGateway, fmt.Errorf("the language model server is unreachable: %w", err))
		return
	}
	writeJSON(w, http.StatusOK, ms)
}

// chatStatus reports the Ollama server's loaded models and their memory (no prompts or chats of anyone).
func (s *Server) chatStatus(w http.ResponseWriter, r *http.Request) {
	if !s.chatOn(w) {
		return
	}
	st, err := s.cfg.Ollama.Status(r.Context())
	if err != nil {
		writeErr(w, http.StatusBadGateway, fmt.Errorf("the language model server is unreachable: %w", err))
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) listChats(w http.ResponseWriter, r *http.Request) {
	if !s.chatOn(w) {
		return
	}
	type item struct {
		store.ChatSummary
		Writing bool `json:"writing"`
	}
	out := []item{}
	for _, c := range ud(r).Chats.List() {
		out = append(out, item{c, chatBusy(ud(r).ID, c.ID)})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) createChat(w http.ResponseWriter, r *http.Request) {
	if !s.chatOn(w) {
		return
	}
	var body struct {
		Model    string `json:"model"`
		Workflow string `json:"workflow"`
	}
	if err := readJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	ch, err := ud(r).Chats.New(body.Model, body.Workflow)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, ch)
}

func (s *Server) getChat(w http.ResponseWriter, r *http.Request) {
	ch, err := ud(r).Chats.Get(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		*store.Chat
		Writing bool `json:"writing"` // an answer is being written – follow it with GET …/live
	}{ch, chatBusy(ud(r).ID, ch.ID)})
}

func (s *Server) updateChat(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Title    *string `json:"title"`
		Model    *string `json:"model"`
		Workflow *string `json:"workflow"`
	}
	if err := readJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	id := r.PathValue("id")
	if chatBusy(ud(r).ID, id) {
		writeErr(w, http.StatusConflict, errors.New("an answer is still being written"))
		return
	}
	ch, err := ud(r).Chats.Get(id)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	if body.Title != nil {
		ch.Title = clip(strings.TrimSpace(*body.Title), 120)
	}
	if body.Model != nil {
		ch.Model = *body.Model
	}
	if body.Workflow != nil {
		ch.Workflow = *body.Workflow
	}
	if err := ud(r).Chats.Save(ch); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, ch)
}

// forkChat starts a new chat with the first {"keep": n} messages; used for "edit message" and "fork from here".
func (s *Server) forkChat(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Keep int `json:"keep"`
	}
	if err := readJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	ch, err := ud(r).Chats.Fork(r.PathValue("id"), body.Keep)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, ch)
}

// rewindChat drops everything after the first {"keep": n} messages; used for "rewind to here" and "retry".
func (s *Server) rewindChat(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Keep int `json:"keep"`
	}
	if err := readJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	id := r.PathValue("id")
	if chatBusy(ud(r).ID, id) {
		writeErr(w, http.StatusConflict, errors.New("an answer is still being written"))
		return
	}
	ch, err := ud(r).Chats.Rewind(id, body.Keep)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, ch)
}

func (s *Server) deleteChat(w http.ResponseWriter, r *http.Request) {
	if v, ok := chatJobs.Load(chatKey(ud(r).ID, r.PathValue("id"))); ok {
		v.(*chatJob).stop()
	}
	if err := ud(r).Chats.Delete(r.PathValue("id")); err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// chatSend adds the user's message, starts the answer as a background job and follows it (see chatjob.go).
func (s *Server) chatSend(w http.ResponseWriter, r *http.Request) {
	if !s.chatOn(w) {
		return
	}
	var body struct {
		Content  string   `json:"content"`
		Files    []string `json:"files"`
		Model    string   `json:"model"`
		Workflow string   `json:"workflow"`
		Think    *bool    `json:"think"`
		Generate *bool    `json:"generate"` // run the values block as soon as the answer is written (default on)
	}
	if err := readJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	data := ud(r)
	id := r.PathValue("id")
	ch, err := data.Chats.Get(id)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	if body.Model != "" {
		ch.Model = body.Model
	}
	// a prompt assistant, not a general chatbot: every conversation is about one workflow's form
	if body.Workflow == "" {
		writeErr(w, http.StatusBadRequest, errors.New("pick the workflow you want to write values for"))
		return
	}
	ch.Workflow = body.Workflow
	model, err := s.cfg.Ollama.Model(r.Context(), ch.Model)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}

	key := chatKey(data.ID, id)
	j, jctx := newChatJob(model.Name)
	j.generate = body.Generate == nil || *body.Generate
	if _, busy := chatJobs.LoadOrStore(key, j); busy {
		j.cancel()
		writeErr(w, http.StatusConflict, errors.New("an answer is still being written"))
		return
	}
	started := false
	defer func() {
		if !started {
			chatJobs.Delete(key)
			j.cancel()
		}
	}()
	// re-read under the reservation, so nothing changed the messages in between
	if ch2, err := data.Chats.Get(id); err == nil {
		ch.Messages, ch.Title = ch2.Messages, ch2.Title
	}

	content := strings.TrimSpace(body.Content)
	files := []string{}
	for _, f := range body.Files {
		if _, err := data.Library.Get(f); err == nil && len(files) < 16 {
			files = append(files, f)
		}
	}
	if content != "" || len(files) > 0 {
		ch.Messages = append(ch.Messages, store.ChatMessage{Role: "user", Content: content, Files: files, At: time.Now().UTC()})
		if ch.Title == "" {
			ch.Title = chatTitle(content, files, data)
		}
	} else if n := len(ch.Messages); n == 0 || ch.Messages[n-1].Role != "user" {
		writeErr(w, http.StatusBadRequest, errors.New("empty message"))
		return
	}
	ch.Updated = time.Now().UTC()
	if err := data.Chats.Save(ch); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}

	msgs := []ollama.Message{{Role: "system", Content: s.chatSystemPrompt(r.Context(), ch.Workflow, j.generate)}}
	msgs = append(msgs, chatHistory(ch.Messages, data, model.Has("vision"))...)
	j.images, _ = conversationImages(ch.Messages, data)
	req := ollama.ChatRequest{Model: model.Name, Messages: msgs}
	if model.Has("thinking") {
		think := body.Think == nil || *body.Think
		req.Think = &think
	}
	started = true
	go s.runChatJob(jctx, key, j, data, ch, req)
	followJob(w, r, j)
}

func chatTitle(content string, files []string, data *store.UserData) string {
	t := strings.Join(strings.Fields(content), " ")
	if t == "" && len(files) > 0 {
		if im, err := data.Library.Get(files[0]); err == nil {
			t = im.Name
		}
	}
	return clip(t, 60)
}

func clip(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return strings.TrimSpace(string(r[:n-1])) + "…"
}

// convImage is an image in the conversation as the model sees it: "image N" – an attachment or a generated result.
// The same numbering decides which images go into a workflow's image inputs ("_images": [N, …]).
type convImage struct {
	N      int
	Msg    int    // the user message it is shown with
	LibID  string // attachment: library id
	RunID  string // result: run and output file
	File   string
	Name   string
	Width  int
	Height int
}

func (c convImage) note() string {
	if c.RunID != "" {
		return fmt.Sprintf("[image %d: result generated from your values, %d×%d]", c.N, c.Width, c.Height)
	}
	return fmt.Sprintf("[image %d: attached %q, %d×%d]", c.N, c.Name, c.Width, c.Height)
}

// chatNotes are the bracketed notes for things that are not images (songs, deleted files, failed/running results).
type chatNote struct {
	Msg  int
	Text string
}

// conversationImages numbers the images in order: with each user message first the results of the answer before it,
// then the images attached to it. Results of the last answer (no user message after it yet) are not shown yet.
func conversationImages(msgs []store.ChatMessage, data *store.UserData) ([]convImage, []chatNote) {
	var imgs []convImage
	var notes []chatNote
	nAudio := 0
	for i, m := range msgs {
		if m.Role != "user" {
			continue
		}
		if i > 0 && msgs[i-1].Role == "assistant" {
			for _, id := range msgs[i-1].Runs {
				run, ok := data.Runs.Get(id)
				switch {
				case !ok:
					notes = append(notes, chatNote{i, "[a result generated from your values was deleted by the user]"})
				case run.Status == store.StatusError || run.Status == store.StatusInterrupted:
					notes = append(notes, chatNote{i, "[the generation from your values failed: " + clip(run.Error, 200) + "]"})
				case run.Active():
					notes = append(notes, chatNote{i, "[the generation from your values was still running when the user wrote this]"})
				default:
					for _, o := range run.Outputs {
						if o.Kind == "audio" {
							notes = append(notes, chatNote{i, "[a song was generated from your values – you cannot hear it; ask how it sounds if the user doesn't say]"})
							break
						}
						if o.Kind == "image" {
							imgs = append(imgs, convImage{N: len(imgs) + 1, Msg: i, RunID: id, File: o.File, Name: run.Workflow, Width: o.Width, Height: o.Height})
							break // the first image of a run is enough
						}
					}
				}
			}
		}
		for _, f := range m.Files {
			im, err := data.Library.Get(f)
			switch {
			case err != nil:
				notes = append(notes, chatNote{i, "[an attached file was deleted from the library]"})
			case im.Kind == "audio":
				nAudio++
				notes = append(notes, chatNote{i, fmt.Sprintf("[attached song %d: %q, %s – you cannot hear it; it can be used as an audio input]", nAudio, im.Name, strings.ToUpper(im.Ext))})
			default:
				imgs = append(imgs, convImage{N: len(imgs) + 1, Msg: i, LibID: im.ID, Name: im.Name, Width: im.Width, Height: im.Height})
			}
		}
	}
	return imgs, notes
}

// chatHistory turns the stored messages into model messages: every image is announced as "image N" in the text of
// the user message it belongs to; vision models also get the most recent chatMaxImages as pictures.
func chatHistory(msgs []store.ChatMessage, data *store.UserData, vision bool) []ollama.Message {
	imgs, notes := conversationImages(msgs, data)
	pics := map[int]string{} // N -> base64, newest first until the budget is used
	for k := len(imgs) - 1; k >= 0 && vision && len(pics) < chatMaxImages; k-- {
		c := imgs[k]
		var b []byte
		var err error
		if c.RunID != "" {
			b, err = data.Runs.ScaledOutput(c.RunID, c.File, chatImageSide)
		} else if im, gerr := data.Library.Get(c.LibID); gerr == nil {
			b, err = data.Library.Scaled(im, chatImageSide)
		} else {
			err = gerr
		}
		if err == nil {
			pics[c.N] = base64.StdEncoding.EncodeToString(b)
		}
	}
	out := make([]ollama.Message, 0, len(msgs))
	for i, m := range msgs {
		if m.Role == "assistant" {
			if m.Content == "" {
				continue // failed or stopped before any text
			}
			out = append(out, ollama.Message{Role: "assistant", Content: m.Content})
			continue
		}
		var lines, images []string
		for _, n := range notes {
			if n.Msg == i {
				lines = append(lines, n.Text)
			}
		}
		for _, c := range imgs {
			if c.Msg != i {
				continue
			}
			note := c.note()
			switch {
			case !vision:
				note = strings.TrimSuffix(note, "]") + " – this model cannot see images; ask the user to describe it if it matters]"
			case pics[c.N] == "":
				note = strings.TrimSuffix(note, "]") + " – not shown to you any more (too many images)]"
			default:
				images = append(images, pics[c.N])
			}
			lines = append(lines, note)
		}
		text := m.Content
		if len(lines) > 0 {
			text = strings.TrimSpace(strings.Join(lines, "\n") + "\n" + text)
		}
		out = append(out, ollama.Message{Role: "user", Content: text, Images: images})
	}
	return out
}

// chatSystemPrompt explains the job and the target workflow's form to the model.
func (s *Server) chatSystemPrompt(ctx context.Context, wfName string, generate bool) string {
	var b strings.Builder
	b.WriteString(`You are the prompt assistant of flowbench, a web app for running ComfyUI workflows (image and music generation).
Your only job: turn the user's rough idea – plus any reference images or songs they attach – into the best possible values
for the form of the target workflow, so the user doesn't have to write long, detailed prompts themselves.
You are not a general chatbot: if the user asks for something unrelated to creating this image/song, say in one sentence
that this assistant only helps with prompts for the selected workflow (their general chat is elsewhere) and steer back.

How to work:
1. Understand first. Unless the user's first message already describes the result in detail or says to just go ahead,
   do NOT write values in your first answer – ask first: 2–5 short, numbered questions, each with a few concrete
   options or examples so the user can answer in a few words. Later, ask again whenever something important is unclear. Think about
   what matters for this kind of output (for images e.g. subject, look, setting, composition, camera, lighting, colours,
   mood, style/medium; for music e.g. genre, mood, tempo, instruments, vocals, structure, lyrics topic and language).
   Don't ask about things the user already told you, and don't drag it out: once the picture is clear, write the values.
   If the user says to just go ahead, fill sensible gaps yourself and say what you chose.
2. Look closely at attached images and use what you see (people, style, colours, composition) – say briefly what you
   take from them. You cannot hear audio: for attached songs you only get the file name, so ask what they like about
   it (genre, tempo, instruments, vocals, the part they like).
3. When you are ready, write the values as ONE fenced code block with the language "flowbench" containing a JSON object,
   e.g.
` + "```flowbench\n{\"prompt\": \"…\"}\n```" + `
   Use only the field names of the workflow you use, valid JSON, numbers as numbers. Fill the creative fields; leave
   out everything that should keep the workflow's default – technical settings in particular (never seeds or files).
   Choosing the workflow: the user's selected one is PREFERRED, not fixed. When the request needs another one from
   the list below – e.g. an image should be changed (→ an editing workflow), a song is wanted (→ a music workflow), a
   larger/sharper version of a result (→ an upscaler) – use that one: add "_workflow": "<exact name>" to the block and
   say in one short sentence which workflow you use and why. Without "_workflow" the preferred one is used.
   Pictures for image inputs: images in this conversation are numbered "image 1", "image 2" … (attachments and
   generated results). Add "_images": [N, …] to say which go into the workflow's image inputs, in the order the
   inputs are listed. Without it the most recent image is used for each required image input.
   Start from the user's idea only: the workflow's built-in example texts are not shown to you and are not the user's.
   %GENERATE%
4. After the block, add one or two sentences on the main choices and offer two or three concrete variations. When the
   user asks for changes, write a complete new block.
5. Results come back to you: the image generated from your last values is attached to the user's next message (you
   cannot hear songs – ask how it sounds). The user may also bring a result from elsewhere with the values used (they
   may have edited them). Compare the result with what they wanted, say briefly what you see that differs, ask if their
   change request is unclear, then write a complete new block – keep what works, change what doesn't.
Answer in the user's language. Write prompts/style descriptions in English (the models understand English best);
lyrics in the language the user wants. Be concise outside the final block.
`)
	gen := "The block only proposes values: the user reviews them and sends them to the form or starts the generation with one click."
	if generate {
		gen = `Writing the block STARTS THE GENERATION right away (with a new random seed) and the result appears in the chat –
   so write it only when you are ready to generate, at most one block per answer. For several variations at once add
   "_count": 2–4. Don't write a block while you are still asking questions.`
	}
	prompt := strings.Replace(b.String(), "%GENERATE%", gen, 1)
	b.Reset()
	b.WriteString(prompt)
	b.WriteString(s.workflowCatalogue(ctx, wfName))
	return b.String()
}

// workflowCatalogue lists every usable workflow: the preferred one in detail, the others compactly, plus prompting
// advice per model family (once, naming the workflows it applies to).
func (s *Server) workflowCatalogue(ctx context.Context, preferred string) string {
	files, _ := s.st.Workflows()
	disabled := s.st.DisabledWorkflows()
	var b strings.Builder
	type hint struct {
		text  string
		names []string
	}
	var hints []*hint
	addHint := func(text, name string) {
		for _, h := range hints {
			if h.text == text {
				h.names = append(h.names, name)
				return
			}
		}
		hints = append(hints, &hint{text, []string{name}})
	}
	var others []string
	var pref *workflow.Workflow
	routes := map[string][]string{} // task -> workflow names
	for _, f := range files {
		if disabled[f.Name] {
			continue
		}
		wf, _, err := s.loadWorkflow(ctx, f.Name)
		if err != nil || len(wf.Errors) > 0 {
			continue
		}
		classes := graphClasses(wf)
		if task := workflowTask(classes, wf); task != "" {
			routes[task] = append(routes[task], fmt.Sprintf("%q", wf.Name))
		}
		for _, h := range modelHints(classes, wf) {
			addHint(h, wf.Name)
		}
		if wf.Name == preferred {
			pref = wf
			continue
		}
		others = append(others, compactWorkflow(wf, classes))
	}
	if len(routes) > 1 {
		b.WriteString("\nWHICH WORKFLOW – decide this before writing the block:\n")
		for _, t := range taskOrder {
			if len(routes[t]) > 0 {
				fmt.Fprintf(&b, "- %s → %s\n", t, strings.Join(routes[t], " or "))
			}
		}
		b.WriteString("If the right one is not the preferred one, put \"_workflow\": \"<exact name>\" in the block.\n")
	}
	b.WriteString("\nWorkflows:\n")
	if pref != nil {
		fmt.Fprintf(&b, "PREFERRED (selected by the user): %q – %s\n", pref.Name, workflowLabel(graphClasses(pref), pref))
		b.WriteString(detailedWorkflow(pref))
	} else {
		fmt.Fprintf(&b, "The selected workflow %q is not available – pick a fitting one from the list.\n", preferred)
	}
	if len(others) > 0 {
		b.WriteString("Other workflows you may use instead (with \"_workflow\"):\n" + strings.Join(others, "\n") + "\n")
	}
	if len(hints) > 0 {
		b.WriteString("\nAbout the models:\n")
		for _, h := range hints {
			fmt.Fprintf(&b, "- [%s] %s\n", strings.Join(h.names, ", "), h.text)
		}
	}
	return b.String()
}

func graphClasses(wf *workflow.Workflow) map[string]bool {
	classes := map[string]bool{}
	for _, n := range wf.Graph {
		if c, ok := n["class_type"].(string); ok {
			classes[c] = true
		}
	}
	return classes
}

func hasClass(classes map[string]bool, sub string) bool {
	for c := range classes {
		if strings.Contains(strings.ToLower(c), strings.ToLower(sub)) {
			return true
		}
	}
	return false
}

// task groups for the routing table at the top of the catalogue
var taskOrder = []string{
	"the user wants a NEW image from a description",
	"the user wants an existing image changed (an attached image or a generated result: add/remove/change something, other clothes, style, background …)",
	"the user wants a bigger / sharper version of an image",
	"the user wants a song or music",
	"the user wants a song based on a given song",
}

func workflowTask(classes map[string]bool, wf *workflow.Workflow) string {
	images, audio := 0, 0
	for _, in := range wf.Inputs {
		switch in.Kind {
		case "image":
			images++
		case "audio":
			audio++
		}
	}
	upscale := hasClass(classes, "SeedVR2") || hasClass(classes, "UpscaleModel")
	music := hasClass(classes, "AceStep") || hasClass(classes, "YuE")
	switch {
	case music && audio > 0:
		return taskOrder[4]
	case music:
		return taskOrder[3]
	case images > 0 && hasClass(classes, "QwenImage"):
		return taskOrder[1]
	case images > 0 && upscale:
		return taskOrder[2]
	case images == 0 && audio == 0 && !music:
		return taskOrder[0]
	}
	return ""
}

// workflowLabel says in a few words what a workflow does.
func workflowLabel(classes map[string]bool, wf *workflow.Workflow) string {
	images, audio := 0, 0
	for _, in := range wf.Inputs {
		switch in.Kind {
		case "image":
			images++
		case "audio":
			audio++
		}
	}
	upscale := hasClass(classes, "SeedVR2") || hasClass(classes, "UpscaleModel")
	switch {
	case hasClass(classes, "AceStep") && audio > 0:
		return "music from a reference song (ACE-Step)"
	case hasClass(classes, "AceStep"):
		return "music / songs (ACE-Step)"
	case hasClass(classes, "YuE") && audio > 0:
		return "song with vocals on the melody of a given song (YuE)"
	case hasClass(classes, "YuE"):
		return "songs with vocals (YuE)"
	case hasClass(classes, "QwenImage") && images > 0:
		return "image editing: changes the given image(s) as instructed (Qwen-Image)"
	case hasClass(classes, "QwenImage") && upscale:
		return "text to image, then upscaled (Qwen-Image)"
	case hasClass(classes, "QwenImage"):
		return "text to image (Qwen-Image)"
	case upscale && images > 0:
		return "upscaler: makes a given image larger and sharper"
	case images > 0:
		return "takes images"
	}
	return "generates from the fields below"
}

func fileInputs(wf *workflow.Workflow) string {
	var f []string
	for _, in := range wf.Inputs {
		if workflow.IsFileKind(in.Kind) {
			f = append(f, fmt.Sprintf("%s (%s%s)", in.Name, in.Kind, map[bool]string{true: ", optional", false: ""}[in.Optional]))
		}
	}
	return strings.Join(f, ", ")
}

func compactWorkflow(wf *workflow.Workflow, classes map[string]bool) string {
	var fields []string
	for _, in := range wf.Inputs {
		if workflow.IsFileKind(in.Kind) || in.Kind == "seed" || technicalInput(in) {
			continue
		}
		fields = append(fields, describeInputShort(in))
	}
	line := fmt.Sprintf("- %q – %s", wf.Name, workflowLabel(classes, wf))
	if fi := fileInputs(wf); fi != "" {
		line += "; image/audio inputs: " + fi
	}
	if len(fields) > 0 {
		line += "; fields: " + strings.Join(fields, "; ")
	}
	return line
}

func detailedWorkflow(wf *workflow.Workflow) string {
	var b strings.Builder
	var fields, tech []string
	hasNegative, cfgOne := false, false
	for _, in := range wf.Inputs {
		if workflow.IsFileKind(in.Kind) || in.Kind == "seed" {
			continue
		}
		if strings.Contains(strings.ToLower(in.Name), "neg") {
			hasNegative = true
		}
		if strings.EqualFold(in.Name, "cfg") && fmt.Sprint(in.Default) == "1" {
			cfgOne = true
		}
		if technicalInput(in) {
			tech = append(tech, "  - "+describeInput(in))
		} else {
			fields = append(fields, "  - "+describeInput(in))
		}
	}
	if len(fields) == 0 {
		b.WriteString("  It has no creative fields to fill.\n")
	} else {
		b.WriteString("  Creative fields – fill these (name – type – what it sets – default for numbers/choices):\n" + strings.Join(fields, "\n") + "\n")
	}
	if len(tech) > 0 {
		b.WriteString("  Technical settings – leave them out unless the user explicitly asks to change one:\n" + strings.Join(tech, "\n") + "\n")
	}
	if fi := fileInputs(wf); fi != "" {
		b.WriteString("  Image/audio inputs: " + fi + "\n")
	}
	switch {
	case hasNegative && cfgOne:
		b.WriteString("  Its negative prompt field has no effect (CFG is 1) – leave it out and never raise CFG for it.\n")
	case hasNegative:
		b.WriteString("  Negative prompt: short, concrete things to avoid – not a long generic list.\n")
	default:
		b.WriteString("  No negative prompt field – describe what you want, not what you don't.\n")
	}
	return b.String()
}

var technicalName = regexp.MustCompile(`(?i)^(cfg|guidance|steps?|steps?_.*|.*_steps|sampler.*|scheduler|denoise|shift|turbo|seedvr2|scale|upscale.*|color|lora.*|.*model.*|batch.*|temperature|top_[pk]|.*penalty.*|.*_tokens)$`)

// technicalInput reports whether a field is a sampler/model setting the assistant should leave alone. A workflow can
// still expose a creative number (e.g. "strength" of a variation) – those are not matched here.
func technicalInput(in workflow.Input) bool {
	if in.Kind == "bool" || technicalName.MatchString(in.Name) {
		return true
	}
	for _, t := range in.Targets {
		if technicalName.MatchString(t.Field) && !strings.EqualFold(in.Name, "strength") {
			return true
		}
	}
	for _, o := range in.Options {
		if l := strings.ToLower(o); strings.HasSuffix(l, ".safetensors") || strings.HasSuffix(l, ".gguf") || strings.HasSuffix(l, ".pth") || strings.HasSuffix(l, ".ckpt") {
			return true
		}
	}
	return false
}

// describeInputShort is the one-line form used in the catalogue of other workflows.
func describeInputShort(in workflow.Input) string {
	switch in.Kind {
	case "textarea", "text":
		return in.Name + " (text)"
	case "int", "float":
		r := ""
		if in.Min != nil && in.Max != nil {
			r = fmt.Sprintf(" %g–%g", *in.Min, *in.Max)
		}
		if in.Default != nil {
			r += fmt.Sprintf(", default %v", in.Default)
		}
		return in.Name + " (number" + r + ")"
	case "select":
		opts := in.Options
		if len(opts) > 8 {
			opts = opts[:8]
		}
		return in.Name + " (one of " + strings.Join(opts, "/") + ")"
	}
	return in.Name + " (" + in.Kind + ")"
}

func describeInput(in workflow.Input) string {
	parts := []string{in.Name}
	kind := in.Kind
	switch in.Kind {
	case "textarea":
		kind = "long text"
	case "int", "float":
		if in.Min != nil && in.Max != nil {
			kind = fmt.Sprintf("%s %g–%g", map[string]string{"int": "integer", "float": "number"}[in.Kind], *in.Min, *in.Max)
		} else {
			kind = map[string]string{"int": "integer", "float": "number"}[in.Kind]
		}
	case "select":
		opts := in.Options
		more := ""
		if len(opts) > 25 {
			opts, more = opts[:25], fmt.Sprintf(", … (%d more)", len(in.Options)-25)
		}
		kind = "one of: " + strings.Join(opts, ", ") + more
	case "bool":
		kind = "true/false"
	}
	parts = append(parts, kind)
	var targets []string
	for _, t := range in.Targets {
		targets = append(targets, t.Class+"."+t.Field)
	}
	sort.Strings(targets)
	if len(targets) > 0 {
		parts = append(parts, "sets "+strings.Join(targets, ", "))
	}
	// defaults only for numbers and choices (sizes, lengths, keys …): a text field's default is the workflow author's
	// example prompt – shown to the model it gets mistaken for the user's own prompt
	if in.Default != nil && in.Kind != "textarea" && in.Kind != "text" {
		v := fmt.Sprint(in.Default)
		if utf8.RuneCountInString(v) > 100 {
			v = clip(v, 100)
		}
		parts = append(parts, fmt.Sprintf("default: %q", v))
	}
	if in.Tooltip != "" {
		parts = append(parts, "("+clip(in.Tooltip, 160)+")")
	}
	return strings.Join(parts, " – ")
}

// modelHints adds prompting advice for model families recognised from the workflow's node types.
func modelHints(classes map[string]bool, wf *workflow.Workflow) []string {
	has := func(sub string) bool { return hasClass(classes, sub) }
	images := 0
	for _, in := range wf.Inputs {
		if in.Kind == "image" {
			images++
		}
	}
	var h []string
	switch {
	case has("AceStep"):
		h = append(h, `ACE-Step (music generation): The style/tags field is a comma-separated description: genre and subgenre, mood,
  key instruments, vocal type and gender (or "instrumental"), tempo feel, era, production/mix character – about 8–20 tags.
  Lyrics: section tags in square brackets on their own lines ([Intro], [Verse], [Pre-Chorus], [Chorus], [Bridge], [Outro],
  [Instrumental]), short singable lines, a chorus that repeats; for an instrumental write only "[Instrumental]".
  Make the song length (seconds) fit the lyrics (roughly 2–3 s per sung line plus intro/outro); set bpm, key and time
  signature to match the genre if those fields exist.`)
		if has("ReferenceTimbre") || has("LoadAudio") {
			h = append(h, `The workflow also takes a reference clip: the result follows that clip's sound and course strongly, so the style text
  should describe the target style and the lyrics; ask what should change compared with the clip.`)
		}
	case has("YuE"):
		h = append(h, `YuE (songs with vocals): The style field is a short comma-separated description: genre, mood,
  instruments, vocal type and gender, tempo feel. Lyrics in sections marked [verse], [chorus], [bridge], [outro] on their
  own lines; keep lines short. Song length should fit the lyrics.`)
		if has("SheetSage") {
			h = append(h, `It covers the melody of an attached song: the new song keeps that melody, so lyrics should fit its phrasing.`)
		}
	case has("SeedVR2") || has("UpscaleModel"):
		if len(wf.Inputs) > 0 && has("QwenImage") {
			h = append(h, `The image is generated and then upscaled; describe the image as for Qwen-Image below.`)
		} else {
			h = append(h, `Upscaler: hardly anything to describe – choose the image (with "_images").`)
		}
	}
	if has("QwenImage") {
		if images > 0 {
			h = append(h, `Qwen-Image editing: the prompt is an instruction that says what to change in the input image(s) and what to
  keep (identity, pose, background …). In the prompt, refer to its inputs in their order as "image 1", "image 2" … (the
  first image input is "image 1" there, whatever its number in this conversation).
  Be specific about the result: new clothing, setting, style, lighting, expression, text.`)
		} else {
			h = append(h, `Qwen-Image (text to image): It understands long natural-language descriptions far better than tag lists:
  write flowing English sentences (about 80–200 words) covering the subject and its details, action/pose, setting and
  background, composition and camera (shot type, angle, lens), lighting, colours, mood and the style or medium
  (photo, illustration, 3D …). Text that should appear in the image goes in double quotes, with where it appears.
  Width/height (if present) should match the composition (e.g. portrait vs. landscape) and stay within the allowed range.`)
		}
	}
	return h
}
