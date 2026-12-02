package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Video generation is asynchronous: Doubao accepts the task, returns a task id
// (or an acceptance message) and only later produces a downloadable url. The
// relay polls the same async stream endpoint the web client uses and returns the
// final url, so an OpenAI-style client gets a blocking call regardless.

type videoRequest struct {
	Prompt      string            `json:"prompt"`
	Model       string            `json:"model"`
	Duration    int               `json:"duration"`
	Seconds     int               `json:"seconds"`
	Ratio       string            `json:"ratio"`
	AspectRatio string            `json:"aspect_ratio"`
	ImageKeys   []string          `json:"image_keys"`
	Images      []json.RawMessage `json:"images"`
}

type videoResult struct {
	URL            string
	CoverURL       string
	TaskID         string
	ConversationID string
	Message        string
}

func (a *App) videoGenerations(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	var body videoRequest
	if e := decode(w, r, &body); e != nil {
		failWithMessage(w, 400, "invalid_json", "invalid_request", "请求体不是有效 JSON")
		return
	}
	if strings.TrimSpace(body.Prompt) == "" {
		failWithMessage(w, 400, "missing_prompt", "invalid_request", "prompt 不能为空")
		return
	}
	model, ok := a.resolveModel(body.Model)
	if !ok || model.Kind != "video" {
		model, _ = findSpec(DefaultVideoModel)
	}
	duration := body.Duration
	if duration == 0 {
		duration = body.Seconds
	}
	duration = clampDuration(duration)
	ratio := normalizeRatio(firstNonEmpty(body.Ratio, body.AspectRatio))

	ctx := r.Context()
	exclude := map[string]bool{}
	var lastErr error
	for attempt := 0; attempt < 4; attempt++ {
		lease, e := a.pick(ctx, exclude)
		if e != nil {
			a.finishFailure(w, started, "video", model.ID, lastErr, e)
			return
		}
		res, e := a.client.generateVideo(ctx, lease.Account.CookieHeader, videoParams{
			Prompt: body.Prompt, Model: model.ID, Duration: duration, Ratio: ratio,
		}, a.cfg.VideoTimeout)
		if e == nil {
			lease.Release()
			a.clearCooldown(lease.Account.ID)
			a.recordUsage(Usage{Time: time.Now(), Kind: "video", Model: model.ID, Account: lease.Account.Nickname, Success: true, Status: 200, DurationMS: time.Since(started).Milliseconds(), Result: "时长 " + strconv.Itoa(duration) + "s", Images: urlsOf(res.URL)})
			writeJSON(w, 200, videoResponse(model.ID, res))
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
			a.recordUsage(Usage{Time: time.Now(), Kind: "video", Model: model.ID, Account: lease.Account.Nickname, Success: false, Status: statusFor(ue.Kind), DurationMS: time.Since(started).Milliseconds(), Detail: ue.Msg})
			failUpstreamError(w, e)
			return
		}
	}
	a.finishFailure(w, started, "video", model.ID, lastErr, nil)
}

func urlsOf(u string) []string {
	if u == "" {
		return nil
	}
	return []string{u}
}

func clampDuration(d int) int {
	if d <= 0 {
		return 10
	}
	if d < 4 {
		return 4
	}
	if d > 15 {
		return 15
	}
	return d
}

func normalizeRatio(raw string) string {
	v := strings.TrimSpace(raw)
	if v == "" || v == "自动" || strings.EqualFold(v, "auto") {
		return ""
	}
	return v
}

type videoParams struct {
	Prompt   string
	Model    string
	Duration int
	Ratio    string
}

// videoResponse reports the finished task in a shape both plain OpenAI clients
// and the reference relay's plugin can read.
func videoResponse(model string, res videoResult) M {
	data := []any{}
	if res.URL != "" {
		data = append(data, M{"url": res.URL, "cover_url": res.CoverURL})
	}
	return M{
		"created":          unixTS(),
		"model":            model,
		"status":           "completed",
		"data":             data,
		"videos":           []any{M{"video_url": res.URL, "cover_url": res.CoverURL}},
		"provider_task_id": res.TaskID,
		"conversation_id":  res.ConversationID,
		"message":          res.Message,
	}
}

// generateVideo submits the task and blocks until the url is available or the
// timeout expires. A timeout is reported as a failure, never as an empty success:
// the reference implementation learned that a "pending" success makes clients
// store blank entries.
func (u *Upstream) generateVideo(ctx context.Context, cookie string, p videoParams, timeout time.Duration) (videoResult, error) {
	submit, e := u.request(ctx, "POST", "/chat/completion", cookie, chatAbilityPayload(p), timeout)
	if e != nil {
		return videoResult{}, e
	}
	defer submit.Body.Close()
	if e = checkStatus(submit); e != nil {
		return videoResult{}, e
	}
	raw, e := readAll(submit.Body, 32<<20)
	if e != nil {
		return videoResult{}, upstreamErr(failUpstream, "", "读取视频响应失败")
	}
	events := parseSSE(raw)
	if e = detectBlocked(raw, events); e != nil {
		return videoResult{}, e
	}
	text := collectText(events)
	if hardVideoFailure(text) {
		return videoResult{}, upstreamErr(failBlocked, "", snippet(text, 300))
	}
	if urls := extractVideoURLs(events); len(urls) > 0 {
		return videoResult{URL: urls[0].URL, CoverURL: urls[0].Cover, ConversationID: conversationIDFrom(events), Message: text}, nil
	}

	taskID := extractTaskID(events)
	conversationID := conversationIDFrom(events)
	if taskID == "" {
		if isAcceptance(text) {
			return videoResult{}, upstreamErr(failTimeout, "", "豆包已受理视频任务但没有返回任务号，请稍后到网页端查看："+snippet(text, 160))
		}
		return videoResult{}, upstreamErr(failUpstream, "", "视频任务提交失败："+snippet(firstNonEmpty(text, "上游未返回任务号"), 240))
	}

	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return videoResult{}, ctx.Err()
		}
		poll, e := u.request(ctx, "POST", "/samantha/chat/async/stream", cookie, M{"task_id": taskID, "event_id": 0}, 180*time.Second)
		if e == nil && checkStatus(poll) == nil {
			pollRaw, _ := readAll(poll.Body, 32<<20)
			drain(poll)
			pollEvents := parseSSE(pollRaw)
			if e := detectBlocked(pollRaw, pollEvents); e != nil {
				return videoResult{}, e
			}
			pollText := collectText(pollEvents)
			if hardVideoFailure(pollText) {
				return videoResult{}, upstreamErr(failBlocked, "", snippet(pollText, 300))
			}
			if urls := extractVideoURLs(pollEvents); len(urls) > 0 {
				// The poll that produced the url carried only a progress line; report
				// the submission message so the client is not told "still generating".
				return videoResult{URL: urls[0].URL, CoverURL: urls[0].Cover, TaskID: taskID, ConversationID: conversationID, Message: text}, nil
			}
			if pollText != "" {
				text = pollText
			}
		} else if poll != nil {
			drain(poll)
		}
		wait := 4 * time.Second
		if remaining := time.Until(deadline); remaining < wait {
			wait = remaining
		}
		select {
		case <-ctx.Done():
			return videoResult{}, ctx.Err()
		case <-time.After(wait):
		}
	}
	return videoResult{}, upstreamErr(failTimeout, "", "视频已在豆包侧排队，但中继等待超时未拿到下载地址："+snippet(text, 160))
}

// chatAbilityPayload is the modern submission shape: a text block plus a
// chat_ability descriptor that names the video model and duration.
func chatAbilityPayload(p videoParams) M {
	ability := M{"model": mapAbilityModel(p.Model), "duration": p.Duration}
	if p.Ratio != "" {
		ability["ratio"] = p.Ratio
	}
	prompt := strings.TrimSpace(p.Prompt)
	if !strings.HasPrefix(prompt, "生成视频") {
		prompt = "生成视频：" + prompt + "。请直接按比例 " + firstNonEmpty(p.Ratio, "16:9") + "、时长 " + strconv.Itoa(p.Duration) + " 秒生成，不要询问确认，立即开始。"
	}
	now := time.Now()
	return M{
		"client_meta": M{
			"local_conversation_id": "local_" + randomDigits(16),
			"conversation_id":       "",
			"bot_id":                doubaoBotID,
			"last_section_id":       "",
			"last_message_index":    nil,
		},
		"messages": []any{
			M{
				"local_message_id": randomID(),
				"content_block": []any{
					M{
						"block_type": 10000,
						"content": M{
							"text_block":     M{"text": prompt, "icon_url": "", "icon_url_dark": "", "summary": ""},
							"pc_event_block": "",
						},
						"block_id":      randomID(),
						"parent_id":     "",
						"meta_info":     []any{},
						"append_fields": []any{},
						"is_finish":     true,
						"patch_type":    2,
					},
				},
				"message_status": 0,
			},
		},
		"option": M{
			"send_message_scene":       "",
			"create_time_ms":           now.UnixMilli(),
			"collect_id":               "",
			"is_audio":                 false,
			"answer_with_suggest":      false,
			"tts_switch":               false,
			"need_deep_think":          0,
			"click_clear_context":      false,
			"from_suggest":             false,
			"is_regen":                 false,
			"is_replace":               false,
			"is_from_click_option":     false,
			"disable_sse_cache":        false,
			"select_text_action":       "",
			"is_select_text":           false,
			"resend_for_regen":         false,
			"scene_type":               0,
			"unique_key":               randomID(),
			"start_seq":                0,
			"need_create_conversation": true,
			"conversation_init_option": M{"need_ack_conversation": true},
			"regen_query_id":           []any{},
			"edit_query_id":            []any{},
			"regen_instruction":        "",
			"no_replace_for_regen":     false,
			"message_from":             0,
			"shared_app_name":          "",
			"shared_app_id":            "",
			"sse_recv_event_options":   M{"support_chunk_delta": true},
			"is_ai_playground":         false,
			"is_old_user":              true,
			"recovery_option": M{
				"is_recovery":            false,
				"req_create_time_sec":    now.Unix(),
				"append_sse_event_scene": 0,
			},
			"message_storage_type": 0,
		},
		"user_context": []any{},
		"ext": M{
			"use_deep_think":                "0",
			"fp":                            "",
			"sub_conv_firstmet_type":        "1",
			"collection_id":                 "",
			"conversation_init_option":      mustJSONString(M{"need_ack_conversation": true}),
			"commerce_credit_config_enable": "0",
			"answer_with_suggest":           "0",
		},
		"chat_ability": M{
			"ability_type":  17,
			"ability_param": mustJSONString(ability),
		},
	}
}

// mapAbilityModel normalises human-facing model names into the internal ability
// identifiers Doubao expects.
func mapAbilityModel(model string) string {
	s := strings.TrimSpace(model)
	switch {
	case s == "":
		return "seedance_v2.0"
	case strings.HasPrefix(s, "seedance_v"):
		return s
	case strings.Contains(s, "2.5"):
		return "seedance_v2.5"
	case strings.Contains(s, "Mini"), strings.Contains(s, "mini"), strings.Contains(s, "fast"):
		return "seedance_v2.0_fast"
	case strings.Contains(s, "2.0"):
		return "seedance_v2.0"
	}
	return s
}

type videoURL struct {
	URL   string
	Cover string
}

// extractVideoURLs reads produced videos from 2021 frames. The url can be
// direct, or base64-encoded inside video_model.video_list.
func extractVideoURLs(events []sseEvent) []videoURL {
	out := []videoURL{}
	seen := map[string]bool{}
	add := func(u, cover string) {
		u = strings.ReplaceAll(u, "\\u0026", "&")
		if u == "" || !strings.HasPrefix(u, "http") || seen[u] {
			return
		}
		if regexp.MustCompile(`\.(png|jpe?g|webp|gif)(~|\?|$)`).MatchString(u) {
			return
		}
		if !regexp.MustCompile(`(\.mp4|\.m3u8|/video/|video)`).MatchString(u) {
			return
		}
		seen[u] = true
		out = append(out, videoURL{URL: u, Cover: cover})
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
		if int(number(msg, "content_type", 0)) != 2021 {
			continue
		}
		content := decodeContent(str(msg, "content"))
		cm, _ := content.(map[string]any)
		if cm == nil {
			continue
		}
		items := list(cm["data"])
		if len(items) == 0 {
			items = []any{cm}
		}
		for _, raw := range items {
			item := obj(raw)
			u := firstNonEmpty(str(item, "video_url"), str(item, "url"))
			if u == "" {
				u = videoURLFromModel(item["video_model"])
			}
			cover := firstNonEmpty(str(item, "cover_url"), str(obj(item["cover"]), "url"))
			add(u, cover)
		}
	}
	return out
}

// videoURLFromModel decodes the base64-wrapped url list Doubao sometimes sends
// instead of a plain video_url.
func videoURLFromModel(raw any) string {
	var vm M
	switch x := raw.(type) {
	case string:
		if e := json.Unmarshal([]byte(x), &vm); e != nil {
			return ""
		}
	case map[string]any:
		vm = x
	default:
		return ""
	}
	for _, vinfo := range obj(vm["video_list"]) {
		info := obj(vinfo)
		main := str(info, "main_url")
		if main == "" {
			continue
		}
		pad := strings.Repeat("=", (4-len(main)%4)%4)
		if decoded, e := base64.StdEncoding.DecodeString(main + pad); e == nil {
			if s := string(decoded); strings.HasPrefix(s, "http") {
				return s
			}
		}
	}
	return ""
}

// extractTaskID finds the async task identifier in a submit stream.
func extractTaskID(events []sseEvent) string {
	for _, ev := range events {
		if ev.EventType != 2001 {
			continue
		}
		payload := eventPayload(ev)
		if payload == nil {
			continue
		}
		fin := obj(payload["fin_reason"])
		if len(fin) > 0 {
			if id := str(obj(fin["async_task"]), "id"); id != "" && id != "0" {
				return id
			}
		}
		if id := str(payload, "task_id"); id != "" && id != "0" {
			return id
		}
	}
	return ""
}

// hardVideoFailure distinguishes a real refusal from an acceptance message; the
// distinction decides whether the client gets an error or a wait.
func hardVideoFailure(text string) bool {
	if text == "" {
		return false
	}
	patterns := []string{
		"出了点问题", "服务过载", "请稍后重试", "系统异常",
		"免费次数已用完", "额度用尽", "开通豆包专业版",
		"疑似包含侵权", "违规内容", "无法返回该内容", "换个主题再试试",
	}
	for _, p := range patterns {
		if strings.Contains(text, p) {
			return true
		}
	}
	return false
}

// isAcceptance reports the "task queued" wording Doubao uses.
func isAcceptance(text string) bool {
	if text == "" || hardVideoFailure(text) {
		return false
	}
	patterns := []string{
		"正在为您生成视频", "视频生成好后", "生成好后", "预计等待", "预计等",
		"大约需要", "我会主动发送", "消耗每日免费额度", "本次使用", "视频生成已提交",
	}
	for _, p := range patterns {
		if strings.Contains(text, p) {
			return true
		}
	}
	return false
}
