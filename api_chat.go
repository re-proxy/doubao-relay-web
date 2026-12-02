package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// ChatMessage is one OpenAI chat message. Content stays raw because it can be a
// string or an array of parts.
type ChatMessage = Message

// chatRequest is the accepted request body. Extra fields (temperature, tools,
// response_format) are accepted and ignored: Doubao's web endpoint has no
// equivalent, and rejecting them would break most editors.
type chatRequest struct {
	Model     string          `json:"model"`
	Messages  []ChatMessage   `json:"messages"`
	Stream    bool            `json:"stream"`
	MaxTokens json.RawMessage `json:"max_tokens,omitempty"`
}

func (a *App) chatCompletions(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	var body chatRequest
	if e := decode(w, r, &body); e != nil {
		failWithMessage(w, 400, "invalid_json", "invalid_request", "请求体不是有效 JSON")
		return
	}
	if len(body.Messages) == 0 {
		failWithMessage(w, 400, "missing_messages", "invalid_request", "messages 不能为空")
		return
	}
	prompt := prepareMessages(body.Messages)
	if strings.TrimSpace(prompt) == "" {
		failWithMessage(w, 400, "empty_prompt", "invalid_request", "所有消息内容都是空的")
		return
	}
	model := body.Model
	if model == "" {
		model = DefaultChatModel
	}

	ctx := r.Context()
	exclude := map[string]bool{}
	var lastErr error

	for attempt := 0; attempt < 8; attempt++ {
		lease, e := a.pick(ctx, exclude)
		if e != nil {
			a.finishFailure(w, started, "chat", model, lastErr, e)
			return
		}
		res, e := a.client.chat(ctx, lease.Account.CookieHeader, prompt, a.cfg.Timeout, nil)
		if e == nil {
			lease.Release()
			a.clearCooldown(lease.Account.ID)
			a.recordUsage(Usage{Time: time.Now(), Kind: "chat", Model: model, Account: lease.Account.Nickname, Success: true, Status: 200, DurationMS: time.Since(started).Milliseconds(), Result: snippet(res.Text, 160)})
			if body.Stream {
				a.writeChatStream(w, model, res.Text)
			} else {
				writeJSON(w, 200, chatResponse(model, res.Text))
			}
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
		case failQuota:
			_, _ = a.store.markExhausted(lease.Account.ID, ue.Kind)
		case failSession:
			_, _ = a.store.markExhausted(lease.Account.ID, ue.Kind)
		default:
			// A generic upstream failure is not the account's fault; stop retrying
			// so the client gets the real message instead of a doubled latency.
			a.recordUsage(Usage{Time: time.Now(), Kind: "chat", Model: model, Account: lease.Account.Nickname, Success: false, Status: statusFor(ue.Kind), DurationMS: time.Since(started).Milliseconds(), Detail: ue.Msg})
			failUpstreamError(w, e)
			return
		}
	}

	a.finishFailure(w, started, "chat", model, lastErr, nil)
}

// finishFailure reports why the pool could not answer. When every account was
// refused, the last upstream error is the informative one.
func (a *App) finishFailure(w http.ResponseWriter, started time.Time, kind, model string, lastErr, poolErr error) {
	if lastErr != nil {
		ue := asUpstreamErr(lastErr)
		a.recordUsage(Usage{Time: time.Now(), Kind: kind, Model: model, Success: false, Status: statusFor(ue.Kind), DurationMS: time.Since(started).Milliseconds(), Detail: ue.Msg})
		failUpstreamError(w, lastErr)
		return
	}
	switch {
	case errors.Is(poolErr, errNoAccount):
		failWithMessage(w, 503, "no_enabled_account", "relay_error", "没有启用的豆包账号：请在管理页添加账号并启用")
	default:
		failWithMessage(w, 503, "account_concurrency_limit", "relay_error", "账号并发已满，请稍后重试")
	}
}

func asUpstreamErr(err error) *UpstreamError {
	var ue *UpstreamError
	if asUpstream(err, &ue) {
		return ue
	}
	return &UpstreamError{Kind: failUpstream, Msg: errText(err)}
}

// writeChatStream emits a single OpenAI stream chunk sequence. Doubao streams
// incrementally, but the relay assembles the answer first: forwarding partial
// text then failing would leave a client with a truncated answer it cannot
// detect.
func (a *App) writeChatStream(w http.ResponseWriter, model, text string) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSON(w, 200, chatResponse(model, text))
		return
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(200)

	id := "chatcmpl-" + randomID()
	send := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
		flusher.Flush()
	}
	send(M{"id": id, "object": "chat.completion.chunk", "created": unixTS(), "model": model, "choices": []any{M{"index": 0, "delta": M{"role": "assistant", "content": ""}, "finish_reason": nil}}})
	// The text may be long; emit it in slices so proxies flush progressively.
	for _, part := range splitRunes(text, 240) {
		send(M{"id": id, "object": "chat.completion.chunk", "created": unixTS(), "model": model, "choices": []any{M{"index": 0, "delta": M{"content": part}, "finish_reason": nil}}})
	}
	send(M{"id": id, "object": "chat.completion.chunk", "created": unixTS(), "model": model, "choices": []any{M{"index": 0, "delta": M{}, "finish_reason": "stop"}}})
	_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	flusher.Flush()
}

// splitRunes slices a string on rune boundaries so multi-byte characters are
// never cut in half between chunks.
func splitRunes(s string, size int) []string {
	if size <= 0 {
		return []string{s}
	}
	out := []string{}
	runes := []rune(s)
	for len(runes) > size {
		out = append(out, string(runes[:size]))
		runes = runes[size:]
	}
	if len(runes) > 0 {
		out = append(out, string(runes))
	}
	return out
}

func chatResponse(model, text string) M {
	return M{
		"id":      "chatcmpl-" + randomID(),
		"object":  "chat.completion",
		"created": unixTS(),
		"model":   model,
		"choices": []any{
			M{
				"index":         0,
				"message":       M{"role": "assistant", "content": text},
				"finish_reason": "stop",
			},
		},
		"usage": M{"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2},
	}
}

func (a *App) recordUsage(u Usage) {
	if e := a.store.record(u); e != nil {
		a.logf("写入使用记录失败：%v", e)
	}
}

// chatOnce runs a non-streaming completion for an internal caller (the console
// test button) and returns the text.
func (a *App) chatOnce(ctx context.Context, prompt string) (string, error) {
	lease, e := a.pick(ctx, map[string]bool{})
	if e != nil {
		return "", e
	}
	defer lease.Release()
	res, e := a.client.chat(ctx, lease.Account.CookieHeader, prompt, a.cfg.Timeout, nil)
	if e != nil {
		a.recordFailure(lease.Account.ID, asUpstreamErr(e))
		return "", e
	}
	a.clearCooldown(lease.Account.ID)
	return res.Text, nil
}
