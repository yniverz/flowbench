// Package workflow reads ComfyUI API-format workflows, finds the inputs marked in node titles
// ("in:prompt", "in:ref2?", "in:size@width") and builds runnable prompts from form values.
package workflow

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/yniverz/flowbench/internal/comfy"
)

// Graph is an API-format workflow: node id -> {"class_type", "inputs", "_meta"}.
type Graph map[string]map[string]any

// ErrUIFormat means the file is a ComfyUI editor workflow, not the API format.
var ErrUIFormat = errors.New(`this is an editor workflow; in ComfyUI use "Export (API)" (Workflow menu) and import that file`)

// Parse decodes an API-format workflow. A {"prompt": {...}} wrapper (as in ComfyUI's history and PNG metadata) is accepted.
func Parse(data []byte) (Graph, error) {
	var top map[string]any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&top); err != nil {
		return nil, fmt.Errorf("not valid JSON: %w", err)
	}
	if _, ok := top["nodes"].([]any); ok {
		return nil, ErrUIFormat
	}
	if inner, ok := top["prompt"].(map[string]any); ok && len(top) <= 3 {
		top = inner
	}
	g := Graph{}
	for id, v := range top {
		node, ok := v.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("node %q is not an object (is this an API-format workflow?)", id)
		}
		if _, ok := node["class_type"].(string); !ok {
			return nil, fmt.Errorf("node %q has no class_type (is this an API-format workflow?)", id)
		}
		if _, ok := node["inputs"].(map[string]any); !ok {
			node["inputs"] = map[string]any{}
		}
		g[id] = node
	}
	if len(g) == 0 {
		return nil, errors.New("workflow has no nodes")
	}
	return g, nil
}

// Marshal encodes the graph for storage.
func (g Graph) Marshal() ([]byte, error) {
	return json.MarshalIndent(g, "", "  ")
}

// Clone returns a deep copy.
func (g Graph) Clone() Graph {
	b, _ := json.Marshal(g)
	c, _ := Parse(b)
	return c
}

// IDs returns the node ids in numeric order.
func (g Graph) IDs() []string {
	ids := make([]string, 0, len(g))
	for id := range g {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return comfy.LessNodeID(ids[i], ids[j]) })
	return ids
}

// ClassType of a node.
func ClassType(node map[string]any) string { s, _ := node["class_type"].(string); return s }

// Inputs of a node.
func Inputs(node map[string]any) map[string]any { m, _ := node["inputs"].(map[string]any); return m }

// Title of a node (its _meta.title).
func Title(node map[string]any) string {
	if meta, ok := node["_meta"].(map[string]any); ok {
		s, _ := meta["title"].(string)
		return s
	}
	return ""
}

func setTitle(node map[string]any, title string) {
	meta, ok := node["_meta"].(map[string]any)
	if !ok {
		meta = map[string]any{}
		node["_meta"] = meta
	}
	meta["title"] = title
}

// linkSource returns the source node id if v is a link ["id", outputIndex].
func linkSource(v any) (string, bool) {
	arr, ok := v.([]any)
	if !ok || len(arr) != 2 {
		return "", false
	}
	id, ok := arr[0].(string)
	if !ok {
		return "", false
	}
	switch arr[1].(type) {
	case json.Number, float64, int:
		return id, true
	}
	return "", false
}

// Marker is one "in:name[?][@field]" annotation in a node title.
type Marker struct {
	Name     string
	Optional bool
	Field    string
}

var (
	markerRe = regexp.MustCompile(`(?:^|\s)in:([A-Za-z][A-Za-z0-9_-]*)(\?)?(?:@([A-Za-z0-9_.-]+))?`)
	nameRe   = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]*$`)
)

// ParseMarkers extracts the input markers of a node title.
func ParseMarkers(title string) []Marker {
	var out []Marker
	for _, m := range markerRe.FindAllStringSubmatch(title, -1) {
		out = append(out, Marker{Name: m[1], Optional: m[2] == "?", Field: m[3]})
	}
	return out
}

// StripMarkers removes all markers from a title.
func StripMarkers(title string) string {
	return strings.Join(strings.Fields(markerRe.ReplaceAllString(title, " ")), " ")
}

// ValidName reports whether s can be used as an input name.
func ValidName(s string) bool { return nameRe.MatchString(s) }

// Target is one node field an input writes to.
type Target struct {
	Node  string `json:"node"`
	Field string `json:"field"`
	Class string `json:"class"`
}

// Input is one form field of a workflow.
type Input struct {
	Name     string   `json:"name"`
	Kind     string   `json:"kind"` // text, textarea, int, float, bool, select, image, seed
	Label    string   `json:"label"`
	Targets  []Target `json:"targets"`
	Default  any      `json:"default"`
	Options  []string `json:"options,omitempty"`
	Min      *float64 `json:"min,omitempty"`
	Max      *float64 `json:"max,omitempty"`
	Step     *float64 `json:"step,omitempty"`
	Optional bool     `json:"optional,omitempty"`
	Tooltip  string   `json:"tooltip,omitempty"`
}

// Workflow is an analysed graph.
type Workflow struct {
	Name     string   `json:"name"`
	Graph    Graph    `json:"-"`
	Inputs   []Input  `json:"inputs"`
	Outputs  []string `json:"outputs"`
	Errors   []string `json:"errors"`
	Warnings []string `json:"warnings"`
	Nodes    int      `json:"nodes"`
}

// literalFields returns the non-link inputs of a node, sorted.
func literalFields(node map[string]any) []string {
	var out []string
	for k, v := range Inputs(node) {
		if _, isLink := linkSource(v); !isLink {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

var primaryField = map[string]string{
	"LoadImage":      "image",
	"LoadAudio":      "audio",
	"CLIPTextEncode": "text",
	"PrimitiveInt":   "value", "PrimitiveFloat": "value", "PrimitiveBoolean": "value",
	"PrimitiveString": "value", "PrimitiveStringMultiline": "value",
}

// resolveField picks the node field a marker refers to.
func resolveField(node map[string]any, m Marker) (string, error) {
	ins := Inputs(node)
	lits := literalFields(node)
	if m.Field != "" {
		v, ok := ins[m.Field]
		if !ok {
			return "", fmt.Errorf("has no field %q (fields: %s)", m.Field, strings.Join(lits, ", "))
		}
		if _, isLink := linkSource(v); isLink {
			return "", fmt.Errorf("field %q is connected to another node, not a value", m.Field)
		}
		return m.Field, nil
	}
	if v, ok := ins[m.Name]; ok {
		if _, isLink := linkSource(v); !isLink {
			return m.Name, nil
		}
	}
	if len(lits) == 1 {
		return lits[0], nil
	}
	if f, ok := primaryField[ClassType(node)]; ok {
		if _, has := ins[f]; has {
			return f, nil
		}
	}
	if len(lits) == 0 {
		return "", errors.New("has no value fields")
	}
	return "", fmt.Errorf("has several fields, say which one with in:%s@<field> (fields: %s)", m.Name, strings.Join(lits, ", "))
}

func specFor(info map[string]*comfy.NodeInfo, class, field string) comfy.Spec {
	if ni := info[class]; ni != nil {
		return ni.Field(field)
	}
	return comfy.Spec{}
}

// kindOf decides the form control for a field.
func kindOf(spec comfy.Spec, class, field, name string, value any) string {
	if spec.ImageUpload || (strings.HasPrefix(class, "LoadImage") && field == "image") {
		return "image"
	}
	if spec.AudioUpload || (strings.HasPrefix(class, "LoadAudio") && field == "audio") {
		return "audio"
	}
	typ := spec.Type
	if !spec.Known || !spec.IsWidget() {
		switch v := value.(type) {
		case json.Number:
			if strings.ContainsAny(v.String(), ".eE") {
				typ = "FLOAT"
			} else {
				typ = "INT"
			}
		case bool:
			typ = "BOOLEAN"
		default:
			typ = "STRING"
		}
	}
	switch typ {
	case "INT":
		if strings.Contains(strings.ToLower(field), "seed") || strings.Contains(strings.ToLower(name), "seed") {
			return "seed"
		}
		return "int"
	case "FLOAT":
		return "float"
	case "BOOLEAN":
		return "bool"
	case "COMBO":
		return "select"
	}
	if spec.Multiline {
		return "textarea"
	}
	if s, ok := value.(string); ok && (len(s) > 80 || strings.Contains(s, "\n")) {
		return "textarea"
	}
	return "text"
}

func isOutputNode(info map[string]*comfy.NodeInfo, class string) bool {
	if ni := info[class]; ni != nil {
		return ni.OutputNode
	}
	return strings.HasPrefix(class, "Save") || strings.HasPrefix(class, "Preview")
}

// Analyze finds the marked inputs of a graph. info may be nil (ComfyUI unreachable); types are then guessed from values.
func Analyze(name string, g Graph, info map[string]*comfy.NodeInfo) *Workflow {
	w := &Workflow{Name: name, Graph: g, Nodes: len(g), Errors: []string{}, Warnings: []string{}, Inputs: []Input{}, Outputs: []string{}}
	byName := map[string]int{}
	var missing []string
	seenMissing := map[string]bool{}
	for _, id := range g.IDs() {
		node := g[id]
		class := ClassType(node)
		if info != nil && info[class] == nil && !seenMissing[class] {
			seenMissing[class] = true
			missing = append(missing, class)
		}
		if isOutputNode(info, class) {
			w.Outputs = append(w.Outputs, id)
		}
		for _, m := range ParseMarkers(Title(node)) {
			field, err := resolveField(node, m)
			if err != nil {
				w.Errors = append(w.Errors, fmt.Sprintf("node %s (%s), in:%s %s", id, class, m.Name, err))
				continue
			}
			t := Target{Node: id, Field: field, Class: class}
			value := Inputs(node)[field]
			spec := specFor(info, class, field)
			kind := kindOf(spec, class, field, m.Name, value)
			if i, ok := byName[m.Name]; ok {
				in := &w.Inputs[i]
				if in.Kind != kind {
					w.Warnings = append(w.Warnings, fmt.Sprintf("in:%s is a %s on node %s but a %s elsewhere; the first one decides", m.Name, kind, id, in.Kind))
				}
				in.Targets = append(in.Targets, t)
				in.Optional = in.Optional || m.Optional
				continue
			}
			label := StripMarkers(Title(node))
			if label == "" {
				if ni := info[class]; ni != nil && ni.DisplayName != "" {
					label = ni.DisplayName
				} else {
					label = class
				}
			}
			in := Input{
				Name: m.Name, Kind: kind, Label: label, Targets: []Target{t}, Default: value,
				Min: spec.Min, Max: spec.Max, Step: spec.Step, Optional: m.Optional && IsFileKind(kind), Tooltip: spec.Tooltip,
			}
			if kind == "select" {
				in.Options = spec.Options
			}
			if IsFileKind(kind) {
				in.Default = nil
			}
			byName[m.Name] = len(w.Inputs)
			w.Inputs = append(w.Inputs, in)
		}
	}
	order := map[string]int{"textarea": 0, "image": 1, "audio": 1}
	sort.SliceStable(w.Inputs, func(i, j int) bool {
		oi, ok := order[w.Inputs[i].Kind]
		if !ok {
			oi = 2
		}
		oj, ok := order[w.Inputs[j].Kind]
		if !ok {
			oj = 2
		}
		return oi < oj
	})
	if len(missing) > 0 {
		w.Errors = append(w.Errors, "ComfyUI does not know these node types (custom nodes missing?): "+strings.Join(missing, ", "))
	}
	if len(w.Outputs) == 0 {
		w.Warnings = append(w.Warnings, "no output node (Save Image / Preview Image) – a run would produce nothing")
	}
	if len(w.Inputs) == 0 {
		w.Warnings = append(w.Warnings, `no inputs marked yet – use "Edit inputs" or add in:<name> to node titles in ComfyUI`)
	}
	return w
}

// IsFileKind reports whether inputs of this kind are filled from the library (uploaded to ComfyUI per run).
func IsFileKind(kind string) bool { return kind == "image" || kind == "audio" }

// Input returns the named input or nil.
func (w *Workflow) Input(name string) *Input {
	for i := range w.Inputs {
		if w.Inputs[i].Name == name {
			return &w.Inputs[i]
		}
	}
	return nil
}

// MaxSeed keeps random seeds exactly representable in JavaScript.
const MaxSeed = 1 << 50

// Build returns a runnable copy of the graph with the given values applied.
// values holds form values by input name, random the seed inputs to roll, images the LoadImage value per image input.
// It returns the graph and the values actually used (seeds resolved, defaults filled in).
func (w *Workflow) Build(values map[string]any, random map[string]bool, images map[string]string, info map[string]*comfy.NodeInfo) (Graph, map[string]any, error) {
	if len(w.Errors) > 0 {
		return nil, nil, errors.New(strings.Join(w.Errors, "; "))
	}
	g := w.Graph.Clone()
	used := map[string]any{}
	// optional images left empty: drop their nodes first, so later values skip pruned nodes
	for _, in := range w.Inputs {
		if !IsFileKind(in.Kind) || images[in.Name] != "" {
			continue
		}
		if !in.Optional {
			return nil, nil, fmt.Errorf("image %q is required", in.Name)
		}
		for _, t := range in.Targets {
			prune(g, t.Node, info)
		}
	}
	for _, in := range w.Inputs {
		var v any
		switch {
		case IsFileKind(in.Kind):
			ref := images[in.Name]
			if ref == "" {
				continue
			}
			v = ref
		case in.Kind == "seed" && random[in.Name]:
			v = rand.Int64N(MaxSeed)
		default:
			raw, ok := values[in.Name]
			if !ok || raw == nil {
				raw = in.Default
			}
			var err error
			if v, err = coerce(in, raw); err != nil {
				return nil, nil, fmt.Errorf("%s: %w", in.Name, err)
			}
		}
		used[in.Name] = v
		for _, t := range in.Targets {
			if node, ok := g[t.Node]; ok {
				Inputs(node)[t.Field] = v
			}
		}
	}
	hasOutput := false
	for _, id := range w.Outputs {
		if _, ok := g[id]; ok {
			hasOutput = true
		}
	}
	if !hasOutput && len(w.Outputs) > 0 {
		return nil, nil, errors.New("leaving the optional images empty removed every output node")
	}
	return g, used, nil
}

// prune removes a node and everything that can no longer run without it.
// Links into optional inputs are dropped; nodes needing it in a required input are removed too.
func prune(g Graph, id string, info map[string]*comfy.NodeInfo) {
	if _, ok := g[id]; !ok {
		return
	}
	delete(g, id)
	var next []string
	for oid, node := range g {
		ins := Inputs(node)
		for k, v := range ins {
			src, ok := linkSource(v)
			if !ok || src != id {
				continue
			}
			if ni := info[ClassType(node)]; ni != nil && ni.IsOptional(k) {
				delete(ins, k)
			} else {
				next = append(next, oid)
			}
		}
	}
	for _, n := range next {
		prune(g, n, info)
	}
}

func coerce(in Input, raw any) (any, error) {
	switch in.Kind {
	case "int", "seed":
		n, err := toInt(raw)
		if err != nil {
			return nil, err
		}
		if in.Min != nil && float64(n) < *in.Min || in.Max != nil && float64(n) > *in.Max {
			return nil, fmt.Errorf("%d is out of range", n)
		}
		return n, nil
	case "float":
		f, err := toFloat(raw)
		if err != nil {
			return nil, err
		}
		if in.Min != nil && f < *in.Min || in.Max != nil && f > *in.Max {
			return nil, fmt.Errorf("%g is out of range", f)
		}
		return f, nil
	case "bool":
		switch b := raw.(type) {
		case bool:
			return b, nil
		case string:
			return b == "true" || b == "on" || b == "1", nil
		}
		return nil, fmt.Errorf("not a boolean: %v", raw)
	case "select":
		s := fmt.Sprint(raw)
		if len(in.Options) > 0 && !contains(in.Options, s) {
			return nil, fmt.Errorf("%q is not one of the available options", s)
		}
		return s, nil
	default:
		s, ok := raw.(string)
		if !ok {
			s = fmt.Sprint(raw)
		}
		return s, nil
	}
}

func toInt(v any) (int64, error) {
	switch x := v.(type) {
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i, nil
		}
		f, err := x.Float64()
		return int64(f), err
	case float64:
		return int64(x), nil
	case int64:
		return x, nil
	case int:
		return int64(x), nil
	case string:
		return strconv.ParseInt(strings.TrimSpace(x), 10, 64)
	}
	return 0, fmt.Errorf("not a number: %v", v)
}

func toFloat(v any) (float64, error) {
	switch x := v.(type) {
	case json.Number:
		return x.Float64()
	case float64:
		return x, nil
	case int64:
		return float64(x), nil
	case int:
		return float64(x), nil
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
