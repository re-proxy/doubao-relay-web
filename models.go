package main

import (
	"net/http"
	"sort"
	"strings"
)

// Doubao's web endpoint has no public model catalogue: the model is a field
// inside the image/video payload. This relay therefore publishes a fixed list of
// the models the web client actually accepts, and lets the console hide or alias
// any of them.
const (
	DefaultChatModel  = "doubao"
	DefaultImageModel = "Seedream 4.5"
	DefaultVideoModel = "Seedance 2.0 Mini"
)

type ModelSpec struct {
	ID          string   `json:"id"`
	Kind        string   `json:"kind"`
	Label       string   `json:"label"`
	Description string   `json:"description"`
	MaxRefs     int      `json:"max_refs,omitempty"`
	Ratios      []string `json:"ratios,omitempty"`
	Durations   []int    `json:"durations,omitempty"`
}

// catalogue is the static capability list. Order is presentation order in the
// console and the order /v1/models reports them.
var catalogue = []ModelSpec{
	{
		ID: DefaultChatModel, Kind: "chat", Label: "豆包 · 对话",
		Description: "豆包通用对话模型，走网页版 samantha 补全接口。",
	},
	{
		ID: "Seedream 5.0", Kind: "image", Label: "Seedream 5.0",
		Description: "豆包生图旗舰档，支持多张参考图。", MaxRefs: 6,
		Ratios: []string{"1:1", "16:9", "9:16", "4:3", "3:4"},
	},
	{
		ID: "Seedream 5.0 Lite", Kind: "image", Label: "Seedream 5.0 Lite",
		Description: "更快、额度更省的生图档。", MaxRefs: 6,
		Ratios: []string{"1:1", "16:9", "9:16", "4:3", "3:4"},
	},
	{
		ID: DefaultImageModel, Kind: "image", Label: "Seedream 4.5",
		Description: "默认生图档，参考图角色一致性表现稳定。", MaxRefs: 6,
		Ratios: []string{"1:1", "16:9", "9:16", "4:3", "3:4"},
	},
	{
		ID: "Seedream 4.0", Kind: "image", Label: "Seedream 4.0",
		Description: "上一代生图档，兼容性最好。", MaxRefs: 6,
		Ratios: []string{"1:1", "16:9", "9:16", "4:3", "3:4"},
	},
	{
		ID: "Seedance 2.5", Kind: "video", Label: "Seedance 2.5",
		Description: "视频生成高画质档，耗时更长。", Durations: []int{5, 10},
		Ratios: []string{"16:9", "9:16", "1:1"},
	},
	{
		ID: "Seedance 2.0", Kind: "video", Label: "Seedance 2.0",
		Description: "默认视频档。", Durations: []int{5, 10},
		Ratios: []string{"16:9", "9:16", "1:1"},
	},
	{
		ID: DefaultVideoModel, Kind: "video", Label: "Seedance 2.0 Mini",
		Description: "更快的视频档，适合草稿。", Durations: []int{5, 10},
		Ratios: []string{"16:9", "9:16", "1:1"},
	},
}

func findSpec(id string) (ModelSpec, bool) {
	for _, m := range catalogue {
		if m.ID == id {
			return m, true
		}
	}
	return ModelSpec{}, false
}

// resolveModel maps a client-supplied id (which may be an alias or a case
// variation) onto a catalogue entry.
func (a *App) resolveModel(raw string) (ModelSpec, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ModelSpec{ID: DefaultChatModel, Kind: "chat"}, true
	}
	if spec, ok := findSpec(raw); ok {
		return spec, true
	}
	settings := a.store.settings()
	for id, st := range settings {
		if st.Alias != "" && strings.EqualFold(st.Alias, raw) {
			if spec, ok := findSpec(id); ok {
				return spec, true
			}
		}
	}
	for _, m := range catalogue {
		if strings.EqualFold(m.ID, raw) {
			return m, true
		}
	}
	return ModelSpec{}, false
}

// listModels reports the catalogue as OpenAI model objects, honouring the
// console's disable/alias settings.
func (a *App) listModels(w http.ResponseWriter) {
	settings := a.store.settings()
	out := make([]M, 0, len(catalogue))
	for _, m := range catalogue {
		st := settings[m.ID]
		if st.Disabled {
			continue
		}
		id := m.ID
		if st.Alias != "" {
			id = st.Alias
		}
		out = append(out, M{
			"id":           id,
			"object":       "model",
			"created":      0,
			"owned_by":     "doubao",
			"capabilities": m,
		})
	}
	sort.SliceStable(out, func(i, j int) bool { return str(out[i], "id") < str(out[j], "id") })
	writeJSON(w, 200, M{"object": "list", "data": out})
}
