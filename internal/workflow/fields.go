package workflow

import (
	"fmt"
	"strings"

	"github.com/yniverz/flowbench/internal/comfy"
)

// Field is one value field of a node, as shown in the input editor.
type Field struct {
	Node     string `json:"node"`
	Class    string `json:"class"`
	Title    string `json:"title"` // without markers
	Field    string `json:"field"`
	Kind     string `json:"kind"`
	Value    any    `json:"value"`
	Expose   string `json:"expose"` // input name, "" = not exposed
	Optional bool   `json:"optional,omitempty"`
}

// Fields lists every value field of the graph with its current input name (if marked).
func Fields(g Graph, info map[string]*comfy.NodeInfo) []Field {
	var out []Field
	for _, id := range g.IDs() {
		node := g[id]
		class := ClassType(node)
		exposed := map[string]Marker{}
		for _, m := range ParseMarkers(Title(node)) {
			if f, err := resolveField(node, m); err == nil {
				exposed[f] = m
			}
		}
		for _, f := range literalFields(node) {
			v := Inputs(node)[f]
			m := exposed[f]
			kind := kindOf(specFor(info, class, f), class, f, m.Name, v)
			if IsFileKind(kind) {
				v = nil // input file names of ComfyUI are not interesting here
			}
			if s, ok := v.(string); ok && len(s) > 200 {
				v = s[:200] + "…"
			}
			out = append(out, Field{
				Node: id, Class: class, Title: StripMarkers(Title(node)), Field: f, Kind: kind,
				Value: v, Expose: m.Name, Optional: m.Optional,
			})
		}
	}
	return out
}

// SetFields rewrites the input markers in node titles. Fields not listed keep no marker.
func SetFields(g Graph, fields []Field) error {
	byNode := map[string][]Field{}
	for _, f := range fields {
		if f.Expose == "" {
			continue
		}
		if !ValidName(f.Expose) {
			return fmt.Errorf("%q is not a valid input name (letters, digits, - and _, starting with a letter)", f.Expose)
		}
		node, ok := g[f.Node]
		if !ok {
			return fmt.Errorf("node %s does not exist", f.Node)
		}
		v, ok := Inputs(node)[f.Field]
		if !ok {
			return fmt.Errorf("node %s has no field %s", f.Node, f.Field)
		}
		if _, isLink := linkSource(v); isLink {
			return fmt.Errorf("node %s field %s is a connection, not a value", f.Node, f.Field)
		}
		byNode[f.Node] = append(byNode[f.Node], f)
	}
	for _, id := range g.IDs() {
		node := g[id]
		base := StripMarkers(Title(node))
		var marks []string
		for _, f := range byNode[id] {
			m := "in:" + f.Expose
			if f.Optional {
				m += "?"
			}
			if f.Expose != f.Field {
				m += "@" + f.Field
			}
			marks = append(marks, m)
		}
		title := strings.TrimSpace(base + " " + strings.Join(marks, " "))
		if title == "" {
			title = ClassType(node)
		}
		if title != Title(node) {
			setTitle(node, title)
		}
	}
	return nil
}
