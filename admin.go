package main

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// admin is the single entry point for the console API. Cookie sessions plus
// exact Origin validation protect the management surface from CSRF; every
// mutation also requires a JSON content type.
func (a *App) admin(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
			fail(w, 415, "json_required")
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" {
			u, e := url.Parse(origin)
			if e != nil || u.Host != r.Host {
				fail(w, 403, "origin_rejected")
				return
			}
		}
	}

	if r.URL.Path == "/admin/login" && r.Method == "POST" {
		select {
		case a.loginGate <- struct{}{}:
			defer func() { time.AfterFunc(time.Second, func() { <-a.loginGate }) }()
		default:
			fail(w, 429, "login_rate_limited")
			return
		}
		var body struct {
			Password string `json:"password"`
		}
		if decode(w, r, &body) != nil {
			fail(w, 400, "invalid_json")
			return
		}
		if !equal(body.Password, a.cfg.AdminPassword) {
			fail(w, 401, "invalid_admin_password")
			return
		}
		token := secret()
		a.mu.Lock()
		for k, t := range a.adminSessions {
			if time.Now().After(t) {
				delete(a.adminSessions, k)
			}
		}
		if len(a.adminSessions) > 64 {
			a.mu.Unlock()
			fail(w, 429, "too_many_sessions")
			return
		}
		a.adminSessions[token] = time.Now().Add(12 * time.Hour)
		a.mu.Unlock()
		http.SetCookie(w, &http.Cookie{
			Name: "relay_admin", Value: token, Path: "/admin", HttpOnly: true,
			Secure: r.TLS != nil || a.cfg.SecureCookie, SameSite: http.SameSiteStrictMode, MaxAge: 43200,
		})
		writeJSON(w, 200, M{"ok": true})
		return
	}

	// /admin/ping answers whether a valid console session exists without
	// returning any state. The console calls it on load so an anonymous visitor
	// gets a clean login form instead of a 401 in the network log.
	if r.URL.Path == "/admin/ping" && r.Method == "GET" {
		writeJSON(w, 200, M{"ok": true, "logged_in": a.hasAdminSession(r)})
		return
	}

	cookie, e := r.Cookie("relay_admin")
	if e != nil {
		fail(w, 401, "admin_login_required")
		return
	}
	a.mu.Lock()
	expires, ok := a.adminSessions[cookie.Value]
	a.mu.Unlock()
	if !ok || time.Now().After(expires) {
		fail(w, 401, "admin_login_required")
		return
	}

	switch {
	case r.URL.Path == "/admin/logout" && r.Method == "POST":
		a.mu.Lock()
		delete(a.adminSessions, cookie.Value)
		a.mu.Unlock()
		http.SetCookie(w, &http.Cookie{Name: "relay_admin", Path: "/admin", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteStrictMode})
		writeJSON(w, 200, M{"ok": true})
	case r.URL.Path == "/admin/state" && r.Method == "GET":
		a.adminState(w)
	case r.URL.Path == "/admin/session" && r.Method == "POST":
		a.adminImportCookie(w, r)
	case r.URL.Path == "/admin/cdp/status" && r.Method == "GET":
		ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
		defer cancel()
		writeJSON(w, 200, a.client.probeCDP(ctx, a.cfg.CdpURL))
	case r.URL.Path == "/admin/cdp/import" && r.Method == "POST":
		a.adminImportFromBrowser(w, r)

	// Container login: drive a Chromium that runs inside this process's container
	// so the operator can scan the Doubao QR code from the console.
	case r.URL.Path == "/admin/login-browser/start" && r.Method == "POST":
		a.adminLoginBrowserStart(w, r)
	case r.URL.Path == "/admin/login-browser/frame" && r.Method == "GET":
		ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
		defer cancel()
		writeJSON(w, 200, a.browserFrame(ctx))
	case r.URL.Path == "/admin/login-browser/input" && r.Method == "POST":
		a.adminLoginBrowserInput(w, r)
	case r.URL.Path == "/admin/login-browser/import" && r.Method == "POST":
		a.adminLoginBrowserImport(w, r)
	case r.URL.Path == "/admin/login-browser/stop" && r.Method == "POST":
		a.stopLoginBrowser()
		writeJSON(w, 200, M{"ok": true})
	case r.URL.Path == "/admin/account" && r.Method == "POST":
		a.adminAccount(w, r)
	case r.URL.Path == "/admin/account/check" && r.Method == "POST":
		a.adminCheckAccount(w, r)
	case r.URL.Path == "/admin/account-mode" && r.Method == "POST":
		a.adminAccountMode(w, r)
	case r.URL.Path == "/admin/model" && r.Method == "POST":
		a.adminModel(w, r)
	case r.URL.Path == "/admin/key" && r.Method == "POST":
		a.adminKey(w, r)
	case r.URL.Path == "/admin/usage/clear" && r.Method == "POST":
		if e := a.store.clearUsage(); e != nil {
			fail(w, 500, "storage_write_failed")
			return
		}
		writeJSON(w, 200, M{"ok": true})
	case r.URL.Path == "/admin/try" && r.Method == "POST":
		a.adminTry(w, r)
	default:
		http.NotFound(w, r)
	}
}

// adminState is the whole console payload. Credentials are never included: rows
// expose only a masked tail so an operator can tell accounts apart.
func (a *App) adminState(w http.ResponseWriter) {
	accounts := a.store.all()
	busy := a.busyByAccount()
	rows := make([]M, 0, len(accounts))
	for _, acc := range accounts {
		row := M{
			"id":              acc.ID,
			"name":            acc.Name,
			"enabled":         acc.Enabled,
			"source":          acc.Source,
			"session_tail":    tail(acc.SessionID, 6),
			"has_full_cookie": strings.Count(acc.CookieHeader, ";") >= 3,
			"cookie_count":    countCookies(acc.CookieHeader),
			"user_id":         acc.UserID,
			"nickname":        acc.Nickname,
			"created":         acc.Created,
			"updated":         acc.Updated,
			"check":           acc.Check,
			"exhausted":       acc.Exhausted,
			"exhaust_reason":  acc.ExhaustReason,
			"exhausted_at":    acc.ExhaustedAt,
			"busy":            busy[acc.ID],
		}
		if until, ok := a.coolingUntil(acc.ID); ok {
			row["cooling_until"] = until.UTC()
		}
		if failure := a.failureFor(acc.ID); len(failure) > 0 {
			row["last_failure"] = failure
		}
		rows = append(rows, row)
	}

	keys := []M{}
	for _, k := range a.store.keys() {
		keys = append(keys, M{
			"id": k.ID, "name": k.Name, "enabled": k.Enabled,
			"suffix": tail(k.Secret, 6), "created": k.Created,
		})
	}

	settings := a.store.settings()
	writeJSON(w, 200, M{
		"accounts":     rows,
		"account_mode": a.poolMode(),
		"keys":         keys,
		"settings":     settings,
		"usage":        a.store.usage(),
		"catalogue":    catalogue,
		"default_models": M{
			"chat":  DefaultChatModel,
			"image": DefaultImageModel,
			"video": DefaultVideoModel,
		},
		"in_flight":       a.inflight(),
		"max_concurrent":  a.cfg.Concurrency,
		"cdp_enabled":     a.cfg.CdpURL != "",
		"cdp_endpoint":    a.cfg.CdpURL,
		"version":         a.cfg.Version,
		"queue_wait_ms":   a.cfg.QueueWait.Milliseconds(),
		"image_timeout_s": int(a.cfg.ImageTimeout.Seconds()),
		"video_timeout_s": int(a.cfg.VideoTimeout.Seconds()),
	})
}

func tail(v string, n int) string {
	if len(v) <= n {
		return v
	}
	return v[len(v)-n:]
}

func countCookies(header string) int {
	if strings.TrimSpace(header) == "" {
		return 0
	}
	parts := strings.Split(header, ";")
	n := 0
	for _, p := range parts {
		if strings.Contains(p, "=") {
			n++
		}
	}
	return n
}

// hasAdminSession reports whether the request carries a live console session.
func (a *App) hasAdminSession(r *http.Request) bool {
	cookie, e := r.Cookie("relay_admin")
	if e != nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	expires, ok := a.adminSessions[cookie.Value]
	return ok && time.Now().Before(expires)
}

// ---------- 容器内浏览器登录 ----------

func (a *App) adminLoginBrowserStart(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	sess, e := a.startLoginBrowser(ctx)
	if e != nil {
		failWithMessage(w, 503, "browser_start_failed", "upstream_error", errText(e))
		return
	}
	writeJSON(w, 200, M{"ok": true, "width": sess.viewportW, "height": sess.viewportH})
}

func (a *App) adminLoginBrowserInput(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Action string  `json:"action"`
		X      float64 `json:"x"`
		Y      float64 `json:"y"`
		Text   string  `json:"text"`
		Key    string  `json:"key"`
		URL    string  `json:"url"`
	}
	if decode(w, r, &body) != nil {
		fail(w, 400, "invalid_json")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	var e error
	switch body.Action {
	case "click":
		e = a.clickAt(ctx, body.X, body.Y)
	case "type":
		if len(body.Text) > 512 {
			failWithMessage(w, 400, "text_too_long", "invalid_request", "一次最多输入 512 个字符")
			return
		}
		e = a.typeText(ctx, body.Text)
	case "key":
		e = a.pressKey(ctx, body.Key)
	case "navigate":
		e = a.navigate(ctx, body.URL)
	default:
		fail(w, 400, "invalid_action")
		return
	}
	if e != nil {
		failWithMessage(w, 502, "browser_input_failed", "upstream_error", errText(e))
		return
	}
	writeJSON(w, 200, M{"ok": true})
}

func (a *App) adminLoginBrowserImport(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name string `json:"name"`
	}
	_ = decode(w, r, &body)
	result, e := a.importFromLoginBrowser(r.Context(), body.Name)
	if e != nil {
		failWithMessage(w, 400, "import_failed", "invalid_request", errText(e))
		return
	}
	// The browser is single-purpose; reclaim it as soon as the credential is safe.
	a.stopLoginBrowser()
	writeJSON(w, 200, result)
}
