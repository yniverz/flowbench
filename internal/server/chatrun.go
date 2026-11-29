package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/yniverz/flowbench/internal/store"
	"github.com/yniverz/flowbench/internal/workflow"
)

// The prompt chat generates by itself: when an answer contains a ```flowbench block (and auto-generate is on), the
// values are run like a form submission – the result shows up in the chat and is shown to the model with the user's
// next message. A block can also be run again by hand (POST /api/chats/{id}/messages/{n}/run).

const maxChatRuns = 4 // "_count" in a block: several variations at once

var valuesBlockRe = regexp.MustCompile("(?s)```[ \\t]*flowbench[ \\t]*\\r?\\n(.*?)```")
var trailingCommaRe = regexp.MustCompile(`,\s*([}\]])`)

// valuesBlock returns the last ```flowbench block of an answer, or nil.
func valuesBlock(content string) map[string]any {
	m := valuesBlockRe.FindAllStringSubmatch(content, -1)
	if len(m) == 0 {
		return nil
	}
	body := m[len(m)-1][1]
	for _, b := range []string{body, trailingCommaRe.ReplaceAllString(body, "$1")} {
		dec := json.NewDecoder(strings.NewReader(b))
		dec.UseNumber()
		var v map[string]any
		if dec.Decode(&v) == nil && v != nil {
			return v
		}
	}
	return nil
}

// chatRunValues turns a block into form values the workflow accepts: unknown names, seeds and files are dropped,
// numbers are clamped to their range, invalid choices are skipped (the workflow's own value is used instead).
func chatRunValues(wf *workflow.Workflow, block map[string]any) (map[string]any, []string) {
	out := map[string]any{}
	var skipped []string
	for _, in := range wf.Inputs {
		raw, ok := block[in.Name]
		if !ok || raw == nil || in.Kind == "seed" || workflow.IsFileKind(in.Kind) {
			continue
		}
		switch in.Kind {
		case "int", "float":
			f, err := numberOf(raw)
			if err != nil {
				skipped = append(skipped, in.Name)
				continue
			}
			if in.Min != nil {
				f = math.Max(f, *in.Min)
			}
			if in.Max != nil {
				f = math.Min(f, *in.Max)
			}
			if in.Kind == "int" {
				out[in.Name] = int64(math.Round(f))
			} else {
				out[in.Name] = f
			}
		case "bool":
			switch b := raw.(type) {
			case bool:
				out[in.Name] = b
			case string:
				out[in.Name] = b == "true"
			default:
				skipped = append(skipped, in.Name)
			}
		case "select":
			s := fmt.Sprint(raw)
			if len(in.Options) > 0 && !contains(in.Options, s) {
				skipped = append(skipped, in.Name)
				continue
			}
			out[in.Name] = s
		default:
			if s, ok := raw.(string); ok {
				out[in.Name] = s
			} else {
				b, _ := json.Marshal(raw)
				out[in.Name] = string(b)
			}
		}
	}
	return out, skipped
}

func numberOf(v any) (float64, error) {
	switch x := v.(type) {
	case json.Number:
		return x.Float64()
	case float64:
		return x, nil
	case string:
		return strconv.ParseFloat(strings.TrimSpace(x), 64)
	}
	return 0, fmt.Errorf("not a number: %v", v)
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// chatFiles are the files attached in a chat, in the order they were attached.
func chatFiles(msgs []store.ChatMessage) []string {
	var out []string
	seen := map[string]bool{}
	for _, m := range msgs {
		for _, f := range m.Files {
			if !seen[f] {
				seen[f] = true
				out = append(out, f)
			}
		}
	}
	return out
}

// startChatRun runs the values block of an answer. It returns nil runs and no error when there is no block.
// imgs is the image numbering the model saw ("image N"); "_workflow" and "_images" in the block choose workflow and
// pictures, otherwise the chat's (preferred) workflow and the most recent image(s) are used.
func (s *Server) startChatRun(ctx context.Context, data *store.UserData, ch *store.Chat, content string, imgs []convImage) ([]store.Run, error) {
	block := valuesBlock(content)
	if block == nil {
		return nil, nil
	}
	name := ch.Workflow // when the block names none (it should)
	if w, ok := block["_workflow"].(string); ok && strings.TrimSpace(w) != "" {
		name = strings.TrimSpace(w)
	} else if w, ok := block["workflow"].(string); ok && strings.TrimSpace(w) != "" {
		// small models drop the underscore; accept it when it names a workflow rather than a field
		if _, err := s.st.ReadWorkflow(strings.TrimSpace(w)); err == nil {
			name = strings.TrimSpace(w)
		}
	}
	if s.st.WorkflowDisabled(name) {
		return nil, fmt.Errorf("workflow %q is deactivated", name)
	}
	wf, info, err := s.loadWorkflow(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("workflow %q: %w", name, err)
	}
	values, _ := chatRunValues(wf, block)
	req := submitRequest{Workflow: wf.Name, Values: values, Images: map[string]string{}, Count: 1, Chat: ch.ID}
	if n, err := numberOf(block["_count"]); err == nil {
		req.Count = int(math.Max(1, math.Min(maxChatRuns, math.Round(n))))
	}
	for _, in := range wf.Inputs {
		if in.Kind == "seed" {
			req.Random = append(req.Random, in.Name) // a new image every time
		}
	}

	// pictures: the numbers the model chose, else the most recent image for each required image input
	var picks []convImage
	if list, ok := block["_images"].([]any); ok {
		for _, v := range list {
			n, err := numberOf(v)
			if err != nil || int(n) < 1 || int(n) > len(imgs) {
				return nil, fmt.Errorf("there is no image %v in this conversation", v)
			}
			picks = append(picks, imgs[int(n)-1])
		}
		if !explicitWish(block, ch) {
			var originals []convImage
			for k := len(imgs) - 1; k >= 0; k-- {
				if imgs[k].LibID != "" {
					originals = append(originals, imgs[k])
				}
			}
			// edit only originals: a result the user didn't explicitly ask for is replaced by the newest unused original
			used := map[int]bool{}
			for _, p := range picks {
				if p.LibID != "" {
					used[p.N] = true
				}
			}
			for i, p := range picks {
				if p.RunID == "" {
					continue
				}
				for _, o := range originals {
					if !used[o.N] {
						picks[i], used[o.N] = o, true
						break
					}
				}
			}
		}
	} else {
		// the block should say; if it doesn't, the user's own attachments come first (newest first), results after
		required := 0
		for _, in := range wf.Inputs {
			if in.Kind == "image" && !in.Optional {
				required++
			}
		}
		var ordered []convImage
		for k := len(imgs) - 1; k >= 0; k-- {
			if imgs[k].LibID != "" {
				ordered = append(ordered, imgs[k])
			}
		}
		for k := len(imgs) - 1; k >= 0; k-- {
			if imgs[k].RunID != "" {
				ordered = append(ordered, imgs[k])
			}
		}
		if required > len(ordered) {
			required = len(ordered)
		}
		picks = ordered[:required]
	}
	k := 0
	for _, in := range wf.Inputs {
		if in.Kind != "image" {
			continue
		}
		if k < len(picks) {
			id, err := s.chatImageToLibrary(data, picks[k])
			if err != nil {
				return nil, err
			}
			req.Images[in.Name] = id
			k++
		} else if !in.Optional {
			return nil, fmt.Errorf("%q needs an image – attach one in the chat", in.Name)
		}
	}
	// songs: the attached audio files, in order
	var songs []string
	for _, f := range chatFiles(ch.Messages) {
		if im, err := data.Library.Get(f); err == nil && im.Kind == "audio" {
			songs = append(songs, f)
		}
	}
	for _, in := range wf.Inputs {
		if in.Kind != "audio" {
			continue
		}
		if len(songs) > 0 {
			req.Images[in.Name], songs = songs[0], songs[1:]
		} else if !in.Optional {
			return nil, fmt.Errorf("%q needs a song – attach one in the chat", in.Name)
		}
	}
	return s.run.submit(ctx, data, wf, req, info)
}

// chatImageToLibrary returns the library id of a conversation image; a generated result is added to the library
// (set "chat") first, since workflow inputs come from the library.
func (s *Server) chatImageToLibrary(data *store.UserData, c convImage) (string, error) {
	if c.LibID != "" {
		if _, err := data.Library.Get(c.LibID); err != nil {
			return "", fmt.Errorf("image %d was deleted from the library", c.N)
		}
		return c.LibID, nil
	}
	b, err := os.ReadFile(filepath.Join(data.Runs.Dir(c.RunID), c.File))
	if err != nil {
		return "", fmt.Errorf("image %d (a result) is no longer available", c.N)
	}
	im, err := data.Library.Add(c.Name+"-"+c.RunID+"-"+c.File, "chat", b, "run:"+c.RunID)
	if err != nil {
		return "", err
	}
	return im.ID, nil
}

// checkBlock compares an answer's values block with the workflow it names – the facts the workflows declare, no
// routing rules – and returns what doesn't fit ("" when it fits or there is no block).
// A result (generated/edited image) as an image input needs "_why_result" with the user's exact words asking for it.
func (s *Server) checkBlock(ctx context.Context, ch *store.Chat, content string, imgs []convImage) string {
	block := valuesBlock(content)
	if block == nil {
		return ""
	}
	files, _ := s.st.Workflows()
	type info struct {
		name           string
		images, needed int
		inputs         []string
	}
	var all []info
	for _, f := range files {
		if s.st.WorkflowDisabled(f.Name) {
			continue
		}
		wf, _, err := s.loadWorkflow(ctx, f.Name)
		if err != nil || len(wf.Errors) > 0 {
			continue
		}
		in := info{name: wf.Name}
		for _, x := range wf.Inputs {
			if x.Kind == "image" {
				in.images++
				in.inputs = append(in.inputs, x.Name)
				if !x.Optional {
					in.needed++
				}
			}
		}
		all = append(all, in)
	}
	takers := func() string {
		var t []string
		for _, w := range all {
			if w.images > 0 {
				t = append(t, fmt.Sprintf("%q (image inputs: %s)", w.name, strings.Join(w.inputs, ", ")))
			}
		}
		if len(t) == 0 {
			return "none of the workflows takes images"
		}
		return "workflows that take images: " + strings.Join(t, "; ")
	}
	imageList := func() string {
		if len(imgs) == 0 {
			return "there are no images in this conversation"
		}
		var l []string
		for _, c := range imgs {
			who := "attached by the user"
			if c.RunID != "" {
				who = "a result you generated"
			}
			l = append(l, fmt.Sprintf("image %d = %s", c.N, who))
		}
		return strings.Join(l, ", ")
	}
	name, _ := block["_workflow"].(string)
	if name == "" {
		name, _ = block["workflow"].(string)
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return `the block has no "_workflow".`
	}
	var w *info
	for i := range all {
		if all[i].name == name {
			w = &all[i]
		}
	}
	if w == nil {
		var names []string
		for _, x := range all {
			names = append(names, fmt.Sprintf("%q", x.name))
		}
		return fmt.Sprintf("there is no usable workflow named %q (available: %s).", name, strings.Join(names, ", "))
	}
	var picked []int
	if list, ok := block["_images"].([]any); ok {
		for _, v := range list {
			n, err := numberOf(v)
			if err != nil || int(n) < 1 || int(n) > len(imgs) {
				return fmt.Sprintf("\"_images\" lists %v, which is not an image of this conversation (%s).", v, imageList())
			}
			picked = append(picked, int(n))
		}
	}
	switch {
	case w.images == 0 && len(picked) > 0:
		return fmt.Sprintf("%q takes no images, but \"_images\" lists %v. If an image should be used, the workflow must be one that takes images (%s); if not, use [].", w.name, picked, takers())
	case len(picked) < w.needed && len(imgs) > 0:
		return fmt.Sprintf("%q needs %d image(s) for %s, but \"_images\" lists %d (%s).", w.name, w.needed, strings.Join(w.inputs, ", "), len(picked), imageList())
	case len(picked) > w.images:
		return fmt.Sprintf("%q takes only %d image(s) (%s), but \"_images\" lists %d.", w.name, w.images, strings.Join(w.inputs, ", "), len(picked))
	}
	if !explicitWish(block, ch) {
		var originals []string
		for _, c := range imgs {
			if c.LibID != "" {
				originals = append(originals, fmt.Sprintf("image %d", c.N))
			}
		}
		for _, n := range picked {
			if imgs[n-1].RunID == "" {
				continue
			}
			if len(originals) > 0 {
				return fmt.Sprintf("image %d is a result you generated, not an original. Edit only originals (%s) and describe ALL wanted changes, the earlier ones included. Only if the user's last message explicitly asks to work on that result, keep it and add \"_why_result\" with the user's exact words.", n, strings.Join(originals, ", "))
			}
			return fmt.Sprintf("image %d is a result you generated and there is no original from the user. Write new values and generate again instead of editing the result. Only if the user's last message explicitly asks to work on that result, keep it and add \"_why_result\" with the user's exact words.", n)
		}
	}
	return ""
}

// explicitWish reports whether the block's "_why_result" quotes the user's last message – the user explicitly asked to
// work on a generated result. The quote is checked, so the model can't just claim it.
func explicitWish(block map[string]any, ch *store.Chat) bool {
	why, _ := block["_why_result"].(string)
	norm := func(s string) string {
		s = strings.ToLower(strings.NewReplacer("“", "", "”", "", "\"", "", "'", "", "’", "", "„", "").Replace(s))
		return strings.Join(strings.Fields(s), " ")
	}
	why = strings.Trim(norm(why), " .,!?")
	if len([]rune(why)) < 4 {
		return false
	}
	for i := len(ch.Messages) - 1; i >= 0; i-- {
		if ch.Messages[i].Role == "user" {
			return strings.Contains(norm(ch.Messages[i].Content), why)
		}
	}
	return false
}

var numberedQuestion = regexp.MustCompile(`(?m)^\s*(\d+[.)]|[-*•])\s.*\?`)

// asksQuestions reports whether the text before the values block still asks the user several questions – then the
// values are a draft and are not generated automatically.
func asksQuestions(content string) bool {
	before := content
	if i := strings.Index(content, "```"); i >= 0 {
		before = content[:i]
	}
	return len(numberedQuestion.FindAllString(before, -1)) >= 2
}

// chatRunMessage runs the values block of message n again (the "Generate" button).
func (s *Server) chatRunMessage(w http.ResponseWriter, r *http.Request) {
	data := ud(r)
	id := r.PathValue("id")
	if chatBusy(data.ID, id) {
		writeErr(w, http.StatusConflict, errors.New("an answer is still being written"))
		return
	}
	n, err := strconv.Atoi(r.PathValue("n"))
	ch, gerr := data.Chats.Get(id)
	if gerr != nil {
		writeErr(w, http.StatusNotFound, gerr)
		return
	}
	if err != nil || n < 0 || n >= len(ch.Messages) || ch.Messages[n].Role != "assistant" {
		writeErr(w, http.StatusBadRequest, errors.New("no such answer"))
		return
	}
	// the files attached up to that answer count, as when it was written
	upto := *ch
	upto.Messages = ch.Messages[:n+1]
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	imgs, _ := conversationImages(upto.Messages, data)
	runs, err := s.startChatRun(ctx, data, &upto, ch.Messages[n].Content, imgs)
	if err == nil && runs == nil {
		err = errors.New("this answer has no values to generate from")
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	for _, run := range runs {
		ch.Messages[n].Runs = append(ch.Messages[n].Runs, run.ID)
	}
	ch.Messages[n].RunError, ch.Messages[n].RunSkipped = "", ""
	if err := data.Chats.Save(ch); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"runs": runs, "message": ch.Messages[n]})
}
