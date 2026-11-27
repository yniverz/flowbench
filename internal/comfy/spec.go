package comfy

import (
	"encoding/json"
	"strings"
)

// NodeInfo is one entry of ComfyUI's /object_info.
type NodeInfo struct {
	Input struct {
		Required map[string]json.RawMessage `json:"required"`
		Optional map[string]json.RawMessage `json:"optional"`
	} `json:"input"`
	Output      []string `json:"output"`
	OutputNode  bool     `json:"output_node"`
	DisplayName string   `json:"display_name"`
	Category    string   `json:"category"`
}

// Spec describes one input field of a node class, parsed from /object_info.
type Spec struct {
	Type        string   `json:"type"` // INT, FLOAT, STRING, BOOLEAN, COMBO or a link type (MODEL, IMAGE, ...)
	Options     []string `json:"options,omitempty"`
	Multiline   bool     `json:"multiline,omitempty"`
	Min         *float64 `json:"min,omitempty"`
	Max         *float64 `json:"max,omitempty"`
	Step        *float64 `json:"step,omitempty"`
	ImageUpload bool     `json:"image_upload,omitempty"`
	Tooltip     string   `json:"tooltip,omitempty"`
	Required    bool     `json:"required"`
	Known       bool     `json:"-"` // false when the class or field is not in object_info
}

// Field returns the spec of one input of the node class. Known is false when ComfyUI does not know it.
func (n *NodeInfo) Field(name string) Spec {
	if n == nil {
		return Spec{}
	}
	if raw, ok := n.Input.Required[name]; ok {
		s := parseSpec(raw)
		s.Required = true
		return s
	}
	if raw, ok := n.Input.Optional[name]; ok {
		return parseSpec(raw)
	}
	return Spec{}
}

// IsOptional reports whether the named input may be left unconnected. Unknown inputs count as required.
func (n *NodeInfo) IsOptional(name string) bool {
	if n == nil {
		return false
	}
	_, ok := n.Input.Optional[name]
	return ok
}

func parseSpec(raw json.RawMessage) Spec {
	var parts []json.RawMessage
	if err := json.Unmarshal(raw, &parts); err != nil || len(parts) == 0 {
		return Spec{Known: true}
	}
	s := Spec{Known: true}
	var typ string
	var options []string
	if json.Unmarshal(parts[0], &typ) == nil {
		s.Type = typ
	} else if json.Unmarshal(parts[0], &options) == nil {
		s.Type = "COMBO"
		s.Options = options
	} else {
		// combo lists may mix types; keep the string form of each entry
		var anyList []any
		if json.Unmarshal(parts[0], &anyList) == nil {
			s.Type = "COMBO"
			for _, v := range anyList {
				if str, ok := v.(string); ok {
					s.Options = append(s.Options, str)
				}
			}
		}
	}
	if len(parts) > 1 {
		var opts struct {
			Multiline   bool     `json:"multiline"`
			Min         *float64 `json:"min"`
			Max         *float64 `json:"max"`
			Step        *float64 `json:"step"`
			ImageUpload bool     `json:"image_upload"`
			Tooltip     string   `json:"tooltip"`
			Options     []any    `json:"options"`
		}
		if json.Unmarshal(parts[1], &opts) == nil {
			s.Multiline = opts.Multiline
			s.Min, s.Max, s.Step = opts.Min, opts.Max, opts.Step
			s.ImageUpload = opts.ImageUpload
			s.Tooltip = opts.Tooltip
			if s.Type == "COMBO" && len(s.Options) == 0 {
				for _, v := range opts.Options {
					if str, ok := v.(string); ok {
						s.Options = append(s.Options, str)
					}
				}
			}
		}
	}
	s.Type = strings.ToUpper(s.Type)
	return s
}

// IsWidget reports whether the spec is a literal value (as opposed to a link between nodes).
func (s Spec) IsWidget() bool {
	switch s.Type {
	case "INT", "FLOAT", "STRING", "BOOLEAN", "COMBO":
		return true
	}
	return false
}
