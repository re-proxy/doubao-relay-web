package main

import (
	"context"
	"errors"
	"net/http"
	neturl "net/url"
	"regexp"
	"strings"
	"time"
)

// normalizeSessionID extracts the sessionid out of whatever the operator
// pasted: a bare id, a whole cookie line, or a Cookie: prefix.
func normalizeSessionID(raw string) string {
	text := strings.TrimSpace(raw)
	if text == "" {
		return ""
	}
	if regexp.MustCompile(`^[a-f0-9]{16,64}$`).MatchString(text) {
		return text
	}
	if m := regexp.MustCompile(`(?:^|[;\s])sessionid=([^;\s]+)`).FindStringSubmatch(text); m != nil {
		if v, e := neturl.QueryUnescape(m[1]); e == nil {
			return v
		}
		return m[1]
	}
	if m := regexp.MustCompile(`sessionid_ss=([^;\s]+)`).FindStringSubmatch(text); m != nil {
		return m[1]
	}
	if strings.HasPrefix(strings.ToLower(text), "bearer ") {
		return normalizeSessionID(strings.TrimSpace(text[7:]))
	}
	return ""
}

// normalizeCookieHeader keeps a pasted cookie line usable and rejects values that
// are obviously just a session id, which Doubao's risk control will refuse.
func normalizeCookieHeader(raw, sessionID string) string {
	text := strings.TrimSpace(raw)
	if strings.Contains(text, "=") && strings.Contains(text, ";") {
		return text
	}
	if strings.Contains(text, "=") && strings.Contains(text, "sessionid=") {
		return text
	}
	if sessionID != "" {
		return "sessionid=" + sessionID + "; sessionid_ss=" + sessionID
	}
	return ""
}

func (a *App) adminImportCookie(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Cookie    string `json:"cookie"`
		SessionID string `json:"session_id"`
		Name      string `json:"name"`
	}
	if decode(w, r, &body) != nil {
		fail(w, 400, "invalid_json")
		return
	}
	raw := firstNonEmpty(body.Cookie, body.SessionID)
	sessionID := normalizeSessionID(raw)
	if sessionID == "" {
		failWithMessage(w, 400, "invalid_cookie", "invalid_request", "没有找到 sessionid：请粘贴浏览器里整段 Cookie")
		return
	}
	cookieHeader := normalizeCookieHeader(body.Cookie, sessionID)
	if cookieHeader == "" {
		failWithMessage(w, 400, "incomplete_cookie", "invalid_request", "缺少完整 Cookie：除 sessionid 外还需要 ttwid、passport_csrf_token 等")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	a.saveCredential(ctx, w, credentialInput{
		SessionID: sessionID, CookieHeader: cookieHeader, Name: body.Name, Source: "cookie",
	})
}

// adminImportFromBrowser pulls the live cookie jar out of a Chrome/Edge that is
// already signed in to Doubao. This is the intended login path: the operator
// clicks one button instead of mining DevTools.
func (a *App) adminImportFromBrowser(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name     string `json:"name"`
		Endpoint string `json:"endpoint"`
	}
	// An empty body is valid: the endpoint comes from configuration.
	_ = decode(w, r, &body)

	endpoint := firstNonEmpty(strings.TrimSpace(body.Endpoint), a.cfg.CdpURL)
	if endpoint == "" {
		failWithMessage(w, 400, "cdp_not_configured", "invalid_request",
			"还没有配置调试浏览器：请在 .env 设置 DOUBAO_CDP_URL，例如 http://127.0.0.1:9222")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 40*time.Second)
	defer cancel()

	cookies, targetURL, e := readDoubaoCookies(ctx, endpoint)
	if e != nil {
		failWithMessage(w, 502, "cdp_read_failed", "upstream_error", errText(e))
		return
	}
	sessionID := cookieSessionID(cookies)
	if sessionID == "" {
		failWithMessage(w, 400, "no_session_cookie", "invalid_request",
			"调试浏览器里没有 sessionid：请先在 "+firstNonEmpty(targetURL, "豆包页面")+" 登录豆包")
		return
	}
	cookieHeader := cookieHeaderFrom(cookies)
	if countCookies(cookieHeader) < 2 {
		failWithMessage(w, 400, "incomplete_cookie", "invalid_request", "读到的 Cookie 太少，请确认调试浏览器已完整登录豆包")
		return
	}
	a.saveCredential(ctx, w, credentialInput{
		SessionID:    sessionID,
		CookieHeader: cookieHeader,
		Name:         body.Name,
		Source:       "cdp",
		TargetURL:    targetURL,
	})
}

// credentialInput is one validated login to persist.
type credentialInput struct {
	SessionID    string
	CookieHeader string
	Name         string
	Source       string
	TargetURL    string
}

// saveCredential probes a login and stores it, updating the existing row when the
// same login is imported again. Both the manual paste and the browser import end
// here so they cannot drift apart.
func (a *App) saveCredential(ctx context.Context, w http.ResponseWriter, in credentialInput) {
	out, e := a.saveCredentialValue(ctx, in)
	if e != nil {
		fail(w, 500, errText(e))
		return
	}
	writeJSON(w, 200, out)
}

// saveCredentialValue stores or refreshes the account behind in and reports the
// outcome as a map. It carries no http.ResponseWriter so that a login flow which
// is not an HTTP handler (QR import) can reuse the exact same persistence path.
func (a *App) saveCredentialValue(ctx context.Context, in credentialInput) (M, error) {
	info := a.client.probeAccount(ctx, in.CookieHeader)

	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = firstNonEmpty(info.Nickname, "豆包 "+tail(in.SessionID, 6))
	}
	now := nowUnix()

	if existing, ok := a.store.findBySession(in.SessionID); ok {
		existing.CookieHeader = in.CookieHeader
		existing.Name = name
		existing.Updated = now
		existing.Source = in.Source
		existing.Check = checkRecord(info)
		if info.OK {
			existing.UserID = info.UserID
			existing.Nickname = info.Nickname
			existing.Exhausted, existing.ExhaustReason, existing.ExhaustedAt = false, "", 0
		}
		if e := a.store.putAccount(existing); e != nil {
			return nil, errors.New("写入账号失败")
		}
		a.clearCooldown(existing.ID)
		return M{"ok": true, "id": existing.ID, "replaced": true, "check": info, "cookie_count": countCookies(in.CookieHeader)}, nil
	}

	acc := Account{
		ID:           randomID(),
		Name:         name,
		Enabled:      true,
		SessionID:    in.SessionID,
		CookieHeader: in.CookieHeader,
		UserID:       info.UserID,
		Nickname:     info.Nickname,
		Source:       in.Source,
		Created:      now,
		Updated:      now,
		Check:        checkRecord(info),
	}
	if e := a.store.putAccount(acc); e != nil {
		return nil, errors.New("写入账号失败")
	}
	return M{"ok": true, "id": acc.ID, "check": info, "cookie_count": countCookies(in.CookieHeader)}, nil
}

func checkRecord(info AccountInfo) M {
	rec := M{"ok": info.OK, "checked_at": time.Now().UTC()}
	if info.OK {
		rec["user_id"] = info.UserID
		rec["nickname"] = info.Nickname
	} else {
		rec["error"] = firstNonEmpty(info.Error, "验证失败")
	}
	return rec
}

func (a *App) adminAccount(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID     string `json:"id"`
		Action string `json:"action"`
		Name   string `json:"name"`
		Delta  int    `json:"delta"`
	}
	if decode(w, r, &body) != nil {
		fail(w, 400, "invalid_json")
		return
	}
	switch body.Action {
	case "move", "top":
		if body.Action == "move" && body.Delta != 1 && body.Delta != -1 {
			fail(w, 400, "invalid_delta")
			return
		}
		var ok bool
		var e error
		if body.Action == "top" {
			ok, e = a.store.moveToTop(body.ID)
		} else {
			ok, e = a.store.moveAccount(body.ID, body.Delta)
		}
		if e != nil {
			fail(w, 500, "storage_write_failed")
			return
		}
		if !ok {
			fail(w, 404, "account_not_found")
			return
		}
		writeJSON(w, 200, M{"ok": true})
		return
	case "recover-all":
		recovered, e := a.store.clearAllExhausted()
		if e != nil {
			fail(w, 500, "storage_write_failed")
			return
		}
		writeJSON(w, 200, M{"ok": true, "recovered": recovered})
		return
	case "recover":
		ok, e := a.store.clearExhausted(body.ID)
		if e != nil {
			fail(w, 500, "storage_write_failed")
			return
		}
		if !ok {
			fail(w, 404, "account_not_found")
			return
		}
		writeJSON(w, 200, M{"ok": true})
		return
	}

	// Deleting a credential a live request is using would break that request.
	if body.Action == "delete" && a.inflight() > 0 {
		fail(w, 409, "requests_in_flight")
		return
	}
	switch body.Action {
	case "rename":
		name := strings.TrimSpace(body.Name)
		if name == "" || len([]rune(name)) > 60 {
			fail(w, 400, "invalid_name")
			return
		}
		ok, e := a.store.rename(body.ID, name)
		if e != nil {
			fail(w, 500, "storage_write_failed")
			return
		}
		if !ok {
			fail(w, 404, "account_not_found")
			return
		}
	case "enable", "disable":
		ok, e := a.store.setEnabled(body.ID, body.Action == "enable")
		if e != nil {
			fail(w, 500, "storage_write_failed")
			return
		}
		if !ok {
			fail(w, 404, "account_not_found")
			return
		}
		if body.Action == "enable" {
			a.clearCooldown(body.ID)
		}
	case "delete":
		if _, ok := a.store.find(body.ID); !ok {
			fail(w, 404, "account_not_found")
			return
		}
		if e := a.store.removeAccount(body.ID); e != nil {
			fail(w, 500, "storage_write_failed")
			return
		}
	default:
		fail(w, 400, "invalid_action")
		return
	}
	writeJSON(w, 200, M{"ok": true})
}

func (a *App) adminCheckAccount(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID string `json:"id"`
	}
	if decode(w, r, &body) != nil {
		fail(w, 400, "invalid_json")
		return
	}
	acc, ok := a.store.find(body.ID)
	if !ok {
		fail(w, 404, "account_not_found")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	info := a.client.probeAccount(ctx, acc.CookieHeader)
	if e := a.store.touchAccount(acc.ID, checkRecord(info)); e != nil {
		a.logf("写入账号验证结果失败：%v", e)
	}
	if info.OK {
		_, _ = a.store.clearExhausted(acc.ID)
		a.clearCooldown(acc.ID)
	}
	writeJSON(w, 200, M{"ok": info.OK, "check": checkRecord(info)})
}

func (a *App) adminAccountMode(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Mode string `json:"mode"`
	}
	if decode(w, r, &body) != nil || (body.Mode != AccountModeFailover && body.Mode != AccountModeBalance) {
		fail(w, 400, "invalid_account_mode")
		return
	}
	if e := a.store.setAccountMode(body.Mode); e != nil {
		fail(w, 500, "storage_write_failed")
		return
	}
	writeJSON(w, 200, M{"ok": true, "mode": body.Mode})
}

func (a *App) adminModel(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID      string       `json:"id"`
		Setting ModelSetting `json:"setting"`
	}
	if decode(w, r, &body) != nil || body.ID == "" || len([]rune(body.Setting.Alias)) > 120 {
		fail(w, 400, "invalid_model_setting")
		return
	}
	if _, ok := findSpec(body.ID); !ok {
		fail(w, 404, "model_not_found")
		return
	}
	if e := a.store.setSetting(body.ID, body.Setting); e != nil {
		fail(w, 500, "storage_write_failed")
		return
	}
	writeJSON(w, 200, M{"ok": true})
}

func (a *App) adminKey(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Action  string `json:"action"`
		Name    string `json:"name"`
		ID      string `json:"id"`
		Enabled *bool  `json:"enabled"`
	}
	if decode(w, r, &body) != nil {
		fail(w, 400, "invalid_json")
		return
	}
	switch body.Action {
	case "create":
		name := strings.TrimSpace(body.Name)
		if name == "" {
			name = "客户端密钥"
		}
		if len([]rune(name)) > 60 {
			fail(w, 400, "invalid_name")
			return
		}
		k, e := a.store.createKey(name)
		if e != nil {
			if errors.Is(e, errKeyLimit) {
				fail(w, 400, "key_limit_reached")
				return
			}
			fail(w, 500, "storage_write_failed")
			return
		}
		// The secret is returned exactly once, on creation.
		writeJSON(w, 200, M{"ok": true, "key": M{"id": k.ID, "name": k.Name, "secret": k.Secret}})
	case "delete":
		ok, e := a.store.removeKey(body.ID)
		if e != nil {
			fail(w, 500, "storage_write_failed")
			return
		}
		if !ok {
			fail(w, 404, "key_not_found")
			return
		}
		writeJSON(w, 200, M{"ok": true})
	case "toggle":
		if body.Enabled == nil {
			fail(w, 400, "invalid_json")
			return
		}
		ok, e := a.store.toggleKey(body.ID, *body.Enabled)
		if e != nil {
			fail(w, 500, "storage_write_failed")
			return
		}
		if !ok {
			fail(w, 404, "key_not_found")
			return
		}
		writeJSON(w, 200, M{"ok": true})
	default:
		fail(w, 400, "invalid_action")
	}
}

// adminTry runs one generation from the console. It reuses the same upstream
// path as the public API so the console never proves something the API cannot do.
func (a *App) adminTry(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Kind     string   `json:"kind"`
		Prompt   string   `json:"prompt"`
		Model    string   `json:"model"`
		Ratio    string   `json:"ratio"`
		Duration int      `json:"duration"`
		Images   []string `json:"images"`
	}
	if decode(w, r, &body) != nil {
		fail(w, 400, "invalid_json")
		return
	}
	if strings.TrimSpace(body.Prompt) == "" {
		failWithMessage(w, 400, "missing_prompt", "invalid_request", "prompt 不能为空")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), a.cfg.VideoTimeout)
	defer cancel()
	started := time.Now()

	switch body.Kind {
	case "image":
		model, _ := findSpec(firstNonEmpty(body.Model, DefaultImageModel))
		lease, e := a.pick(ctx, map[string]bool{})
		if e != nil {
			writeJSON(w, 503, M{"ok": false, "error": errText(e)})
			return
		}
		defer lease.Release()
		urls, e := a.client.generateImage(ctx, lease.Account.CookieHeader, imageParams{
			Prompt: body.Prompt, Model: model.ID, Ratio: firstNonEmpty(body.Ratio, "1:1"), Style: "默认", Refs: body.Images,
		}, a.cfg.ImageTimeout)
		if e != nil {
			a.recordFailure(lease.Account.ID, asUpstreamErr(e))
			a.recordUsage(Usage{Time: time.Now(), Kind: "image", Model: model.ID, Account: lease.Account.Nickname, Success: false, Status: statusFor(kindOf(e)), DurationMS: time.Since(started).Milliseconds(), Detail: errText(e)})
			writeJSON(w, 200, M{"ok": false, "error": errText(e)})
			return
		}
		a.clearCooldown(lease.Account.ID)
		a.recordUsage(Usage{Time: time.Now(), Kind: "image", Model: model.ID, Account: lease.Account.Nickname, Success: true, Status: 200, DurationMS: time.Since(started).Milliseconds(), Images: urls})
		writeJSON(w, 200, M{"ok": true, "urls": urls, "model": model.ID, "account": lease.Account.Name})

	case "video":
		model, _ := findSpec(firstNonEmpty(body.Model, DefaultVideoModel))
		lease, e := a.pick(ctx, map[string]bool{})
		if e != nil {
			writeJSON(w, 503, M{"ok": false, "error": errText(e)})
			return
		}
		defer lease.Release()
		res, e := a.client.generateVideo(ctx, lease.Account.CookieHeader, videoParams{
			Prompt: body.Prompt, Model: model.ID, Duration: clampDuration(body.Duration), Ratio: normalizeRatio(body.Ratio),
		}, a.cfg.VideoTimeout)
		if e != nil {
			a.recordFailure(lease.Account.ID, asUpstreamErr(e))
			a.recordUsage(Usage{Time: time.Now(), Kind: "video", Model: model.ID, Account: lease.Account.Nickname, Success: false, Status: statusFor(kindOf(e)), DurationMS: time.Since(started).Milliseconds(), Detail: errText(e)})
			writeJSON(w, 200, M{"ok": false, "error": errText(e)})
			return
		}
		a.clearCooldown(lease.Account.ID)
		a.recordUsage(Usage{Time: time.Now(), Kind: "video", Model: model.ID, Account: lease.Account.Nickname, Success: true, Status: 200, DurationMS: time.Since(started).Milliseconds(), Images: urlsOf(res.URL)})
		writeJSON(w, 200, M{"ok": true, "urls": urlsOf(res.URL), "cover": res.CoverURL, "model": model.ID, "account": lease.Account.Name, "task_id": res.TaskID})

	default:
		lease, e := a.pick(ctx, map[string]bool{})
		if e != nil {
			writeJSON(w, 503, M{"ok": false, "error": errText(e)})
			return
		}
		defer lease.Release()
		res, e := a.client.chat(ctx, lease.Account.CookieHeader, body.Prompt, a.cfg.Timeout, nil)
		if e != nil {
			a.recordFailure(lease.Account.ID, asUpstreamErr(e))
			a.recordUsage(Usage{Time: time.Now(), Kind: "chat", Model: DefaultChatModel, Account: lease.Account.Nickname, Success: false, Status: statusFor(kindOf(e)), DurationMS: time.Since(started).Milliseconds(), Detail: errText(e)})
			writeJSON(w, 200, M{"ok": false, "error": errText(e)})
			return
		}
		a.clearCooldown(lease.Account.ID)
		a.recordUsage(Usage{Time: time.Now(), Kind: "chat", Model: DefaultChatModel, Account: lease.Account.Nickname, Success: true, Status: 200, DurationMS: time.Since(started).Milliseconds(), Result: snippet(res.Text, 160)})
		writeJSON(w, 200, M{"ok": true, "text": res.Text, "account": lease.Account.Name})
	}
}
