package workflow

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/yniverz/flowbench/internal/comfy"
)

const testGraph = `{
  "1": {"class_type": "LoadImage", "inputs": {"image": "a.png"}, "_meta": {"title": "Ref in:ref1"}},
  "2": {"class_type": "LoadImage", "inputs": {"image": "b.png"}, "_meta": {"title": "in:ref2?"}},
  "3": {"class_type": "Encode", "inputs": {"prompt": "hello", "image1": ["1", 0], "image2": ["2", 0]}, "_meta": {"title": "Prompt in:prompt"}},
  "4": {"class_type": "KSampler", "inputs": {"seed": 5, "steps": 20, "cfg": 4.5, "sampler_name": "euler", "positive": ["3", 0]}, "_meta": {"title": "in:seed in:steps in:sampler@sampler_name"}},
  "5": {"class_type": "SaveImage", "inputs": {"images": ["4", 0], "filename_prefix": "x"}},
  "6": {"class_type": "Scale", "inputs": {"image": ["2", 0], "factor": 2}},
  "7": {"class_type": "PreviewImage", "inputs": {"images": ["6", 0]}}
}`

func testInfo(t *testing.T) map[string]*comfy.NodeInfo {
	t.Helper()
	raw := `{
	 "LoadImage": {"input": {"required": {"image": [["a.png", "b.png"], {"image_upload": true}]}}, "output": ["IMAGE"]},
	 "Encode": {"input": {"required": {"prompt": ["STRING", {"multiline": true}]}, "optional": {"image1": ["IMAGE"], "image2": ["IMAGE"]}}},
	 "KSampler": {"input": {"required": {"seed": ["INT", {"min": 0}], "steps": ["INT", {"min": 1, "max": 100}], "cfg": ["FLOAT"],
	   "sampler_name": [["euler", "dpmpp_2m"]], "positive": ["CONDITIONING"]}}},
	 "SaveImage": {"input": {"required": {"images": ["IMAGE"], "filename_prefix": ["STRING"]}}, "output_node": true},
	 "PreviewImage": {"input": {"required": {"images": ["IMAGE"]}}, "output_node": true},
	 "Scale": {"input": {"required": {"image": ["IMAGE"], "factor": ["FLOAT"]}}}
	}`
	var info map[string]*comfy.NodeInfo
	if err := json.Unmarshal([]byte(raw), &info); err != nil {
		t.Fatal(err)
	}
	return info
}

func TestAnalyze(t *testing.T) {
	g, err := Parse([]byte(testGraph))
	if err != nil {
		t.Fatal(err)
	}
	w := Analyze("t", g, testInfo(t))
	if len(w.Errors) > 0 {
		t.Fatalf("errors: %v", w.Errors)
	}
	kinds := map[string]string{}
	for _, in := range w.Inputs {
		kinds[in.Name] = in.Kind
	}
	want := map[string]string{"ref1": "image", "ref2": "image", "prompt": "textarea", "seed": "seed", "steps": "int", "sampler": "select"}
	for k, v := range want {
		if kinds[k] != v {
			t.Errorf("%s: kind %q, want %q", k, kinds[k], v)
		}
	}
	if w.Inputs[0].Name != "prompt" {
		t.Errorf("prompt should come first, got %s", w.Inputs[0].Name)
	}
	if !w.Input("ref2").Optional || w.Input("ref1").Optional {
		t.Error("optional flags wrong")
	}
	if len(w.Outputs) != 2 {
		t.Errorf("outputs %v", w.Outputs)
	}
}

func TestBuildPrunesOptionalImage(t *testing.T) {
	g, _ := Parse([]byte(testGraph))
	info := testInfo(t)
	w := Analyze("t", g, info)
	out, used, err := w.Build(map[string]any{"steps": json.Number("8"), "sampler": "dpmpp_2m"}, map[string]bool{"seed": true},
		map[string]string{"ref1": "flowbench/x.png"}, info)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := out["2"]; ok {
		t.Error("empty optional image node should be removed")
	}
	if _, ok := Inputs(out["3"])["image2"]; ok {
		t.Error("optional link to the removed node should be dropped")
	}
	if _, ok := out["6"]; ok {
		t.Error("node with a required link to the removed node should be removed")
	}
	if _, ok := out["7"]; ok {
		t.Error("its preview should be removed too")
	}
	if _, ok := out["5"]; !ok {
		t.Error("main output must stay")
	}
	if Inputs(out["1"])["image"] != "flowbench/x.png" || Inputs(out["4"])["steps"] != int64(8) || Inputs(out["4"])["sampler_name"] != "dpmpp_2m" {
		t.Errorf("values not applied: %v %v", Inputs(out["1"]), Inputs(out["4"]))
	}
	if s, _ := used["seed"].(int64); s == 5 {
		t.Error("seed should be random")
	}
	if Inputs(g["4"])["steps"] != json.Number("20") {
		t.Error("original graph must not change")
	}
}

func TestBuildValidation(t *testing.T) {
	g, _ := Parse([]byte(testGraph))
	info := testInfo(t)
	w := Analyze("t", g, info)
	if _, _, err := w.Build(nil, nil, nil, info); err == nil || !strings.Contains(err.Error(), "ref1") {
		t.Errorf("missing required image should fail, got %v", err)
	}
	imgs := map[string]string{"ref1": "x"}
	if _, _, err := w.Build(map[string]any{"steps": json.Number("1000")}, nil, imgs, info); err == nil {
		t.Error("out of range steps should fail")
	}
	if _, _, err := w.Build(map[string]any{"sampler": "nope"}, nil, imgs, info); err == nil {
		t.Error("unknown combo value should fail")
	}
}

func TestMarkersAndFields(t *testing.T) {
	m := ParseMarkers("Latent in:width in:h@height in:ref2?")
	if len(m) != 3 || m[1].Field != "height" || m[1].Name != "h" || !m[2].Optional {
		t.Fatalf("markers: %+v", m)
	}
	if StripMarkers("Latent in:width  in:h@height") != "Latent" {
		t.Error("strip")
	}
	g, _ := Parse([]byte(testGraph))
	err := SetFields(g, []Field{{Node: "4", Field: "cfg", Expose: "cfg"}, {Node: "4", Field: "seed", Expose: "noise"}, {Node: "2", Field: "image", Expose: "ref2", Optional: true}})
	if err != nil {
		t.Fatal(err)
	}
	if Title(g["4"]) != "KSampler in:cfg in:noise@seed" && Title(g["4"]) != "in:cfg in:noise@seed" {
		t.Errorf("title: %q", Title(g["4"]))
	}
	if Title(g["1"]) != "Ref" {
		t.Errorf("unlisted marker should be removed: %q", Title(g["1"]))
	}
	if Title(g["2"]) != "in:ref2?@image" {
		t.Errorf("title: %q", Title(g["2"]))
	}
	if err := SetFields(g, []Field{{Node: "3", Field: "image1", Expose: "x"}}); err == nil {
		t.Error("exposing a link should fail")
	}
}

func TestParseRejectsEditorFormat(t *testing.T) {
	if _, err := Parse([]byte(`{"nodes": [], "links": []}`)); err != ErrUIFormat {
		t.Errorf("got %v", err)
	}
}

// Growing input groups (COMFY_AUTOGROW) are addressed as "group.slot" in API workflows and are not listed one by one
// in /object_info; an empty optional reference must only drop its link, not the encoder.
func TestBuildPrunesAutogrowSlot(t *testing.T) {
	const graph = `{
	  "1": {"class_type": "LoadImage", "inputs": {"image": "a.png"}, "_meta": {"title": "in:image"}},
	  "2": {"class_type": "LoadImage", "inputs": {"image": "b.png"}, "_meta": {"title": "in:ref2?"}},
	  "3": {"class_type": "GrowEncode", "inputs": {"prompt": "x", "images.image_1": ["1", 0], "images.image_2": ["2", 0]}},
	  "4": {"class_type": "SaveImage", "inputs": {"images": ["3", 0], "filename_prefix": "x"}}
	}`
	raw := `{
	 "LoadImage": {"input": {"required": {"image": [["a.png", "b.png"], {"image_upload": true}]}}, "output": ["IMAGE"]},
	 "GrowEncode": {"input": {"required": {"prompt": ["STRING"], "images": ["COMFY_AUTOGROW_V3",
	   {"template": {"input": {"required": {"image": ["IMAGE", {}]}}, "names": ["image_1", "image_2", "image_3"], "min": 1}}]}}},
	 "SaveImage": {"input": {"required": {"images": ["IMAGE"], "filename_prefix": ["STRING"]}}, "output_node": true}
	}`
	var info map[string]*comfy.NodeInfo
	if err := json.Unmarshal([]byte(raw), &info); err != nil {
		t.Fatal(err)
	}
	if info["GrowEncode"].IsOptional("images.image_1") || !info["GrowEncode"].IsOptional("images.image_2") {
		t.Fatal("slot below min must be required, slot above min optional")
	}
	g, _ := Parse([]byte(graph))
	w := Analyze("t", g, info)
	out, _, err := w.Build(nil, nil, map[string]string{"image": "flowbench/x.png"}, info)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := out["3"]; !ok {
		t.Fatal("encoder must stay")
	}
	if _, ok := Inputs(out["3"])["images.image_2"]; ok {
		t.Error("link of the empty slot should be dropped")
	}
	if _, ok := out["4"]; !ok {
		t.Error("output must stay")
	}
}
