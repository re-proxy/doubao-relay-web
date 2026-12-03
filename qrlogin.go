package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"sync"
	"time"
)

// QR login without a browser.
//
// The first implementation drove a headless Chromium inside the container and
// streamed its viewport to the admin page. It worked, but it made the image
// ~880MB and kept a browser process alive for every login: far too heavy for a
// web service that otherwise needs nothing but a static binary.
//
// Doubao's passport service exposes the same QR login the web page uses, as two
// plain JSON endpoints:
//
//	GET  /passport/web/get_qrcode/     -> fresh PNG QR + token (+ 60s expire_time)
//	GET  /passport/web/check_qrconnect/ -> {status: new|scanned|confirmed|expired}
//
// The browser's only real job was fetching those two endpoints and forwarding the
// picture, so the relay does it directly: the QR is rendered as an <img>, the
// admin page polls the status endpoint, and the phone does the rest. No Chromium,
// no screenshot pipeline, no click forwarding.

const (
	// qrPathNew issues a fresh QR code.
	qrPathNew = "/passport/web/get_qrcode/"
	// qrPathStatus polls one token. It answers {"status": ...}.
	qrPathStatus = "/passport/web/check_qrconnect/"
	// qrNextURL is the landing page a successful scan returns to. The endpoint
	// rejects the request with "缺少参数" when it is missing.
	qrNextURL = "https://www.doubao.com/chat/"

	// qrTokenTTL bounds how long the admin page may reuse one token. The server
	// advertises expire_time ~60s; polling past it yields 非法请求 (2035), so the
	// relay rotates on its own clock rather than waiting to be told.
	qrTokenTTL = 55 * time.Second
	// qrSessionIdle drops an abandoned login so a forgotten tab does not keep
	// hammering upstream.
	qrSessionIdle = 10 * time.Minute
)

// qrStatus values reported by check_qrconnect. "confirmed" is the terminal
// success state that carries the redirect used to mint the session cookie.
const (
	qrStatusNew       = "new"
	qrStatusScanned   = "scanned"
	qrStatusConfirmed = "confirmed"
	qrStatusExpired   = "expired"
	qrStatusCanceled  = "canceled"
)

// qrLoginSession is one in-flight QR login. It holds the passport cookie jar
// because the CSRF token issued with the QR must accompany later calls, and the
// jar is where passport puts the session cookie after a confirmed scan.
type qrLoginSession struct {
	mu        sync.Mutex
	client    *http.Client
	token     string
	image     string // data URI, ready to drop into <img src>
	issuedAt  time.Time
	status    string
	redirect  string
	cookie    string
	loggedIn  bool
	error     string
	lastTouch time.Time
}

// qrPayload is the get_qrcode response. Only the fields the relay acts on are
// decoded; the rest (copywriting, web_name) is presentation copy for the page.
type qrPayload struct {
	Data struct {
		Token      string `json:"token"`
		Qrcode     string `json:"qrcode"`
		ExpireTime int64  `json:"expire_time"`
		ErrorCode  int    `json:"error_code"`
		Desc       string `json:"description"`
	} `json:"data"`
	Message string `json:"message"`
}

// qrStatusPayload is the check_qrconnect response. The redirect that mints the
// session arrives only in the confirmed state, so every other field is optional.
type qrStatusPayload struct {
	Data struct {
		Status     string `json:"status"`
		ErrorCode  int    `json:"error_code"`
		Desc       string `json:"description"`
		Redirect   string `json:"redirect_url"`
		Extra      string `json:"extra"`
		ScanAppID  int    `json:"scan_app_id"`
		Token      string `json:"token"`
		ExpireTime int64  `json:"expire_time"`
	} `json:"data"`
	Message string `json:"message"`
}

// newQRLogin starts a session with its own cookie jar, mirroring the browser the
// old implementation drove: passport issues a CSRF cookie on the QR request and
// rejects later calls that cannot present it.
func (a *App) newQRLogin() (*qrLoginSession, error) {
	jar, e := cookiejar.New(nil)
	if e != nil {
		return nil, e
	}
	s := &qrLoginSession{
		client: &http.Client{
			Jar:     jar,
			Timeout: 15 * time.Second,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				// Only same-host redirects are meaningful here; anything else is
				// an attempt to move the login flow onto another origin.
				if len(via) >= 4 {
					return http.ErrUseLastResponse
				}
				if req.URL.Host != via[0].URL.Host {
					return http.ErrUseLastResponse
				}
				return nil
			},
		},
		status:    qrStatusNew,
		lastTouch: time.Now(),
	}
	if e := s.refresh(context.Background(), a.cfg.Upstream); e != nil {
		return nil, e
	}
	return s, nil
}

// refresh asks for a new QR image. A stale token cannot be revived: once it
// expires the status endpoint answers 非法请求, so rotation always starts from a
// brand new token.
func (s *qrLoginSession) refresh(ctx context.Context, base string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.refreshLocked(ctx, base)
}

func (s *qrLoginSession) refreshLocked(ctx context.Context, base string) error {
	target := base + qrPathNew + "?" + url.Values{
		"aid":  {doubaoAid},
		"next": {qrNextURL},
	}.Encode()
	req, e := http.NewRequestWithContext(ctx, "GET", target, nil)
	if e != nil {
		return e
	}
	setBrowserHeaders(req)
	resp, e := s.client.Do(req)
	if e != nil {
		return errors.New("无法连接豆包登录服务：" + e.Error())
	}
	defer resp.Body.Close()
	body, e := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if e != nil {
		return errors.New("读取登录二维码失败")
	}
	var p qrPayload
	if e := json.Unmarshal(body, &p); e != nil {
		return errors.New("登录服务返回了无法解析的内容")
	}
	if p.Data.ErrorCode != 0 || p.Data.Token == "" || p.Data.Qrcode == "" {
		return errors.New("获取二维码失败：" + firstNonEmpty(p.Data.Desc, p.Message, "未知错误"))
	}
	s.token = p.Data.Token
	s.image = p.Data.Qrcode
	s.issuedAt = time.Now()
	s.status = qrStatusNew
	s.redirect = ""
	s.cookie = ""
	s.loggedIn = false
	s.error = ""
	s.lastTouch = time.Now()
	return nil
}

// poll asks upstream for the current state of this token and, once the scan is
// confirmed, follows the returned redirect to collect the session cookie.
func (s *qrLoginSession) poll(ctx context.Context, base string) error {
	s.mu.Lock()
	token := s.token
	age := time.Since(s.issuedAt)
	loggedIn := s.loggedIn
	s.lastTouch = time.Now()
	s.mu.Unlock()

	if loggedIn {
		return nil
	}
	if token == "" || age > qrTokenTTL {
		return s.refresh(ctx, base)
	}

	target := base + qrPathStatus + "?" + url.Values{
		"aid":   {doubaoAid},
		"next":  {qrNextURL},
		"token": {token},
	}.Encode()
	req, e := http.NewRequestWithContext(ctx, "GET", target, nil)
	if e != nil {
		return e
	}
	setBrowserHeaders(req)
	// passport rejects a call without this header with 非法请求 (2035) — the same
	// code an expired token returns, so omitting it looks like instant expiry and
	// makes every poll rotate the QR. The jar holds the token issued with the QR.
	if csrf := s.csrfToken(base); csrf != "" {
		req.Header.Set("x-tt-passport-csrf-token", csrf)
	}
	resp, e := s.client.Do(req)
	if e != nil {
		return errors.New("无法连接豆包登录服务")
	}
	defer resp.Body.Close()
	body, e := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if e != nil {
		return errors.New("读取登录状态失败")
	}
	var p qrStatusPayload
	if e := json.Unmarshal(body, &p); e != nil {
		return errors.New("登录服务返回了无法解析的内容")
	}

	// 2035 is what an expired or rotated token returns; a fresh code is the
	// useful answer for the operator, not an error banner.
	if p.Data.ErrorCode == 2035 || p.Data.Status == qrStatusExpired {
		return s.refresh(ctx, base)
	}
	if p.Data.ErrorCode != 0 {
		s.mu.Lock()
		s.error = firstNonEmpty(p.Data.Desc, p.Message, "登录服务返回错误")
		s.mu.Unlock()
		return nil
	}

	switch p.Data.Status {
	case qrStatusNew, qrStatusScanned, qrStatusCanceled:
		s.mu.Lock()
		s.status = p.Data.Status
		s.mu.Unlock()
	case qrStatusConfirmed:
		return s.finish(ctx, base, p.Data.Redirect)
	default:
		// An unknown state is not proof of failure; keep the last known status
		// so a new upstream value does not turn into a spurious error.
	}
	return nil
}

// finish turns a confirmed scan into a usable cookie jar. The redirect leads to
// passport's web_login_success page, which is where the browser would land and
// where Set-Cookie carries sessionid.
func (s *qrLoginSession) finish(ctx context.Context, base, redirect string) error {
	if redirect == "" {
		s.mu.Lock()
		s.status = qrStatusConfirmed
		s.mu.Unlock()
		return nil
	}
	target := redirect
	if strings.HasPrefix(target, "/") {
		target = base + target
	}
	req, e := http.NewRequestWithContext(ctx, "GET", target, nil)
	if e != nil {
		return e
	}
	setBrowserHeaders(req)
	resp, e := s.client.Do(req)
	if e != nil {
		s.mu.Lock()
		s.error = "登录已确认，但获取会话失败：" + e.Error()
		s.mu.Unlock()
		return nil
	}
	resp.Body.Close()

	cookie := s.cookieHeader(base)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.redirect = redirect
	if sessionIDFromHeader(cookie) == "" {
		s.status = qrStatusConfirmed
		s.error = "登录已确认，但豆包没有下发 sessionid，请重新扫码"
		return nil
	}
	s.cookie = cookie
	s.loggedIn = true
	s.status = qrStatusConfirmed
	s.error = ""
	return nil
}

// cookieHeader renders the jar as a Cookie header, restricted to the upstream
// host so unrelated cookies cannot leak into the account record.
func (s *qrLoginSession) cookieHeader(base string) string {
	u, e := url.Parse(base)
	if e != nil {
		return ""
	}
	var parts []string
	for _, c := range s.client.Jar.Cookies(u) {
		if c.Name == "" || c.Value == "" {
			continue
		}
		parts = append(parts, c.Name+"="+c.Value)
	}
	return strings.Join(parts, "; ")
}

// statusView is the admin-facing snapshot. It never exposes the token: the page
// only needs the picture and the state.
type qrStatusView struct {
	Running   bool   `json:"running"`
	Status    string `json:"status"`
	Image     string `json:"image"`
	Scanned   bool   `json:"scanned"`
	LoggedIn  bool   `json:"logged_in"`
	CookieN   int    `json:"cookie_count"`
	Error     string `json:"error,omitempty"`
	ExpiresIn int    `json:"expires_in"`
}

func (s *qrLoginSession) view() qrStatusView {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := qrStatusView{
		Running:  true,
		Status:   s.status,
		Image:    s.image,
		Scanned:  s.status == qrStatusScanned,
		LoggedIn: s.loggedIn,
		CookieN:  countCookies(s.cookie),
		Error:    s.error,
	}
	if !s.loggedIn {
		if left := qrTokenTTL - time.Since(s.issuedAt); left > 0 {
			v.ExpiresIn = int(left.Round(time.Second).Seconds())
		}
	}
	return v
}

// currentQR returns the live session, dropping one that was abandoned.
func (a *App) currentQR() *qrLoginSession {
	a.loginMu.Lock()
	defer a.loginMu.Unlock()
	if a.qrLogin == nil {
		return nil
	}
	if time.Since(a.qrLogin.lastTouch) > qrSessionIdle {
		a.qrLogin = nil
		return nil
	}
	return a.qrLogin
}

// startQRLogin reuses a live session so reopening the page does not burn a new
// token, and rotates the image if the old one has aged out.
func (a *App) startQRLogin(ctx context.Context) (*qrLoginSession, error) {
	if s := a.currentQR(); s != nil {
		s.mu.Lock()
		aged := !s.loggedIn && time.Since(s.issuedAt) > qrTokenTTL
		s.mu.Unlock()
		if !aged {
			return s, nil
		}
		if e := s.refresh(ctx, a.cfg.Upstream); e == nil {
			return s, nil
		}
	}
	a.stopQRLogin()
	s, e := a.newQRLogin()
	if e != nil {
		return nil, e
	}
	a.loginMu.Lock()
	a.qrLogin = s
	a.loginMu.Unlock()
	return s, nil
}

func (a *App) stopQRLogin() {
	a.loginMu.Lock()
	a.qrLogin = nil
	a.loginMu.Unlock()
}

// importFromQR stores the account behind a completed scan.
func (a *App) importFromQR(ctx context.Context, name string) (M, error) {
	s := a.currentQR()
	if s == nil {
		return nil, errors.New("请先启动扫码登录")
	}
	s.mu.Lock()
	cookie := s.cookie
	loggedIn := s.loggedIn
	s.mu.Unlock()
	if !loggedIn || sessionIDFromHeader(cookie) == "" {
		return nil, errors.New("还没有完成扫码登录")
	}
	out, e := a.saveCredentialValue(ctx, credentialInput{
		SessionID:    sessionIDFromHeader(cookie),
		CookieHeader: cookie,
		Name:         name,
		Source:       "qr",
	})
	if e != nil {
		return nil, e
	}
	// The jar is spent once the account is stored; keeping it would leave a
	// second live login for the same session.
	a.stopQRLogin()
	return out, nil
}

// csrfToken reads passport's CSRF cookie out of the jar. Passport sets it on the
// get_qrcode call; presenting it is what separates "this is the client that asked
// for the code" from "some other caller guessing tokens".
func (s *qrLoginSession) csrfToken(base string) string {
	u, e := url.Parse(base)
	if e != nil {
		return ""
	}
	for _, c := range s.client.Jar.Cookies(u) {
		if c.Name == "passport_csrf_token" && c.Value != "" {
			return c.Value
		}
	}
	for _, c := range s.client.Jar.Cookies(u) {
		if c.Name == "passport_csrf_token_default" && c.Value != "" {
			return c.Value
		}
	}
	return ""
}

// sessionIDFromHeader pulls sessionid out of a Cookie header. cookieSessionID
// works on a CDP cookie slice, which is a different shape; both flows need the
// same identity, so this keeps the QR path from depending on the CDP types.
func sessionIDFromHeader(header string) string {
	return cookieValue(header, "sessionid")
}

// setBrowserHeaders applies the headers the passport endpoints expect. They are
// built per request because qrLoginSession talks to upstream with its own client
// (it needs the jar) rather than through Upstream.
func setBrowserHeaders(req *http.Request) {
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9")
	req.Header.Set("Origin", "https://www.doubao.com")
	req.Header.Set("Referer", "https://www.doubao.com/chat/")
	req.Header.Set("User-Agent", doubaoUA)
}

// decodeQRImage reports the byte length of the PNG behind a data URI. It is only
// used by tests to prove the picture is real rather than a placeholder.
func decodeQRImage(uri string) ([]byte, error) {
	i := strings.Index(uri, ",")
	if i < 0 {
		return nil, errors.New("not a data URI")
	}
	return base64.StdEncoding.DecodeString(uri[i+1:])
}
