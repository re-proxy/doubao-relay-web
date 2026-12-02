package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"
)

// ChatRequest is the subset of the OpenAI chat body this relay understands.
// Unknown fields are ignored on purpose: clients send vendor extensions freely
// and rejecting them would make the relay unusable from real editors.
type ChatRequest struct {
	Model    string    `json:"model"`
	Messages []Message `json:"messages"`
	Stream   bool      `json:"stream"`
}

type Message struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

// prepareMessages flattens OpenAI messages into the single text blob Doubao's
// web endpoint accepts. Doubao only reads one message, so multi-turn history is
// serialised with role markers, matching the reference implementation.
func prepareMessages(msgs []Message) string {
	var b strings.Builder
	for _, m := range msgs {
		text := messageText(m.Content)
		if text == "" {
			continue
		}
		role := m.Role
		switch role {
		case "system":
			b.WriteString("<|im_start|>system\n")
		case "assistant":
			b.WriteString("<|im_start|>assistant\n")
		default:
			b.WriteString("<|im_start|>user\n")
		}
		b.WriteString(cleanText(text))
		b.WriteString("\n<|im_end|>\n")
	}
	return strings.TrimSpace(b.String())
}

// messageText accepts the three content shapes clients actually send: a plain
// string, an array of typed parts, and null.
func messageText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if e := json.Unmarshal(raw, &s); e == nil {
		return s
	}
	var parts []M
	if e := json.Unmarshal(raw, &parts); e == nil {
		var b strings.Builder
		for _, p := range parts {
			if str(p, "type") != "text" {
				continue
			}
			t := str(p, "text")
			if t == "" {
				continue
			}
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(t)
		}
		return b.String()
	}
	return ""
}

// cleanText removes embedded data URIs and long base64 runs. Doubao would
// otherwise spend its context on payload bytes instead of the prompt.
func cleanText(s string) string {
	if s == "" {
		return s
	}
	s = strings.ReplaceAll(s, "\\u0026", "&")
	var b strings.Builder
	b.Grow(len(s))
	for _, line := range strings.Split(s, "\n") {
		trimmed := strings.TrimSpace(line)
		if len(trimmed) > 300 && looksBase64(trimmed) {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(line)
	}
	return b.String()
}

func looksBase64(s string) bool {
	if len(s) < 300 {
		return false
	}
	allowed := 0
	for _, r := range s {
		switch {
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '+', r == '/', r == '=':
			allowed++
		}
	}
	return allowed*10 >= len(s)*9
}

// chatPayload mirrors the browser request body for a normal text completion.
func chatPayload(prompt string) M {
	return M{
		"messages": []any{
			M{
				"content":      mustJSONString(M{"text": prompt}),
				"content_type": 2001,
				"attachments":  []any{},
				"references":   []any{},
			},
		},
		"completion_option": M{
			"is_regen":                 false,
			"with_suggest":             true,
			"need_create_conversation": true,
			"launch_stage":             1,
			"is_replace":               false,
			"is_delete":                false,
			"message_from":             0,
			"action_bar_skill_id":      0,
			"use_deep_think":           false,
			"use_auto_cot":             false,
			"resend_for_regen":         false,
			"enable_commerce_credit":   false,
			"event_id":                 "0",
		},
		"evaluate_option":       M{"web_ab_params": ""},
		"section_id":            "26" + randomDigits(16),
		"conversation_id":       "0",
		"local_conversation_id": "local_16" + randomDigits(14),
		"local_message_id":      randomID(),
	}
}

func mustJSONString(v any) string {
	b, e := json.Marshal(v)
	if e != nil {
		return "{}"
	}
	return string(b)
}

// ChatResult is the fully assembled answer plus the metadata the API needs.
type ChatResult struct {
	Text           string
	ConversationID string
	Model          string
}

// chat performs one text completion against the upstream and returns the
// assembled answer. The stream is consumed to completion before returning so
// the caller can answer both streaming and non-streaming clients from one code
// path; onChunk lets a streaming caller forward deltas as they arrive.
func (u *Upstream) chat(ctx context.Context, cookie, prompt string, timeout time.Duration, onChunk func(string)) (*ChatResult, error) {
	resp, e := u.request(ctx, "POST", "/samantha/chat/completion", cookie, chatPayload(prompt), timeout)
	if e != nil {
		return nil, e
	}
	defer resp.Body.Close()
	if e = checkStatus(resp); e != nil {
		return nil, e
	}

	res, e := u.consumeStream(resp.Body, onChunk)
	if e != nil {
		return nil, e
	}
	// Clean the conversation up so it does not appear in the user's web history.
	// Failure here must not fail the request the client already got.
	if res.ConversationID != "" {
		go u.deleteConversation(context.WithoutCancel(ctx), cookie, res.ConversationID)
	}
	return res, nil
}

// consumeStream reads an SSE answer incrementally. Doubao sends many frame types;
// only 2001 carries text and 2003 terminates.
func (u *Upstream) consumeStream(body io.Reader, onChunk func(string)) (*ChatResult, error) {
	res := &ChatResult{}
	raws := make([]string, 0, 64)
	dec := newSSEDecoder(body)
	var blockErr error
	for {
		ev, e := dec.next()
		if errors.Is(e, io.EOF) {
			break
		}
		if e != nil {
			return nil, upstreamErr(failUpstream, "", "读取豆包响应失败："+e.Error())
		}
		raws = append(raws, ev.Raw)
		if blockErr == nil {
			if err := detectBlocked(ev.Raw, []sseEvent{ev}); err != nil {
				blockErr = err
			}
		}
		if res.ConversationID == "" && ev.EventType == 2001 {
			if p := eventPayload(ev); p != nil {
				if id := str(p, "conversation_id"); id != "" && id != "0" {
					res.ConversationID = id
				}
			}
		}
		if text := textFromEvent(ev); text != "" {
			res.Text += text
			if onChunk != nil {
				onChunk(text)
			}
		}
		if isFinished(ev) {
			break
		}
	}
	if blockErr != nil {
		return nil, blockErr
	}
	if strings.TrimSpace(res.Text) == "" {
		return nil, upstreamErr(failUpstream, "", "豆包返回了空回答，可能被风控或该账号受限")
	}
	return res, nil
}

// deleteConversation removes a created thread. Doubao's endpoint expects the id
// in the body; errors are ignored because the thread simply remains visible.
func (u *Upstream) deleteConversation(ctx context.Context, cookie, convID string) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	resp, e := u.request(ctx, "POST", "/samantha/thread/delete", cookie, M{"conversation_id": convID}, 15*time.Second)
	if e != nil {
		return
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
}

// newSSEDecoder returns an incremental decoder so a long answer can be relayed
// as it arrives instead of buffering the whole stream.
type sseDecoder struct {
	r       *bufReader
	current sseEvent
	err     error
}

func newSSEDecoder(r io.Reader) *sseDecoder {
	return &sseDecoder{r: newBufReader(r)}
}

func (d *sseDecoder) next() (sseEvent, error) {
	var data strings.Builder
	for {
		line, e := d.r.readLine()
		if e != nil {
			if strings.TrimSpace(data.String()) != "" {
				return d.decode(strings.TrimSpace(data.String())), nil
			}
			return sseEvent{}, e
		}
		if line == "" {
			if strings.TrimSpace(data.String()) == "" {
				continue
			}
			return d.decode(strings.TrimSpace(data.String())), nil
		}
		if strings.HasPrefix(line, "event:") || strings.HasPrefix(line, "id:") || strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "data:") {
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.WriteString(strings.TrimPrefix(line, "data:"))
			continue
		}
		if data.Len() > 0 {
			data.WriteByte('\n')
		}
		data.WriteString(line)
	}
}

func (d *sseDecoder) decode(line string) sseEvent {
	if line == "[DONE]" {
		return sseEvent{Raw: line}
	}
	var ev sseEvent
	if e := json.Unmarshal([]byte(line), &ev); e != nil {
		return sseEvent{Raw: line}
	}
	ev.Raw = line
	return ev
}
