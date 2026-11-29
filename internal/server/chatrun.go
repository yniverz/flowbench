package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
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
func (s *Server) startChatRun(ctx context.Context, data *store.UserData, ch *store.Chat, content string) ([]store.Run, error) {
	block := valuesBlock(content)
	if block == nil {
		return nil, nil
	}
	if s.st.WorkflowDisabled(ch.Workflow) {
		return nil, fmt.Errorf("workflow %q is deactivated", ch.Workflow)
	}
	wf, info, err := s.loadWorkflow(ctx, ch.Workflow)
	if err != nil {
		return nil, err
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
	// attached files fill the file inputs of the same kind, in order
	files := chatFiles(ch.Messages)
	used := map[string]bool{}
	for _, in := range wf.Inputs {
		if !workflow.IsFileKind(in.Kind) {
			continue
		}
		for _, f := range files {
			if im, err := data.Library.Get(f); err == nil && im.Kind == in.Kind && !used[f] {
				req.Images[in.Name], used[f] = f, true
				break
			}
		}
		if req.Images[in.Name] == "" && !in.Optional {
			return nil, fmt.Errorf("%q needs an %s – attach one in the chat", in.Name, in.Kind)
		}
	}
	return s.run.submit(ctx, data, wf, req, info)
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
	runs, err := s.startChatRun(ctx, data, &upto, ch.Messages[n].Content)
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
	ch.Messages[n].RunError = ""
	if err := data.Chats.Save(ch); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"runs": runs, "message": ch.Messages[n]})
}
