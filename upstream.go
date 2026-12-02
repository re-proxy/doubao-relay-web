package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Doubao's web client version constants. They appear in every query string and
// body; sending a plausible pair keeps requests indistinguishable from a real
// browser session.
const (
	doubaoAid         = "497858"
	doubaoVersionCode = "20800"
	doubaoPCVersion   = "3.22.5"
	doubaoBotID       = "7338286299411103781"
	doubaoUA          = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
)

// buildQuery mirrors the parameters the web client attaches to every samantha
// call. Fresh device/web ids per request are what the official client does too.
func buildQuery() url.Values {
	deviceID := "7" + randomDigits(18)
	webID := "7" + randomDigits(18)
	q := url.Values{}
	q.Set("aid", doubaoAid)
	q.Set("device_id", deviceID)
	q.Set("device_platform", "web")
	q.Set("language", "zh")
	q.Set("pc_version", doubaoPCVersion)
	q.Set("pkg_type", "release_version")
	q.Set("real_aid", doubaoAid)
	q.Set("region", "CN")
	q.Set("samantha_web", "1")
	q.Set("sys_region", "CN")
	q.Set("tea_uuid", webID)
	q.Set("use-olympus-account", "1")
	q.Set("version_code", doubaoVersionCode)
	q.Set("web_id", webID)
	q.Set("web_tab_id", randomID())
	return q
}

func cookieValue(header, name string) string {
	re := regexp.MustCompile(`(?:^|;\s*)` + regexp.QuoteMeta(name) + `=([^;]*)`)
	if m := re.FindStringSubmatch(header); m != nil {
		if v, e := url.QueryUnescape(m[1]); e == nil {
			return v
		}
		return m[1]
	}
	return ""
}

// Upstream performs the browser-equivalent HTTP calls. It holds no credentials
// itself: every method takes the cookie header of the account it should act as,
// which keeps account rotation entirely in the pool layer.
type Upstream struct {
	base   string
	client *http.Client
}

func newUpstream(cfg Config) *Upstream {
	return &Upstream{base: cfg.Upstream, client: newHTTPClient(cfg.Timeout)}
}

func (u *Upstream) request(ctx context.Context, method, path string, cookie string, body any, timeout time.Duration) (*http.Response, error) {
	return u.requestWithQuery(ctx, method, path, cookie, body, nil, timeout)
}

// requestWithQuery issues one call with extra query parameters appended to the
// browser-identifying ones. A few endpoints (the passport probe) require their
// own parameters, and adding them here keeps one header-building path.
func (u *Upstream) requestWithQuery(ctx context.Context, method, path string, cookie string, body any, extra map[string]string, timeout time.Duration) (*http.Response, error) {
	q := buildQuery()
	for k, v := range extra {
		q.Set(k, v)
	}
	qs := q.Encode()
	target := u.base + path + "?" + qs

	var rdr io.Reader
	if body != nil {
		b, e := json.Marshal(body)
		if e != nil {
			return nil, upstreamErr(failUpstream, "", "序列化上游请求体失败")
		}
		rdr = bytes.NewReader(b)
	}
	req, e := http.NewRequestWithContext(ctx, method, target, rdr)
	if e != nil {
		return nil, upstreamErr(failUpstream, "", "构造上游请求失败")
	}
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9")
	req.Header.Set("Origin", "https://www.doubao.com")
	req.Header.Set("Referer", "https://www.doubao.com/chat/")
	req.Header.Set("User-Agent", doubaoUA)
	req.Header.Set("agw-js-conv", "str, str")
	req.Header.Set("Cookie", cookie)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if csrf := cookieValue(cookie, "passport_csrf_token"); csrf != "" {
		req.Header.Set("x-tt-passport-csrf-token", csrf)
	} else if csrf := cookieValue(cookie, "passport_csrf_token_default"); csrf != "" {
		req.Header.Set("x-tt-passport-csrf-token", csrf)
	}

	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
		req = req.WithContext(ctx)
	}

	resp, e := u.client.Do(req)
	if e != nil {
		if errorsIsTimeout(e) {
			return nil, upstreamErr(failTimeout, "", "上游请求超时，请稍后重试")
		}
		return nil, upstreamErr(failUpstream, "", "无法连接豆包："+e.Error())
	}
	return resp, nil
}

func errorsIsTimeout(err error) bool {
	if err == nil {
		return false
	}
	var ne interface{ Timeout() bool }
	if ok := asTimeout(err, &ne); ok {
		return true
	}
	return strings.Contains(err.Error(), "context deadline exceeded")
}

func asTimeout(err error, out *interface{ Timeout() bool }) bool {
	for err != nil {
		if t, ok := err.(interface{ Timeout() bool }); ok {
			*out = t
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}

// readAll drains a bounded response body. Doubao streams are large; the limit
// only exists so a misbehaving endpoint cannot exhaust memory.
func readAll(r io.Reader, limit int64) (string, error) {
	b, e := io.ReadAll(io.LimitReader(r, limit))
	if e != nil {
		return "", e
	}
	return string(b), nil
}

// checkStatus converts an upstream HTTP failure into a typed error. 302 to the
// passport host and 401/403 both mean the cookie is no longer usable.
func checkStatus(resp *http.Response) error {
	switch {
	case resp.StatusCode == 200:
		return nil
	case resp.StatusCode == 301 || resp.StatusCode == 302 || resp.StatusCode == 307:
		return upstreamErr(failSession, "redirect", "豆包登录态已失效：请重新登录并更新 Cookie")
	case resp.StatusCode == 401 || resp.StatusCode == 403:
		return upstreamErr(failSession, strconv.Itoa(resp.StatusCode), "豆包拒绝了该账号的登录态：请重新登录")
	case resp.StatusCode == 429:
		return upstreamErr(failRate, "429", "豆包限流：请稍后重试或更换账号")
	default:
		return upstreamErr(failUpstream, strconv.Itoa(resp.StatusCode), "豆包接口返回 HTTP "+strconv.Itoa(resp.StatusCode))
	}
}

// sseEvent is one parsed server-sent event from the samantha stream.
type sseEvent struct {
	EventType int             `json:"event_type"`
	Data      json.RawMessage `json:"event_data"`
	Raw       string
}

// parseSSE decodes the event stream. Doubao sends event_type/event_data frames;
// unknown frames are kept because downstream extractors inspect their shape.
func parseSSE(raw string) []sseEvent {
	out := []sseEvent{}
	sc := bufio.NewScanner(strings.NewReader(raw))
	sc.Buffer(make([]byte, 0, 64*1024), 8<<20)
	var data strings.Builder
	flush := func() {
		line := strings.TrimSpace(data.String())
		data.Reset()
		if line == "" || line == "[DONE]" {
			return
		}
		var ev sseEvent
		if e := json.Unmarshal([]byte(line), &ev); e != nil {
			// Some frames are bare JSON without event_type; keep the raw text so
			// punctual extractors can still find urls.
			ev = sseEvent{Raw: line}
		}
		ev.Raw = line
		out = append(out, ev)
	}
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			flush()
			continue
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
	flush()
	return out
}

// eventPayload unwraps event_data, which Doubao sometimes double-encodes as a
// JSON string. A nil result means the frame carried no usable object.
func eventPayload(ev sseEvent) M {
	if len(ev.Data) == 0 {
		return nil
	}
	raw := strings.TrimSpace(string(ev.Data))
	if raw == "" || raw == "null" {
		return nil
	}
	var v any
	if e := json.Unmarshal([]byte(raw), &v); e != nil {
		return nil
	}
	switch x := v.(type) {
	case map[string]any:
		return x
	case string:
		var inner any
		if e := json.Unmarshal([]byte(x), &inner); e != nil {
			return nil
		}
		if m, ok := inner.(map[string]any); ok {
			return m
		}
	}
	return nil
}

// decodeContent unwraps message.content, which is itself a JSON string.
func decodeContent(raw string) any {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var v any
	if e := json.Unmarshal([]byte(raw), &v); e != nil {
		return raw
	}
	return v
}

// detectBlocked inspects a stream for risk-control and quota signals. It returns
// a typed error so the pool can decide to cool the account down rather than
// retrying forever.
func detectBlocked(raw string, events []sseEvent) error {
	blob := raw
	if len(blob) > 200000 {
		blob = blob[:200000]
	}
	lower := strings.ToLower(blob)
	switch {
	case strings.Contains(blob, "710022004") || strings.Contains(lower, "shark_admin") ||
		strings.Contains(lower, "verify_scene"):
		return upstreamErr(failRate, "710022004", "豆包风控拦截（shark）：请用 CDP 调试浏览器登录，或更换账号")
	case strings.Contains(lower, "rate limited") || strings.Contains(lower, "too many requests"):
		return upstreamErr(failRate, "rate_limited", "豆包限流：请稍后重试或更换账号")
	case strings.Contains(blob, "免费次数已用完") || strings.Contains(blob, "额度已用尽") ||
		strings.Contains(blob, "开通豆包专业版") || strings.Contains(blob, "今日额度"):
		return upstreamErr(failQuota, "quota", "豆包额度已用尽：请更换账号或明天再试")
	}
	for _, ev := range events {
		if ev.EventType != 2005 {
			continue
		}
		payload := eventPayload(ev)
		code := str(payload, "code")
		msg := str(payload, "message")
		if strings.Contains(msg, "错误") || code != "" {
			return upstreamErr(failUpstream, code, "豆包拒绝请求："+snippet(msg, 200))
		}
	}
	return nil
}

// textFromEvent extracts the visible text delta of a 2001 message frame.
func textFromEvent(ev sseEvent) string {
	if ev.EventType != 2001 {
		return ""
	}
	payload := eventPayload(ev)
	if payload == nil {
		return ""
	}
	msg := payload
	if raw := str(payload, "message"); raw != "" {
		var m map[string]any
		if e := json.Unmarshal([]byte(raw), &m); e == nil {
			msg = m
		}
	}
	content := decodeContent(str(msg, "content"))
	switch x := content.(type) {
	case string:
		return x
	case map[string]any:
		if t := str(x, "text"); t != "" {
			return t
		}
		if d := obj(x["delta"]); len(d) > 0 {
			if t := str(d, "text"); t != "" {
				return t
			}
		}
		if t := str(x, "content"); t != "" {
			return t
		}
	}
	return ""
}

// isFinished reports whether a frame terminates the answer.
func isFinished(ev sseEvent) bool {
	if ev.EventType == 2003 {
		return true
	}
	if ev.EventType != 2001 {
		return false
	}
	payload := eventPayload(ev)
	if payload == nil {
		return false
	}
	if boolean(payload, "is_finish", false) {
		return true
	}
	if fin := obj(payload["fin_reason"]); len(fin) > 0 {
		return true
	}
	return false
}

// conversationIDFrom finds the conversation id used for cleanup.
func conversationIDFrom(events []sseEvent) string {
	for _, ev := range events {
		if ev.EventType != 2001 {
			continue
		}
		payload := eventPayload(ev)
		if payload == nil {
			continue
		}
		if id := str(payload, "conversation_id"); id != "" && id != "0" {
			return id
		}
	}
	return ""
}
