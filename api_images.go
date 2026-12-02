package main

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// imageRequest accepts both the OpenAI image body and the extended fields the
// reference relay exposed (ratio, style, reference images).
type imageRequest struct {
	Prompt          string            `json:"prompt"`
	Model           string            `json:"model"`
	Ratio           string            `json:"ratio"`
	AspectRatio     string            `json:"aspect_ratio"`
	Style           string            `json:"style"`
	N               int               `json:"n"`
	Size            string            `json:"size"`
	Image           json.RawMessage   `json:"image"`
	Images          []json.RawMessage `json:"images"`
	ReferenceImages []json.RawMessage `json:"reference_images"`
	ReferenceImage  json.RawMessage   `json:"reference_images_url"`
	ResponseFormat  string            `json:"response_format"`
}

// referenceInputs collects every reference-image shape clients send, then
// normalises them to data URIs or https URLs the uploader understands.
func (req imageRequest) referenceInputs() []string {
	out := []string{}
	add := func(raw json.RawMessage) {
		if len(raw) == 0 {
			return
		}
		var s string
		if e := json.Unmarshal(raw, &s); e == nil && strings.TrimSpace(s) != "" {
			out = append(out, strings.TrimSpace(s))
			return
		}
		var m M
		if e := json.Unmarshal(raw, &m); e == nil {
			for _, key := range []string{"b64_json", "url", "base64", "image"} {
				if v := str(m, key); v != "" {
					if key == "b64_json" && !strings.HasPrefix(v, "data:") {
						v = "data:image/png;base64," + v
					}
					out = append(out, v)
					return
				}
			}
			if inner := obj(m["image_url"]); len(inner) > 0 {
				if v := str(inner, "url"); v != "" {
					out = append(out, v)
				}
			}
		}
	}
	if len(req.Images) > 0 {
		for _, raw := range req.Images {
			add(raw)
		}
	} else {
		add(req.Image)
	}
	for _, raw := range req.ReferenceImages {
		add(raw)
	}
	add(req.ReferenceImage)
	// Deduplicate while preserving order; JPEG data URIs share long prefixes, so
	// compare the full value rather than a prefix.
	seen := map[string]bool{}
	uniq := out[:0]
	for _, v := range out {
		if seen[v] {
			continue
		}
		seen[v] = true
		uniq = append(uniq, v)
	}
	return uniq
}

func (a *App) imageGenerations(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	var body imageRequest
	if e := decode(w, r, &body); e != nil {
		failWithMessage(w, 400, "invalid_json", "invalid_request", "请求体不是有效 JSON")
		return
	}
	if strings.TrimSpace(body.Prompt) == "" {
		failWithMessage(w, 400, "missing_prompt", "invalid_request", "prompt 不能为空")
		return
	}
	model, ok := a.resolveModel(body.Model)
	if !ok || model.Kind != "image" {
		model, _ = findSpec(DefaultImageModel)
	}
	ratio := firstNonEmpty(body.Ratio, body.AspectRatio, ratioFromSize(body.Size), "1:1")
	style := firstNonEmpty(body.Style, "默认")
	refs := body.referenceInputs()
	if model.MaxRefs > 0 && len(refs) > model.MaxRefs {
		refs = refs[:model.MaxRefs]
	}

	ctx := r.Context()
	exclude := map[string]bool{}
	var lastErr error
	for attempt := 0; attempt < 8; attempt++ {
		lease, e := a.pick(ctx, exclude)
		if e != nil {
			a.finishFailure(w, started, "image", model.ID, lastErr, e)
			return
		}
		urls, e := a.client.generateImage(ctx, lease.Account.CookieHeader, imageParams{
			Prompt: body.Prompt, Model: model.ID, Ratio: ratio, Style: style, Refs: refs,
		}, a.cfg.ImageTimeout)
		if e == nil {
			lease.Release()
			a.clearCooldown(lease.Account.ID)
			a.recordUsage(Usage{Time: time.Now(), Kind: "image", Model: model.ID, Account: lease.Account.Nickname, Success: true, Status: 200, DurationMS: time.Since(started).Milliseconds(), Result: refSummary(refs), Images: urls})
			writeJSON(w, 200, imageResponse(model.ID, body.Prompt, urls))
			return
		}
		lease.Release()
		lastErr = e
		ue := asUpstreamErr(e)
		a.recordFailure(lease.Account.ID, ue)
		exclude[lease.Account.ID] = true
		switch ue.Kind {
		case failRate:
			a.coolDown(lease.Account.ID)
		case failQuota, failSession:
			_, _ = a.store.markExhausted(lease.Account.ID, ue.Kind)
		default:
			a.recordUsage(Usage{Time: time.Now(), Kind: "image", Model: model.ID, Account: lease.Account.Nickname, Success: false, Status: statusFor(ue.Kind), DurationMS: time.Since(started).Milliseconds(), Detail: ue.Msg})
			failUpstreamError(w, e)
			return
		}
	}
	a.finishFailure(w, started, "image", model.ID, lastErr, nil)
}

// ratioFromSize converts the OpenAI `size` field (for example 1024x1024) into
// the aspect ratio string Doubao expects. Unrecognised sizes fall through.
func ratioFromSize(size string) string {
	m := regexp.MustCompile(`^(\d+)x(\d+)$`).FindStringSubmatch(strings.TrimSpace(size))
	if m == nil {
		return ""
	}
	w, h := m[1], m[2]
	switch {
	case w == h:
		return "1:1"
	case w == "1792" && h == "1024":
		return "16:9"
	case w == "1024" && h == "1792":
		return "9:16"
	default:
		return ""
	}
}

func refSummary(refs []string) string {
	if len(refs) == 0 {
		return ""
	}
	return "参考图 " + itoa(len(refs)) + " 张"
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}

// imageResponse reports both the OpenAI shape (data[].url) and the enriched
// shape this relay's reference implementation exposed, so either client style
// works without a second endpoint.
func imageResponse(model, prompt string, urls []string) M {
	data := make([]any, 0, len(urls))
	for _, u := range urls {
		data = append(data, M{"url": u, "revised_prompt": prompt})
	}
	return M{
		"created": unixTS(),
		"model":   model,
		"data":    data,
		"images":  urls,
		"choices": []any{
			M{
				"index":         0,
				"message":       M{"role": "assistant", "content": "", "images": urls},
				"finish_reason": "stop",
			},
		},
		"usage": M{"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2},
	}
}

// generateImage runs the whole image pipeline for one account: optional
// reference upload, the samantha stream, then extraction of the produced urls.
func (u *Upstream) generateImage(ctx context.Context, cookie string, p imageParams, timeout time.Duration) ([]string, error) {
	attachments := []any{}
	if len(p.Refs) > 0 {
		uploaded := u.uploadReferences(ctx, cookie, p.Refs)
		for _, ref := range uploaded {
			attachments = append(attachments, M{
				"type":              "image",
				"key":               ref.Key,
				"identifier":        randomID(),
				"name":              ref.Name,
				"file_review_state": 3,
				"file_parse_state":  3,
				"option":            M{"width": ref.Width, "height": ref.Height},
				"extra":             M{"refer_types": "overall"},
			})
		}
	}

	prompt := strings.TrimSpace(p.Prompt)
	if style := strings.TrimSpace(p.Style); style != "" && style != "默认" {
		prompt += "\n风格：" + style
	}
	content := M{
		"text":          prompt,
		"model":         p.Model,
		"template_type": "placeholder",
		"use_creation":  false,
	}
	if p.Ratio != "" {
		content["ratio"] = p.Ratio
	}

	payload := M{
		"messages": []any{
			M{
				"content":      mustJSONString(content),
				"content_type": 2009,
				"attachments":  attachments,
				"references":   []any{},
				"skill": M{
					"skill_type":            3,
					"skill_type_no_default": 3,
					"skill_id":              "3",
					"skill_id_no_default":   "3",
				},
			},
		},
		"completion_option": M{
			"is_regen":                 false,
			"with_suggest":             true,
			"need_create_conversation": true,
			"launch_stage":             1,
			"is_replace":               false,
			"is_delete":                false,
			"is_ai_playground":         false,
			"memory_type":              2,
			"message_from":             0,
			"use_deep_think":           false,
			"use_auto_cot":             false,
			"resend_for_regen":         false,
			"enable_commerce_credit":   false,
			"action_bar_skill_id":      3,
		},
		"evaluate_option":       M{"web_ab_params": ""},
		"local_conversation_id": randomID(),
		"local_message_id":      randomID(),
	}

	resp, e := u.request(ctx, "POST", "/samantha/chat/completion", cookie, payload, timeout)
	if e != nil {
		return nil, e
	}
	defer resp.Body.Close()
	if e = checkStatus(resp); e != nil {
		return nil, e
	}
	raw, e := readAll(resp.Body, 16<<20)
	if e != nil {
		return nil, upstreamErr(failUpstream, "", "读取生图响应失败")
	}
	events := parseSSE(raw)
	if e = detectBlocked(raw, events); e != nil {
		return nil, e
	}
	urls := extractImageURLs(events)
	if len(urls) == 0 {
		text := collectText(events)
		if text != "" {
			return nil, upstreamErr(failUpstream, "", "生图未返回图片："+snippet(text, 200))
		}
		return nil, upstreamErr(failUpstream, "", "生图未返回图片：可能被风控或该账号今日额度不足")
	}
	if conv := conversationIDFrom(events); conv != "" {
		go u.deleteConversation(context.WithoutCancel(ctx), cookie, conv)
	}
	return urls, nil
}

// imageParams is the resolved input of one image generation.
type imageParams struct {
	Prompt string
	Model  string
	Ratio  string
	Style  string
	Refs   []string
}

// extractImageURLs walks the message frames for produced images. Doubao has used
// at least three content shapes; all are read so an upstream rollout does not
// silently empty the response.
func extractImageURLs(events []sseEvent) []string {
	out := []string{}
	seen := map[string]bool{}
	add := func(u, key string) {
		u = strings.TrimSpace(strings.ReplaceAll(u, "\\u0026", "&"))
		if u == "" || !strings.HasPrefix(u, "http") {
			return
		}
		dedupe := key
		if dedupe == "" {
			dedupe = strings.Split(u, "?")[0]
		}
		if seen[dedupe] || seen[u] {
			return
		}
		seen[dedupe] = true
		seen[u] = true
		out = append(out, u)
	}
	for _, ev := range events {
		if ev.EventType != 2001 {
			continue
		}
		payload := eventPayload(ev)
		if payload == nil {
			continue
		}
		msg := payload
		if raw := str(payload, "message"); raw != "" {
			var m M
			if e := json.Unmarshal([]byte(raw), &m); e == nil {
				msg = m
			}
		}
		ctype := number(msg, "content_type", 0)
		content := decodeContent(str(msg, "content"))
		cm, _ := content.(map[string]any)
		if cm == nil {
			if s, ok := content.(string); ok {
				for _, u := range regexp.MustCompile(`https?://[^\s"')]+`).FindAllString(s, -1) {
					add(u, "")
				}
			}
			continue
		}
		switch int(ctype) {
		case 2010:
			for _, item := range list(cm["data"]) {
				im := obj(item)
				addImageCandidate(im, add)
			}
		case 2074:
			for _, c := range list(cm["creations"]) {
				im := obj(obj(c)["image"])
				addImageCandidate(im, add)
			}
		}
		if text := str(cm, "text"); text != "" {
			for _, u := range regexp.MustCompile(`https?://[^\s"')]+`).FindAllString(text, -1) {
				add(u, "")
			}
		}
	}
	return out
}

// addImageCandidate reads the nested image object shape used by 2010/2074.
func addImageCandidate(im M, add func(string, string)) {
	if len(im) == 0 {
		return
	}
	key := str(im, "key")
	for _, field := range []string{"image_ori", "image_raw", "image_preview", "image_thumb"} {
		if u := str(obj(im[field]), "url"); u != "" {
			add(u, key)
			return
		}
	}
	add(str(im, "url"), key)
}

// collectText concatenates visible text from the stream, used for error context.
func collectText(events []sseEvent) string {
	var b strings.Builder
	for _, ev := range events {
		if t := textFromEvent(ev); t != "" {
			b.WriteString(t)
		}
	}
	return b.String()
}

func number(m M, k string, d float64) float64 {
	switch v := m[k].(type) {
	case float64:
		return v
	case int:
		return float64(v)
	case json.Number:
		if f, e := v.Float64(); e == nil {
			return f
		}
	}
	return d
}
