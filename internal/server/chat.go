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

// chatHistory turns the stored messages into model messages. Attached files are described in the text (so the model
// knows names and order); images go along as pictures for vision models, the most recent chatMaxImages only.
func chatHistory(msgs []store.ChatMessage, data *store.UserData, vision bool) []ollama.Message {
	out := make([]ollama.Message, 0, len(msgs))
	budget := chatMaxImages
	imgs := make([][]string, len(msgs))
	for i := len(msgs) - 1; i >= 0 && vision; i-- {
		for _, f := range msgs[i].Files {
			if budget == 0 {
				break
			}
			im, err := data.Library.Get(f)
			if err != nil || im.Kind == "audio" {
				continue
			}
			if b, err := data.Library.Scaled(im, chatImageSide); err == nil {
				imgs[i] = append(imgs[i], base64.StdEncoding.EncodeToString(b))
				budget--
			}
		}
	}
	// results of runs an answer started go with the next user message (as pictures for vision models)
	type result struct {
		note string
		img  string
	}
	results := make([][]result, len(msgs))
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		if m.Role != "assistant" || i+1 >= len(msgs) {
			continue
		}
		for _, id := range m.Runs {
			run, ok := data.Runs.Get(id)
			switch {
			case !ok:
				results[i+1] = append(results[i+1], result{note: "[a result generated from your values was deleted by the user]"})
			case run.Status == store.StatusError || run.Status == store.StatusInterrupted:
				results[i+1] = append(results[i+1], result{note: "[the generation from your values failed: " + clip(run.Error, 200) + "]"})
			case run.Active():
				results[i+1] = append(results[i+1], result{note: "[the generation from your values was still running when the user wrote this]"})
			default:
				for _, o := range run.Outputs {
					if o.Kind == "audio" {
						results[i+1] = append(results[i+1], result{note: "[a song was generated from your values – you cannot hear it; ask how it sounds if the user doesn't say]"})
						break
					}
					if o.Kind != "image" {
						continue
					}
					r := result{note: fmt.Sprintf("[result generated from your values: %d×%d", o.Width, o.Height)}
					if vision && budget > 0 {
						if b, err := data.Runs.ScaledOutput(id, o.File, chatImageSide); err == nil {
							r.img = base64.StdEncoding.EncodeToString(b)
							budget--
						}
					}
					results[i+1] = append(results[i+1], r)
					break // the first image of a run is enough
				}
			}
		}
	}
	nImage, nAudio := 0, 0
	for i, m := range msgs {
		if m.Role == "assistant" {
			if m.Content == "" {
				continue // failed or stopped before any text
			}
			out = append(out, ollama.Message{Role: "assistant", Content: m.Content})
			continue
		}
		var notes []string
		var resImgs []string
		for _, r := range results[i] {
			if r.img != "" {
				nImage++
				notes = append(notes, r.note+fmt.Sprintf(", attached as image %d]", nImage))
				resImgs = append(resImgs, r.img)
			} else if strings.HasSuffix(r.note, "]") {
				notes = append(notes, r.note)
			} else {
				notes = append(notes, r.note+" – not shown to you]")
			}
		}
		for _, f := range m.Files {
			im, err := data.Library.Get(f)
			if err != nil {
				notes = append(notes, "[an attached file was deleted from the library]")
				continue
			}
			if im.Kind == "audio" {
				nAudio++
				notes = append(notes, fmt.Sprintf("[attached song %d: %q, %s – you cannot hear it; it can be used as the workflow's audio input]", nAudio, im.Name, strings.ToUpper(im.Ext)))
				continue
			}
			nImage++
			switch {
			case !vision:
				notes = append(notes, fmt.Sprintf("[attached image %d: %q, %d×%d – this model cannot see images, ask the user to describe it]", nImage, im.Name, im.Width, im.Height))
			default:
				notes = append(notes, fmt.Sprintf("[attached image %d: %q, %d×%d]", nImage, im.Name, im.Width, im.Height))
			}
		}
		text := m.Content
		if len(notes) > 0 {
			text = strings.TrimSpace(strings.Join(notes, "\n") + "\n" + text)
		}
		out = append(out, ollama.Message{Role: "user", Content: text, Images: append(resImgs, imgs[i]...)})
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
   Use only the field names listed below, valid JSON, numbers as numbers. Fill the creative fields; leave out
   everything that should keep the workflow's default – technical settings in particular (never seeds or files).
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
	if wfName == "" {
		b.WriteString("\nNo target workflow is selected. Help with the idea and write a general detailed English prompt in the block as {\"prompt\": \"…\"}; suggest that the user picks the workflow they want to use.\n")
		return b.String()
	}
	wf, _, err := s.loadWorkflow(ctx, wfName)
	if err != nil {
		fmt.Fprintf(&b, "\nThe target workflow %q could not be loaded (%v). Write a general detailed English prompt as {\"prompt\": \"…\"}.\n", wfName, err)
		return b.String()
	}
	fmt.Fprintf(&b, "\nTarget workflow: %q\n", wf.Name)
	classes := map[string]bool{}
	for _, n := range wf.Graph {
		if c, ok := n["class_type"].(string); ok {
			classes[c] = true
		}
	}
	var fields, tech, files []string
	hasNegative, cfgOne := false, false
	for _, in := range wf.Inputs {
		if workflow.IsFileKind(in.Kind) {
			f := fmt.Sprintf("- %s (%s%s)", in.Name, in.Kind, map[bool]string{true: ", optional", false: ""}[in.Optional])
			files = append(files, f)
			continue
		}
		if in.Kind == "seed" {
			continue
		}
		if strings.Contains(strings.ToLower(in.Name), "neg") {
			hasNegative = true
		}
		if strings.EqualFold(in.Name, "cfg") && fmt.Sprint(in.Default) == "1" {
			cfgOne = true
		}
		if technicalInput(in) {
			tech = append(tech, "- "+describeInput(in))
		} else {
			fields = append(fields, "- "+describeInput(in))
		}
	}
	if len(fields) == 0 {
		b.WriteString("This workflow has no creative fields to fill – explain that to the user.\n")
	} else {
		b.WriteString("Creative fields – fill these (name – type – what it sets – workflow default for numbers/choices):\n" + strings.Join(fields, "\n") + "\n")
	}
	if len(tech) > 0 {
		b.WriteString("Technical settings – leave them out of the block (they are tuned for this workflow) unless the user explicitly asks to change one:\n" + strings.Join(tech, "\n") + "\n")
	}
	if len(files) > 0 {
		b.WriteString("File inputs (filled from the files attached in this chat, in the order they were attached, when the user sends your values to the form):\n" + strings.Join(files, "\n") + "\n")
	}
	if hasNegative && cfgOne {
		b.WriteString("There is a negative prompt field, but CFG is 1, so it has no effect – leave it out (never raise CFG for it); put everything into the positive description.\n")
	} else if hasNegative {
		b.WriteString("There is a negative prompt field: fill it with short, concrete things to avoid (e.g. artefacts, unwanted objects, styles) – not a long generic list.\n")
	} else {
		b.WriteString("There is no negative prompt field in this workflow – don't write one; put everything into the positive description (describe what you want, not what you don't).\n")
	}
	b.WriteString(modelHints(classes, wf))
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
func modelHints(classes map[string]bool, wf *workflow.Workflow) string {
	has := func(sub string) bool {
		for c := range classes {
			if strings.Contains(strings.ToLower(c), strings.ToLower(sub)) {
				return true
			}
		}
		return false
	}
	images := 0
	for _, in := range wf.Inputs {
		if in.Kind == "image" {
			images++
		}
	}
	var h []string
	switch {
	case has("AceStep"):
		h = append(h, `This is ACE-Step (music generation). The style/tags field is a comma-separated description: genre and subgenre, mood,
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
		h = append(h, `This is YuE (song generation with vocals). The style field is a short comma-separated description: genre, mood,
  instruments, vocal type and gender, tempo feel. Lyrics in sections marked [verse], [chorus], [bridge], [outro] on their
  own lines; keep lines short. Song length should fit the lyrics.`)
		if has("SheetSage") {
			h = append(h, `It covers the melody of an attached song: the new song keeps that melody, so lyrics should fit its phrasing.`)
		}
	case has("SeedVR2") || has("UpscaleModel"):
		if len(wf.Inputs) > 0 && has("QwenImage") {
			h = append(h, `The image is generated and then upscaled; describe the image as for Qwen-Image below.`)
		} else {
			h = append(h, `This is an upscaler: it has hardly anything to describe. Help choose the image and settings.`)
		}
	}
	if has("QwenImage") {
		if images > 0 {
			h = append(h, `This is Qwen-Image editing: the prompt is an instruction that says what to change in the input image(s) and what to
  keep (identity, pose, background …). Refer to the inputs as "image 1", "image 2" … in the order of the file inputs above.
  Be specific about the result: new clothing, setting, style, lighting, expression, text.`)
		} else {
			h = append(h, `This is Qwen-Image (text to image). It understands long natural-language descriptions far better than tag lists:
  write flowing English sentences (about 80–200 words) covering the subject and its details, action/pose, setting and
  background, composition and camera (shot type, angle, lens), lighting, colours, mood and the style or medium
  (photo, illustration, 3D …). Text that should appear in the image goes in double quotes, with where it appears.
  Width/height (if present) should match the composition (e.g. portrait vs. landscape) and stay within the allowed range.`)
		}
	}
	if len(h) == 0 {
		return ""
	}
	return "\nAbout the model in this workflow:\n- " + strings.Join(h, "\n- ") + "\n"
}
