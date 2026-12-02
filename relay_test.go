package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// testApp builds an App wired to a fake upstream so no test touches doubao.com.
func testApp(t *testing.T, upstreamURL string) *App {
	t.Helper()
	dir := t.TempDir()
	cfg := Config{
		Addr:          "127.0.0.1:0",
		DataDir:       dir,
		AdminPassword: "test-admin-password",
		MasterKey:     base64Key(),
		AccountMode:   AccountModeFailover,
		Concurrency:   2,
		QueueWait:     200 * time.Millisecond,
		Timeout:       10 * time.Second,
		ImageTimeout:  20 * time.Second,
		VideoTimeout:  30 * time.Second,
		Upstream:      upstreamURL,
		Version:       "test",
	}
	a, e := newApp(cfg)
	if e != nil {
		t.Fatalf("newApp: %v", e)
	}
	return a
}

// adminCookie logs in through the real endpoint and returns the session cookie.
func adminCookie(t *testing.T, a *App) *http.Cookie {
	t.Helper()
	body := `{"password":"test-admin-password"}`
	req := httptest.NewRequest("POST", "/admin/login", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	a.serve(rec, req)
	if rec.Code != 200 {
		t.Fatalf("login status = %d body=%s", rec.Code, rec.Body.String())
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == "relay_admin" {
			return c
		}
	}
	t.Fatal("login did not set relay_admin cookie")
	return nil
}

func adminReq(t *testing.T, a *App, cookie *http.Cookie, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = strings.NewReader(string(b))
	}
	req := httptest.NewRequest(method, path, rdr)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	a.serve(rec, req)
	return rec
}

// addAccount stores an enabled account directly; cookie import would call the
// upstream passport endpoint, which is covered by its own test.
func addAccount(t *testing.T, a *App, name, session string) Account {
	t.Helper()
	session = normalizeSessionID(session)
	cookie := "sessionid=" + session + "; sessionid_ss=" + session + "; ttwid=abc; passport_csrf_token=xyz"
	acc := Account{
		ID: randomID(), Name: name, Enabled: true, SessionID: session,
		CookieHeader: cookie, Source: "test", Created: nowUnix(), Updated: nowUnix(),
	}
	if e := a.store.putAccount(acc); e != nil {
		t.Fatalf("putAccount: %v", e)
	}
	return acc
}

func addKey(t *testing.T, a *App) string {
	t.Helper()
	k, e := a.store.createKey("test")
	if e != nil {
		t.Fatalf("createKey: %v", e)
	}
	return k.Secret
}

func apiReq(a *App, key, method, path, body string) *httptest.ResponseRecorder {
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, rdr)
	req.Header.Set("Authorization", "Bearer "+key)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	a.serve(rec, req)
	return rec
}

// ---------- 存储 ----------

func TestEncryptedPersistence(t *testing.T) {
	dir := t.TempDir()
	key := base64Key()
	s, e := openStore(dir, key)
	if e != nil {
		t.Fatal(e)
	}
	session := "abcdef0123456789abcdef0123456789"
	cookie := "sessionid=" + session + "; ttwid=secret-ttwid-value"
	acc := Account{ID: randomID(), Name: "个人", Enabled: true, SessionID: session, CookieHeader: cookie}
	if e = s.putAccount(acc); e != nil {
		t.Fatal(e)
	}

	// No plaintext credential may appear in the sealed file.
	raw, e := readFile(dir + "/state.enc")
	if e != nil {
		t.Fatal(e)
	}
	for _, secretPart := range []string{session, "secret-ttwid-value"} {
		if strings.Contains(string(raw), secretPart) {
			t.Fatalf("sealed state leaks credential %q", secretPart)
		}
	}

	reopened, e := openStore(dir, key)
	if e != nil {
		t.Fatal(e)
	}
	got, ok := reopened.find(acc.ID)
	if !ok || got.SessionID != session || got.CookieHeader != cookie {
		t.Fatalf("account not restored: %+v ok=%v", got, ok)
	}

	// A different key must refuse to decrypt rather than silently start empty.
	if _, e := openStore(dir, base64Key()); e == nil {
		t.Fatal("wrong master key opened the store")
	}
	// A tampered blob must also fail closed.
	raw[len(raw)-1] ^= 0xFF
	if e := writeFile(dir+"/state.enc", raw); e != nil {
		t.Fatal(e)
	}
	if _, e := openStore(dir, key); e == nil {
		t.Fatal("tampered state was accepted")
	}
}

func TestAccountLifecycle(t *testing.T) {
	a := testApp(t, "http://127.0.0.1:1")
	cookie := adminCookie(t, a)

	acc := addAccount(t, a, "第一个", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	if got := len(a.store.all()); got != 1 {
		t.Fatalf("accounts = %d, want 1", got)
	}

	// Rename, reorder, disable, recover, delete all go through the console API.
	if rec := adminReq(t, a, cookie, "POST", "/admin/account", M{"id": acc.ID, "action": "rename", "name": "新名字"}); rec.Code != 200 {
		t.Fatalf("rename = %d %s", rec.Code, rec.Body)
	}
	got, _ := a.store.find(acc.ID)
	if got.Name != "新名字" {
		t.Fatalf("name = %q", got.Name)
	}
	b := addAccount(t, a, "第二个", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	if rec := adminReq(t, a, cookie, "POST", "/admin/account", M{"id": b.ID, "action": "top"}); rec.Code != 200 {
		t.Fatalf("top = %d", rec.Code)
	}
	if a.store.all()[0].ID != b.ID {
		t.Fatal("top did not move the account to the front")
	}
	if rec := adminReq(t, a, cookie, "POST", "/admin/account", M{"id": b.ID, "action": "move", "delta": 1}); rec.Code != 200 {
		t.Fatalf("move = %d", rec.Code)
	}
	if a.store.all()[1].ID != b.ID {
		t.Fatal("move did not shift the account")
	}

	// An exhausted account is recovered explicitly.
	if _, e := a.store.markExhausted(acc.ID, failQuota); e != nil {
		t.Fatal(e)
	}
	if rec := adminReq(t, a, cookie, "POST", "/admin/account", M{"action": "recover-all"}); rec.Code != 200 {
		t.Fatalf("recover-all = %d", rec.Code)
	}
	got, _ = a.store.find(acc.ID)
	if got.Exhausted {
		t.Fatal("recover-all did not clear the mark")
	}

	if rec := adminReq(t, a, cookie, "POST", "/admin/account", M{"id": acc.ID, "action": "disable"}); rec.Code != 200 {
		t.Fatalf("disable = %d", rec.Code)
	}
	if rec := adminReq(t, a, cookie, "POST", "/admin/account", M{"id": acc.ID, "action": "delete"}); rec.Code != 200 {
		t.Fatalf("delete = %d", rec.Code)
	}
	if _, ok := a.store.find(acc.ID); ok {
		t.Fatal("account still present after delete")
	}
}

// ---------- 鉴权与 CSRF ----------

func TestAuthSeparationAndCSRF(t *testing.T) {
	a := testApp(t, "http://127.0.0.1:1")
	key := addKey(t, a)

	// The API key must not open the console.
	req := httptest.NewRequest("GET", "/admin/state", nil)
	req.Header.Set("Authorization", "Bearer "+key)
	rec := httptest.NewRecorder()
	a.serve(rec, req)
	if rec.Code != 401 {
		t.Fatalf("admin without cookie = %d, want 401", rec.Code)
	}

	// The admin password must not open the API.
	if rec := apiReq(a, "test-admin-password", "GET", "/v1/models", ""); rec.Code != 401 {
		t.Fatalf("api with admin password = %d, want 401", rec.Code)
	}
	// A valid key does open it.
	if rec := apiReq(a, key, "GET", "/v1/models", ""); rec.Code != 200 {
		t.Fatalf("api with key = %d body=%s", rec.Code, rec.Body)
	}

	cookie := adminCookie(t, a)
	// Mutations require a JSON content type.
	req = httptest.NewRequest("POST", "/admin/account-mode", strings.NewReader(`{"mode":"balance"}`))
	req.Header.Set("Content-Type", "text/plain")
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	a.serve(rec, req)
	if rec.Code != 415 {
		t.Fatalf("non-JSON mutation = %d, want 415", rec.Code)
	}
	// A foreign Origin is rejected.
	req = httptest.NewRequest("POST", "/admin/account-mode", strings.NewReader(`{"mode":"balance"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://evil.example")
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	a.serve(rec, req)
	if rec.Code != 403 {
		t.Fatalf("foreign origin = %d, want 403", rec.Code)
	}
	// The same origin is accepted.
	req = httptest.NewRequest("POST", "/admin/account-mode", strings.NewReader(`{"mode":"balance"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "http://example.com")
	req.Host = "example.com"
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	a.serve(rec, req)
	if rec.Code != 200 {
		t.Fatalf("same origin = %d body=%s", rec.Code, rec.Body)
	}
	if a.poolMode() != AccountModeBalance {
		t.Fatal("account mode not persisted")
	}
}

func TestKeyLifecycle(t *testing.T) {
	a := testApp(t, "http://127.0.0.1:1")
	cookie := adminCookie(t, a)

	rec := adminReq(t, a, cookie, "POST", "/admin/key", M{"action": "create", "name": "笔记本"})
	if rec.Code != 200 {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}
	var created struct {
		Key struct {
			ID     string `json:"id"`
			Secret string `json:"secret"`
		} `json:"key"`
	}
	if e := json.Unmarshal(rec.Body.Bytes(), &created); e != nil {
		t.Fatal(e)
	}
	if !a.store.validKey(created.Key.Secret) {
		t.Fatal("new key is not valid")
	}
	// The state listing exposes only a suffix, never the secret.
	state := adminReq(t, a, cookie, "GET", "/admin/state", nil)
	if strings.Contains(state.Body.String(), created.Key.Secret) {
		t.Fatal("state response leaks a full key secret")
	}
	// Toggling off makes it invalid.
	if rec := adminReq(t, a, cookie, "POST", "/admin/key", M{"action": "toggle", "id": created.Key.ID, "enabled": false}); rec.Code != 200 {
		t.Fatalf("toggle = %d", rec.Code)
	}
	if a.store.validKey(created.Key.Secret) {
		t.Fatal("disabled key still valid")
	}
	if rec := adminReq(t, a, cookie, "POST", "/admin/key", M{"action": "delete", "id": created.Key.ID}); rec.Code != 200 {
		t.Fatalf("delete = %d", rec.Code)
	}
	if a.store.validKey(created.Key.Secret) {
		t.Fatal("deleted key still valid")
	}
}

// ---------- SSE 解析 ----------

func TestSSEParsing(t *testing.T) {
	raw := strings.Join([]string{
		": keepalive",
		"event: message",
		`data: {"event_type":2001,"event_data":"{\"message\":\"{\\\"content_type\\\":2001,\\\"content\\\":\\\"{\\\\\\\"text\\\\\\\":\\\\\\\"你好\\\\\\\"}\\\"}\",\"conversation_id\":\"123456789012345\"}"}`,
		"",
		`data: {"event_type":2001,"event_data":"{\"message\":\"{\\\"content_type\\\":2001,\\\"content\\\":\\\"{\\\\\\\"text\\\\\\\":\\\\\\\"世界\\\\\\\"}\\\"}\"}"}`,
		"",
		`data: {"event_type":2003}`,
		"",
	}, "\r\n")

	events := parseSSE(raw)
	if len(events) != 3 {
		t.Fatalf("events = %d, want 3 (%+v)", len(events), events)
	}
	var text string
	for _, ev := range events {
		text += textFromEvent(ev)
	}
	if text != "你好世界" {
		t.Fatalf("text = %q", text)
	}
	if got := conversationIDFrom(events); got != "123456789012345" {
		t.Fatalf("conversation id = %q", got)
	}
	if !isFinished(events[2]) {
		t.Fatal("2003 frame not detected as finished")
	}
}

func TestDetectBlocked(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		kind string
	}{
		{"shark", `{"event_type":2005,"event_data":"{\"code\":710022004}"}`, failRate},
		{"quota", `{"error":"免费次数已用完"}`, failQuota},
		{"ok", `{"event_type":2001,"event_data":"{}"}`, ""},
	}
	for _, c := range cases {
		err := detectBlocked(c.raw, parseSSE(c.raw))
		if c.kind == "" {
			if err != nil {
				t.Fatalf("%s: unexpected error %v", c.name, err)
			}
			continue
		}
		if err == nil {
			t.Fatalf("%s: expected %s, got nil", c.name, c.kind)
		}
		if kindOf(err) != c.kind {
			t.Fatalf("%s: kind = %s, want %s", c.name, kindOf(err), c.kind)
		}
	}
}

// ---------- 上游协议 ----------

// fakeUpstream records what the relay sent and replies with scripted streams.
type fakeUpstream struct {
	mu       sync.Mutex
	requests []recordedRequest
	handler  func(path string, body M) (string, int)
}

type recordedRequest struct {
	Path    string
	Query   string
	Body    M
	Headers http.Header
}

func newFakeUpstream(t *testing.T, handler func(path string, body M) (string, int)) (*fakeUpstream, *httptest.Server) {
	f := &fakeUpstream{handler: handler}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 4<<20))
		var body M
		_ = json.Unmarshal(raw, &body)
		f.mu.Lock()
		f.requests = append(f.requests, recordedRequest{Path: r.URL.Path, Query: r.URL.RawQuery, Body: body, Headers: r.Header.Clone()})
		f.mu.Unlock()
		reply, status := f.handler(r.URL.Path, body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *fakeUpstream) last() recordedRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.requests) == 0 {
		return recordedRequest{}
	}
	return f.requests[len(f.requests)-1]
}

// findRequest returns the most recent recorded request to one path.
func (f *fakeUpstream) findRequest(path string) recordedRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.requests) - 1; i >= 0; i-- {
		if f.requests[i].Path == path {
			return f.requests[i]
		}
	}
	return recordedRequest{}
}

// find returns the body of the most recent request to one path.
func (f *fakeUpstream) find(path string) M {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.requests) - 1; i >= 0; i-- {
		if f.requests[i].Path == path {
			return f.requests[i].Body
		}
	}
	return M{}
}

// chatStream builds a minimal two-delta answer plus a terminator.
func chatStream(parts ...string) string {
	var b strings.Builder
	for _, p := range parts {
		content := mustJSONString(M{"text": p})
		message := mustJSONString(M{"content_type": 2001, "content": content})
		payload := mustJSONString(M{"message": message, "conversation_id": "123456789012345678"})
		b.WriteString(`data: {"event_type":2001,"event_data":` + mustJSONString(payload) + "}\n\n")
	}
	b.WriteString(`data: {"event_type":2003}` + "\n\n")
	return b.String()
}

func TestChatCompletionProtocol(t *testing.T) {
	fake, srv := newFakeUpstream(t, func(path string, body M) (string, int) {
		if path == "/samantha/thread/delete" {
			return `{}`, 200
		}
		return chatStream("你好，", "我是豆包。"), 200
	})
	a := testApp(t, srv.URL)
	addAccount(t, a, "测试账号", "aaaaaaaabbbbbbbbccccccccdddddddd")
	key := addKey(t, a)

	body := `{"model":"doubao","messages":[{"role":"system","content":"你是有礼貌的助手"},{"role":"user","content":"打个招呼"}]}`
	rec := apiReq(a, key, "POST", "/v1/chat/completions", body)
	if rec.Code != 200 {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if e := json.Unmarshal(rec.Body.Bytes(), &out); e != nil {
		t.Fatal(e)
	}
	if len(out.Choices) == 0 || out.Choices[0].Message.Content != "你好，我是豆包。" {
		t.Fatalf("content = %+v", out.Choices)
	}

	// A background goroutine also deletes the created conversation, so match the
	// completion request by path instead of taking the newest one.
	sent := fake.findRequest("/samantha/chat/completion")
	if sent.Path == "" {
		t.Fatal("no chat completion request reached the upstream")
	}
	// The cookie jar, not a bearer token, authenticates the upstream call.
	if got := sent.Headers.Get("Cookie"); !strings.Contains(got, "sessionid=") || !strings.Contains(got, "ttwid=abc") {
		t.Fatalf("cookie = %q", got)
	}
	if sent.Headers.Get("x-tt-passport-csrf-token") != "xyz" {
		t.Fatalf("csrf = %q", sent.Headers.Get("x-tt-passport-csrf-token"))
	}
	// The query string must carry the browser identifiers.
	if !strings.Contains(sent.Query, "aid=497858") || !strings.Contains(sent.Query, "samantha_web=1") {
		t.Fatalf("query = %q", sent.Query)
	}
	// Multi-turn history is flattened into one prompt with role markers.
	msgs := list(sent.Body["messages"])
	if len(msgs) != 1 {
		t.Fatalf("upstream messages = %d, want 1", len(msgs))
	}
	content := mustDecodeText(str(obj(msgs[0]), "content"))
	if !strings.Contains(content, "<|im_start|>system") || !strings.Contains(content, "打个招呼") {
		t.Fatalf("flattened prompt = %q", content)
	}
}

func mustDecodeText(raw string) string {
	var v struct {
		Text string `json:"text"`
	}
	_ = json.Unmarshal([]byte(raw), &v)
	return v.Text
}

func TestChatStreamingShape(t *testing.T) {
	_, srv := newFakeUpstream(t, func(path string, body M) (string, int) {
		return chatStream("第一段", "第二段"), 200
	})
	a := testApp(t, srv.URL)
	addAccount(t, a, "流式", "aaaaaaaabbbbbbbbccccccccdddddddd")
	key := addKey(t, a)

	rec := apiReq(a, key, "POST", "/v1/chat/completions", `{"model":"doubao","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != 200 {
		t.Fatalf("status = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("content type = %q", ct)
	}
	out := rec.Body.String()
	if !strings.Contains(out, "chat.completion.chunk") {
		t.Fatalf("stream missing chunk objects: %s", out)
	}
	if !strings.HasSuffix(strings.TrimSpace(out), "data: [DONE]") {
		t.Fatalf("stream missing [DONE] terminator: %s", snippet(out, 300))
	}
	if !strings.Contains(out, "第一段") || !strings.Contains(out, "第二段") {
		t.Fatalf("stream lost answer text: %s", snippet(out, 400))
	}
}

func TestImageGenerationProtocol(t *testing.T) {
	fake, srv := newFakeUpstream(t, func(path string, body M) (string, int) {
		if path == "/samantha/thread/delete" {
			return `{}`, 200
		}
		// 2010 content shape with one produced image.
		content := mustJSONString(M{"data": []any{M{
			"key":           "img-key-1",
			"image_ori":     M{"url": "https://p3.doubao.com/ori.png~tplv-x"},
			"image_preview": M{"url": "https://p3.doubao.com/preview.png~tplv-x"},
		}}})
		message := mustJSONString(M{"content_type": 2010, "content": content})
		payload := mustJSONString(M{"message": message, "conversation_id": "123456789012345678"})
		return `data: {"event_type":2001,"event_data":` + mustJSONString(payload) + "}\n\n" +
			`data: {"event_type":2003}` + "\n\n", 200
	})
	a := testApp(t, srv.URL)
	addAccount(t, a, "生图", "aaaaaaaabbbbbbbbccccccccdddddddd")
	key := addKey(t, a)

	rec := apiReq(a, key, "POST", "/v1/images/generations", `{"model":"Seedream 4.5","prompt":"一只猫","ratio":"16:9"}`)
	if rec.Code != 200 {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	var out struct {
		Data []struct {
			URL string `json:"url"`
		} `json:"data"`
		Images []string `json:"images"`
	}
	if e := json.Unmarshal(rec.Body.Bytes(), &out); e != nil {
		t.Fatal(e)
	}
	if len(out.Data) != 1 || !strings.Contains(out.Data[0].URL, "ori.png") {
		t.Fatalf("data = %+v", out.Data)
	}
	// The data list must not contain both the preview and the original.
	if len(out.Images) != 1 {
		t.Fatalf("images = %v", out.Images)
	}

	// The image body carries the model, ratio and the 2009 skill marker.
	sent := fake.find("/samantha/chat/completion")
	msgs := list(sent["messages"])
	c := obj(msgs[0])
	if number(c, "content_type", 0) != 2009 {
		t.Fatalf("content_type = %v", c["content_type"])
	}
	content := mustDecodeAny(str(c, "content"))
	imageContent := obj(content)
	if str(imageContent, "model") != "Seedream 4.5" || str(imageContent, "ratio") != "16:9" {
		t.Fatalf("image content = %+v", imageContent)
	}
	if str(imageContent, "text") != "一只猫" {
		t.Fatalf("prompt = %q", str(imageContent, "text"))
	}
}

func mustDecodeAny(raw string) any {
	var v any
	if e := json.Unmarshal([]byte(raw), &v); e != nil {
		return nil
	}
	return v
}

func TestImageURLShapes(t *testing.T) {
	// 2010 shape.
	content2010 := mustJSONString(M{"data": []any{
		M{"image_ori": M{"url": "https://a.example/1.png"}, "key": "k1"},
		M{"image_ori": M{"url": "https://a.example/2.png"}, "key": "k2"},
		// A duplicate key must collapse even though the url differs.
		M{"image_preview": M{"url": "https://a.example/1-preview.png"}, "key": "k1"},
	}})
	// 2074 shape.
	content2074 := mustJSONString(M{"creations": []any{
		M{"image": M{"image_thumb": M{"url": "https://a.example/3.png"}, "key": "k3"}},
	}})
	events := []sseEvent{
		{EventType: 2001, Data: json.RawMessage(mustJSONString(mustJSONString(M{"content_type": 2010, "content": content2010})))},
		{EventType: 2001, Data: json.RawMessage(mustJSONString(mustJSONString(M{"content_type": 2074, "content": content2074})))},
	}
	urls := extractImageURLs(events)
	if len(urls) != 3 {
		t.Fatalf("urls = %v, want 3 deduplicated", urls)
	}
	if urls[0] != "https://a.example/1.png" || urls[2] != "https://a.example/3.png" {
		t.Fatalf("urls = %v", urls)
	}
}

func TestVideoGenerationPollsAsyncTask(t *testing.T) {
	polls := 0
	_, srv := newFakeUpstream(t, func(path string, body M) (string, int) {
		switch path {
		case "/chat/completion":
			// Submit returns a task id, not a url.
			content := mustJSONString(M{"text": "正在为您生成视频，预计等待 2 分钟"})
			message := mustJSONString(M{"content_type": 2001, "content": content})
			payload := mustJSONString(M{
				"message":         message,
				"conversation_id": "123456789012345678",
				"fin_reason":      M{"reason": 1, "async_task": M{"id": "987654321098765432"}},
			})
			return `data: {"event_type":2001,"event_data":` + mustJSONString(payload) + "}\n\n", 200
		case "/samantha/chat/async/stream":
			polls++
			if polls < 2 {
				return "", 200
			}
			content := mustJSONString(M{"data": []any{M{
				"video_url": "https://v.example/final.mp4",
				"cover_url": "https://v.example/cover.jpg",
			}}})
			message := mustJSONString(M{"content_type": 2021, "content": content})
			payload := mustJSONString(M{"message": message})
			return `data: {"event_type":2001,"event_data":` + mustJSONString(payload) + "}\n\n", 200
		default:
			return `{}`, 200
		}
	})
	a := testApp(t, srv.URL)
	addAccount(t, a, "视频", "aaaaaaaabbbbbbbbccccccccdddddddd")
	key := addKey(t, a)

	rec := apiReq(a, key, "POST", "/v1/videos/generations", `{"model":"Seedance 2.0","prompt":"猫在跑","duration":5,"ratio":"9:16"}`)
	if rec.Code != 200 {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	var out struct {
		Status         string `json:"status"`
		ProviderTaskID string `json:"provider_task_id"`
		Videos         []struct {
			VideoURL string `json:"video_url"`
		} `json:"videos"`
	}
	if e := json.Unmarshal(rec.Body.Bytes(), &out); e != nil {
		t.Fatal(e)
	}
	if out.Status != "completed" {
		t.Fatalf("status = %q", out.Status)
	}
	if out.ProviderTaskID != "987654321098765432" {
		t.Fatalf("task id = %q", out.ProviderTaskID)
	}
	if len(out.Videos) != 1 || out.Videos[0].VideoURL != "https://v.example/final.mp4" {
		t.Fatalf("videos = %+v", out.Videos)
	}
}

func TestVideoHardFailureIsNotSuccess(t *testing.T) {
	_, srv := newFakeUpstream(t, func(path string, body M) (string, int) {
		content := mustJSONString(M{"text": "出了点问题，请稍后重试"})
		message := mustJSONString(M{"content_type": 2001, "content": content})
		payload := mustJSONString(M{"message": message})
		return `data: {"event_type":2001,"event_data":` + mustJSONString(payload) + "}\n\n", 200
	})
	a := testApp(t, srv.URL)
	addAccount(t, a, "视频失败", "aaaaaaaabbbbbbbbccccccccdddddddd")
	key := addKey(t, a)

	rec := apiReq(a, key, "POST", "/v1/videos/generations", `{"prompt":"猫在跑"}`)
	if rec.Code == 200 {
		t.Fatalf("hard failure reported as success: %s", rec.Body)
	}
	if rec.Code != 400 && rec.Code != 502 {
		t.Fatalf("status = %d, want a failure code", rec.Code)
	}
}

// ---------- 账号池 ----------

func TestPoolFailoverOnRateLimit(t *testing.T) {
	var hits []string
	var mu sync.Mutex
	_, srv := newFakeUpstream(t, func(path string, body M) (string, int) {
		// Distinguish accounts by nothing inside the body; the relay sends the
		// same prompt. The first call is scripted to be a risk block.
		mu.Lock()
		hits = append(hits, path)
		n := len(hits)
		mu.Unlock()
		if n == 1 {
			return `data: {"event_type":2005,"event_data":"{\"code\":710022004}"}` + "\n\n", 200
		}
		return chatStream("第二个账号的回答"), 200
	})
	a := testApp(t, srv.URL)
	first := addAccount(t, a, "主力", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	addAccount(t, a, "备用", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	key := addKey(t, a)

	rec := apiReq(a, key, "POST", "/v1/chat/completions", `{"messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != 200 {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), "第二个账号的回答") {
		t.Fatalf("failover did not reach the second account: %s", rec.Body)
	}
	// The rate-limited account must be cooling and not marked exhausted.
	if _, cooling := a.coolingUntil(first.ID); !cooling {
		t.Fatal("rate-limited account was not put on cooldown")
	}
	if acc, _ := a.store.find(first.ID); acc.Exhausted {
		t.Fatal("rate-limited account was marked exhausted instead of cooling")
	}
}

func TestPoolQuotaMarksExhausted(t *testing.T) {
	_, srv := newFakeUpstream(t, func(path string, body M) (string, int) {
		return `data: {"event_type":2001,"event_data":"{\"message\":\"{\\\"content_type\\\":2001,\\\"content\\\":\\\"{\\\\\\\"text\\\\\\\":\\\\\\\"免费次数已用完\\\\\\\"}\\\"}\"}"}` + "\n\n", 200
	})
	a := testApp(t, srv.URL)
	acc := addAccount(t, a, "耗尽", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	key := addKey(t, a)

	rec := apiReq(a, key, "POST", "/v1/chat/completions", `{"messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != 429 {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	got, _ := a.store.find(acc.ID)
	if !got.Exhausted || got.ExhaustReason != failQuota {
		t.Fatalf("account not marked exhausted: %+v", got)
	}
}

func TestNoAccountReturns503(t *testing.T) {
	a := testApp(t, "http://127.0.0.1:1")
	key := addKey(t, a)
	rec := apiReq(a, key, "POST", "/v1/chat/completions", `{"messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != 503 {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), "no_enabled_account") {
		t.Fatalf("body = %s", rec.Body)
	}
}

func TestPoolBalanceRotates(t *testing.T) {
	a := testApp(t, "http://127.0.0.1:1")
	a.cfg.Concurrency = 1
	first := addAccount(t, a, "A", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	second := addAccount(t, a, "B", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	if e := a.store.setAccountMode(AccountModeBalance); e != nil {
		t.Fatal(e)
	}

	seen := map[string]int{}
	for i := 0; i < 4; i++ {
		lease, e := a.pick(t.Context(), map[string]bool{})
		if e != nil {
			t.Fatalf("pick: %v", e)
		}
		seen[lease.Account.ID]++
		lease.Release()
	}
	if seen[first.ID] != 2 || seen[second.ID] != 2 {
		t.Fatalf("balance distribution = %+v, want 2/2", seen)
	}
}

// ---------- 凭据整形 ----------

func TestNormalizeSessionAndCookie(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"s%3Aabcdef0123456789", ""},
		{"abcdef0123456789abcdef0123456789", "abcdef0123456789abcdef0123456789"},
		{"sessionid=abcdef0123456789abcdef0123456789; ttwid=x", "abcdef0123456789abcdef0123456789"},
		{"Bearer abcdef0123456789abcdef0123456789", "abcdef0123456789abcdef0123456789"},
	}
	for _, c := range cases {
		if got := normalizeSessionID(c.raw); got != c.want {
			t.Fatalf("normalizeSessionID(%q) = %q, want %q", c.raw, got, c.want)
		}
	}
	// A bare session id is expanded into the minimum jar Doubao accepts.
	short := normalizeCookieHeader("abc", "abc")
	if short != "sessionid=abc; sessionid_ss=abc" {
		t.Fatalf("short header = %q", short)
	}
	// A complete pasted jar must be preserved verbatim, not rebuilt.
	full := "sessionid=abc; ttwid=def; passport_csrf_token=ghi"
	if got := normalizeCookieHeader(full, "abc"); got != full {
		t.Fatalf("full header = %q, want %q", got, full)
	}
	// Nothing usable at all yields an empty header so the caller can reject it.
	if got := normalizeCookieHeader("", ""); got != "" {
		t.Fatalf("empty header = %q", got)
	}
}

// ---------- 模型目录 ----------

func TestModelCatalogueAndAlias(t *testing.T) {
	a := testApp(t, "http://127.0.0.1:1")
	key := addKey(t, a)

	rec := apiReq(a, key, "GET", "/v1/models", "")
	if rec.Code != 200 {
		t.Fatalf("status = %d", rec.Code)
	}
	var out struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if e := json.Unmarshal(rec.Body.Bytes(), &out); e != nil {
		t.Fatal(e)
	}
	ids := map[string]bool{}
	for _, m := range out.Data {
		ids[m.ID] = true
	}
	for _, want := range []string{DefaultChatModel, DefaultImageModel, DefaultVideoModel} {
		if !ids[want] {
			t.Fatalf("catalogue missing %q: %v", want, ids)
		}
	}

	// Disabling hides a model; an alias replaces its id.
	if e := a.store.setSetting(DefaultImageModel, ModelSetting{Disabled: true}); e != nil {
		t.Fatal(e)
	}
	if e := a.store.setSetting(DefaultVideoModel, ModelSetting{Alias: "video-fast"}); e != nil {
		t.Fatal(e)
	}
	rec = apiReq(a, key, "GET", "/v1/models", "")
	var after struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &after)
	seen := map[string]bool{}
	for _, m := range after.Data {
		seen[m.ID] = true
	}
	if seen[DefaultImageModel] {
		t.Fatal("disabled model still listed")
	}
	if !seen["video-fast"] {
		t.Fatalf("alias not listed: %v", seen)
	}
	// The alias resolves back to the real model.
	if spec, ok := a.resolveModel("video-fast"); !ok || spec.ID != DefaultVideoModel {
		t.Fatalf("alias resolution = %+v ok=%v", spec, ok)
	}
}

func TestRatioFromSize(t *testing.T) {
	cases := map[string]string{
		"1024x1024": "1:1",
		"1792x1024": "16:9",
		"1024x1792": "9:16",
		"640x480":   "",
		"":          "",
	}
	for in, want := range cases {
		if got := ratioFromSize(in); got != want {
			t.Fatalf("ratioFromSize(%q) = %q, want %q", in, got, want)
		}
	}
}

// ---------- 前端资源 ----------

func TestConsoleAssetsServed(t *testing.T) {
	a := testApp(t, "http://127.0.0.1:1")
	for _, path := range []string{"/", "/accounts", "/studio", "/keys", "/usage"} {
		rec := httptest.NewRecorder()
		a.serve(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != 200 {
			t.Fatalf("%s = %d", path, rec.Code)
		}
		csp := rec.Header().Get("Content-Security-Policy")
		if !strings.Contains(csp, "default-src 'self'") {
			t.Fatalf("%s missing CSP", path)
		}
		// Console results are Doubao CDN urls; media must be loadable or the
		// preview silently breaks under the policy.
		for _, directive := range []string{"img-src 'self' https:", "media-src 'self' https:", "frame-ancestors 'none'"} {
			if !strings.Contains(csp, directive) {
				t.Fatalf("%s CSP missing %q: %s", path, directive, csp)
			}
		}
	}
	for _, path := range []string{"/app.js", "/style.css", "/auto-refresh.js"} {
		rec := httptest.NewRecorder()
		a.serve(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != 200 {
			t.Fatalf("%s = %d", path, rec.Code)
		}
		if rec.Body.Len() < 100 {
			t.Fatalf("%s looks like a placeholder (%d bytes)", path, rec.Body.Len())
		}
	}
}

// ---------- 部署细节 ----------

// A deployment that overrides RELAY_LISTEN must not get a false unhealthy
// verdict from its own container health check.
func TestHealthcheckPortResolution(t *testing.T) {
	cases := []struct {
		listen string
		port   string
		want   string
	}{
		{"0.0.0.0:8796", "", "8796"},
		{"127.0.0.1:9000", "8317", "9000"},
		{"", "9100", "9100"},
		{"", "", "8317"},
		// A malformed value falls back rather than crashing the health check.
		{"not-an-address", "8300", "8300"},
	}
	for _, c := range cases {
		t.Setenv("RELAY_LISTEN", c.listen)
		t.Setenv("PORT", c.port)
		if got := healthcheckPort(); got != c.want {
			t.Fatalf("healthcheckPort(listen=%q port=%q) = %q, want %q", c.listen, c.port, got, c.want)
		}
	}
}

// The setup flow captures keygen output with shell substitution, so the value
// must be one clean 32-byte base64 line.
func TestKeygenOutputShape(t *testing.T) {
	key := base64Key()
	raw, e := base64Decode(key)
	if e != nil || len(raw) != 32 {
		t.Fatalf("keygen output is not a 32-byte base64 key: %q", key)
	}
	if strings.ContainsAny(key, "\r\n ") {
		t.Fatalf("keygen output has whitespace: %q", key)
	}
}

// ---------- 登录态校验 ----------

// Doubao 307-redirects /passport/account/info/v2 to its trailing-slash form, and
// a redirect was previously treated as an auth failure. The probe now asks for the
// slash form directly, so there is no redirect in the happy path at all.
func TestProbeAccountRequestsTrailingSlashPath(t *testing.T) {
	var gotPath string
	var gotQuery string
	mux := http.NewServeMux()
	mux.HandleFunc("/passport/account/info/v2/", func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		_ = json.NewEncoder(w).Encode(M{
			"data":    M{"user_id": "9876543210", "screen_name": "豆包用户", "avatar_url": "https://x/a.png"},
			"message": "success",
		})
	})
	// Any request to the bare path would be a regression: the relay must not rely
	// on the redirect at all.
	mux.HandleFunc("/passport/account/info/v2", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("probe used the bare path and would depend on a redirect: %s", r.URL.Path)
		w.WriteHeader(307)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	u := newUpstream(Config{Upstream: srv.URL, Timeout: 10 * time.Second})
	info := u.probeAccount(context.Background(), "sessionid=abc; ttwid=t")
	if !info.OK {
		t.Fatalf("probe failed: %+v", info)
	}
	if gotPath != "/passport/account/info/v2/" {
		t.Fatalf("path = %q", gotPath)
	}
	if info.UserID != "9876543210" || info.Nickname != "豆包用户" {
		t.Fatalf("identity = %+v", info)
	}
	if !strings.Contains(gotQuery, "account_sdk_source=web") {
		t.Fatalf("query = %q", gotQuery)
	}
	if !strings.Contains(gotQuery, "aid=497858") {
		t.Fatalf("query lost the browser identifiers: %q", gotQuery)
	}
}

// Even if the upstream starts redirecting another endpoint, a same-host redirect
// must be followed rather than reported as an auth failure.
func TestHTTPClientFollowsSameHostRedirect(t *testing.T) {
	var finalHits int
	mux := http.NewServeMux()
	mux.HandleFunc("/start", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/final/", http.StatusTemporaryRedirect)
	})
	mux.HandleFunc("/final/", func(w http.ResponseWriter, r *http.Request) {
		finalHits++
		if r.Method != "POST" {
			t.Errorf("307 changed the method to %s", r.Method)
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := newHTTPClient(10 * time.Second)
	resp, e := c.Post(srv.URL+"/start", "application/json", strings.NewReader("{}"))
	if e != nil {
		t.Fatalf("post: %v", e)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || finalHits != 1 {
		t.Fatalf("same-host redirect not followed: status=%d hits=%d", resp.StatusCode, finalHits)
	}
}

// An expired session is HTTP 200 with an error envelope, not an HTTP error. It
// must surface as an explicit expiry so the console says "登录已失效".
func TestProbeAccountDetectsExpiredSession(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(M{
			"data":    M{"description": "会话过期，请重新登录", "error_code": 13, "name": "account_info_error", "user_id": 0},
			"message": "error",
		})
	}))
	defer srv.Close()

	u := newUpstream(Config{Upstream: srv.URL, Timeout: 10 * time.Second})
	info := u.probeAccount(context.Background(), "sessionid=dead; ttwid=t")
	if info.OK {
		t.Fatalf("expired session reported as valid: %+v", info)
	}
	if !info.Expired {
		t.Fatalf("expiry not flagged: %+v", info)
	}
	if !strings.Contains(info.Error, "会话过期") {
		t.Fatalf("error = %q", info.Error)
	}
}

// A redirect that leaves the host is the real "session gone" signal and must not
// be followed.
func TestProbeAccountRejectsCrossHostRedirect(t *testing.T) {
	var reached bool
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached = true
		_ = json.NewEncoder(w).Encode(M{"data": M{"user_id": "1"}})
	}))
	defer evil.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, evil.URL+"/passport/account/info/v2/", http.StatusFound)
	}))
	defer srv.Close()

	u := newUpstream(Config{Upstream: srv.URL, Timeout: 10 * time.Second})
	info := u.probeAccount(context.Background(), "sessionid=abc; ttwid=t")
	if info.OK {
		t.Fatal("cross-host redirect was treated as a valid session")
	}
	if !info.Expired {
		t.Fatalf("cross-host redirect should read as expiry: %+v", info)
	}
	if reached {
		t.Fatal("relay followed a redirect off the upstream host")
	}
}
