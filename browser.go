package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Container login.
//
// The relay is normally deployed with Docker, and a container has no display: the
// operator cannot sign in to Doubao there, and the host's Chrome debug port is not
// reliably reachable from inside the container (and Chrome's DevTools endpoint
// rejects a foreign Host header anyway). So the relay runs its own headless
// Chromium *inside* the same container and exposes it through the console: the
// management page renders live screenshots and forwards clicks and keystrokes.
// The operator scans the QR code with the Doubao app, and the relay captures the
// resulting cookie jar.

// browserSession is the single in-flight login browser. One at a time keeps the
// resource story simple and avoids two operators racing over one profile.
type browserSession struct {
	cmd     *exec.Cmd
	client  *cdpClient
	profile string

	mu         sync.Mutex
	lastActive time.Time
	viewportW  int
	viewportH  int
}

// browserStatus is what the console polls while the login view is open.
type browserStatus struct {
	Running  bool   `json:"running"`
	Image    string `json:"image,omitempty"`
	URL      string `json:"url,omitempty"`
	Title    string `json:"title,omitempty"`
	LoggedIn bool   `json:"logged_in"`
	CookieN  int    `json:"cookie_count,omitempty"`
	Error    string `json:"error,omitempty"`
	Width    int    `json:"width,omitempty"`
	Height   int    `json:"height,omitempty"`
}

const (
	loginViewportW = 1280
	loginViewportH = 860
	// The session is killed after this much inactivity so a forgotten tab does not
	// pin a Chromium process forever.
	loginIdleTimeout = 15 * time.Minute
)

// resolveBrowserBinary finds a Chromium/Chrome to drive. A container ships one at
// /usr/bin/chromium; a desktop install has Chrome in the usual place.
func resolveBrowserBinary() string {
	if v := strings.TrimSpace(os.Getenv("RELAY_BROWSER_BIN")); v != "" {
		return v
	}
	candidates := []string{
		"/usr/bin/chromium",
		"/usr/bin/chromium-browser",
		"/usr/bin/google-chrome",
		"/usr/bin/google-chrome-stable",
		"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
		"/Applications/Chromium.app/Contents/MacOS/Chromium",
		`C:\Program Files\Google\Chrome\Application\chrome.exe`,
	}
	for _, c := range candidates {
		if st, e := os.Stat(c); e == nil && !st.IsDir() {
			return c
		}
	}
	for _, name := range []string{"chromium", "chromium-browser", "google-chrome", "chrome"} {
		if p, e := exec.LookPath(name); e == nil {
			return p
		}
	}
	return ""
}

// startLoginBrowser launches Chromium and connects to its DevTools endpoint.
func (a *App) startLoginBrowser(ctx context.Context) (*browserSession, error) {
	a.loginMu.Lock()
	defer a.loginMu.Unlock()
	if a.login != nil {
		return a.login, nil
	}

	bin := resolveBrowserBinary()
	if bin == "" {
		return nil, errors.New("镜像里没有 Chromium：请用本仓库的 Dockerfile 构建，或设置 RELAY_BROWSER_BIN")
	}
	profile := filepath.Join(a.cfg.DataDir, "browser-profile")
	if e := os.MkdirAll(profile, 0o700); e != nil {
		return nil, fmt.Errorf("无法创建浏览器配置目录: %w", e)
	}

	port, e := freePort()
	if e != nil {
		return nil, e
	}
	args := []string{
		"--headless=new",
		"--no-sandbox",
		"--disable-dev-shm-usage",
		"--disable-gpu",
		"--disable-breakpad",
		"--disable-crash-reporter",
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-blink-features=AutomationControlled",
		"--hide-scrollbars",
		"--mute-audio",
		"--window-size=" + strconv.Itoa(loginViewportW) + "," + strconv.Itoa(loginViewportH),
		"--user-data-dir=" + profile,
		"--remote-debugging-port=" + strconv.Itoa(port),
		"--remote-debugging-address=127.0.0.1",
		"about:blank",
	}
	cmd := exec.Command(bin, args...)
	cmd.Stdout = nil
	cmd.Stderr = nil
	if e := cmd.Start(); e != nil {
		return nil, fmt.Errorf("无法启动 Chromium: %w", e)
	}

	endpoint := "http://127.0.0.1:" + strconv.Itoa(port)
	if e := waitForCDP(ctx, endpoint, 25*time.Second); e != nil {
		_ = cmd.Process.Kill()
		return nil, e
	}
	client, e := dialCDP(ctx, endpoint)
	if e != nil {
		_ = cmd.Process.Kill()
		return nil, e
	}

	sess := &browserSession{cmd: cmd, client: client, profile: profile, viewportW: loginViewportW, viewportH: loginViewportH, lastActive: time.Now()}

	// A fixed viewport makes screenshot pixels map 1:1 onto click coordinates, so
	// the operator's click lands where they aimed.
	_, _ = client.call(ctx, "Emulation.setDeviceMetricsOverride", M{
		"width": loginViewportW, "height": loginViewportH, "deviceScaleFactor": 1, "mobile": false,
	})
	_, _ = client.call(ctx, "Page.enable", M{})
	_, _ = client.call(ctx, "Runtime.enable", M{})
	if _, e := client.call(ctx, "Page.navigate", M{"url": "https://www.doubao.com/chat/"}); e != nil {
		a.logf("打开豆包登录页失败：%v", e)
	}

	a.login = sess
	a.logf("已启动容器内浏览器用于登录（pid=%d, cdp=%s）", cmd.Process.Pid, endpoint)
	return sess, nil
}

// freePort asks the kernel for an unused loopback port.
func freePort() (int, error) {
	ln, e := net.Listen("tcp", "127.0.0.1:0")
	if e != nil {
		return 0, e
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

// pingCDP checks the DevTools version endpoint.
func pingCDP(ctx context.Context, endpoint string) error {
	req, e := http.NewRequestWithContext(ctx, "GET", strings.TrimRight(endpoint, "/")+"/json/version", nil)
	if e != nil {
		return e
	}
	resp, e := (&http.Client{Timeout: 3 * time.Second}).Do(req)
	if e != nil {
		return e
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return errors.New("DevTools 未就绪")
	}
	return nil
}

func waitForCDP(ctx context.Context, endpoint string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if e := ctx.Err(); e != nil {
			return e
		}
		if pingCDP(ctx, endpoint) == nil {
			return nil
		}
		time.Sleep(250 * time.Millisecond)
	}
	return errors.New("Chromium 启动超时：调试端口没有就绪")
}

// stopLoginBrowser closes the DevTools socket and terminates the process.
func (a *App) stopLoginBrowser() {
	a.loginMu.Lock()
	sess := a.login
	a.login = nil
	a.loginMu.Unlock()
	if sess == nil {
		return
	}
	sess.client.Close()
	if sess.cmd != nil && sess.cmd.Process != nil {
		_ = sess.cmd.Process.Kill()
		_, _ = sess.cmd.Process.Wait()
	}
	a.logf("已关闭容器内登录浏览器")
}

// currentLogin returns the live session, reaping it when it has gone idle.
func (a *App) currentLogin() *browserSession {
	a.loginMu.Lock()
	sess := a.login
	a.loginMu.Unlock()
	if sess == nil {
		return nil
	}
	sess.mu.Lock()
	idle := time.Since(sess.lastActive)
	sess.mu.Unlock()
	if idle > loginIdleTimeout {
		a.logf("登录浏览器空闲超时，自动关闭")
		a.stopLoginBrowser()
		return nil
	}
	return sess
}

func (s *browserSession) touch() {
	s.mu.Lock()
	s.lastActive = time.Now()
	s.mu.Unlock()
}

// frame captures the current viewport as a JPEG data URI plus page identity.
func (a *App) browserFrame(ctx context.Context) browserStatus {
	sess := a.currentLogin()
	if sess == nil {
		return browserStatus{Running: false}
	}
	sess.touch()

	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	out := browserStatus{Running: true, Width: sess.viewportW, Height: sess.viewportH}

	raw, e := sess.client.call(ctx, "Page.captureScreenshot", M{"format": "jpeg", "quality": 70, "captureBeyondViewport": false})
	if e != nil {
		out.Error = "截取画面失败：" + errText(e)
		return out
	}
	var shot struct {
		Data string `json:"data"`
	}
	if json.Unmarshal(raw, &shot) == nil && shot.Data != "" {
		out.Image = "data:image/jpeg;base64," + shot.Data
	}

	if res, e := sess.client.call(ctx, "Runtime.evaluate", M{
		"expression":    "JSON.stringify({u:location.href,t:document.title})",
		"returnByValue": true,
	}); e == nil {
		var eval struct {
			Result struct {
				Value string `json:"value"`
			} `json:"result"`
		}
		if json.Unmarshal(res, &eval) == nil && eval.Result.Value != "" {
			var page struct {
				U string `json:"u"`
				T string `json:"t"`
			}
			if json.Unmarshal([]byte(eval.Result.Value), &page) == nil {
				out.URL = page.U
				out.Title = page.T
			}
		}
	}

	cookies, _, e := readDoubaoCookiesVia(ctx, sess.client)
	if e == nil {
		out.CookieN = len(cookies)
		out.LoggedIn = cookieSessionID(cookies) != ""
	}
	return out
}

// readDoubaoCookiesVia reads the jar from an already-open CDP client.
func readDoubaoCookiesVia(ctx context.Context, c *cdpClient) ([]cdpCookie, string, error) {
	var cookies []cdpCookie
	if res, e := c.call(ctx, "Storage.getCookies", M{}); e == nil {
		var out struct {
			Cookies []cdpCookie `json:"cookies"`
		}
		if json.Unmarshal(res, &out) == nil {
			cookies = out.Cookies
		}
	}
	if len(cookies) == 0 {
		if res, e := c.call(ctx, "Network.getCookies", M{"urls": []string{"https://www.doubao.com/chat/"}}); e == nil {
			var out struct {
				Cookies []cdpCookie `json:"cookies"`
			}
			if json.Unmarshal(res, &out) == nil {
				cookies = out.Cookies
			}
		}
	}
	filtered := make([]cdpCookie, 0, len(cookies))
	for _, ck := range cookies {
		if isDoubaoDomain(ck.Domain) {
			filtered = append(filtered, ck)
		}
	}
	return filtered, "", nil
}

// clickAt forwards one left click. Coordinates are CSS pixels of the emulated
// viewport, which is exactly what the console's <img> shows.
func (a *App) clickAt(ctx context.Context, x, y float64) error {
	sess := a.currentLogin()
	if sess == nil {
		return errors.New("登录浏览器未启动")
	}
	sess.touch()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for _, kind := range []string{"mousePressed", "mouseReleased"} {
		if _, e := sess.client.call(ctx, "Input.dispatchMouseEvent", M{
			"type": kind, "x": x, "y": y, "button": "left", "clickCount": 1,
		}); e != nil {
			return e
		}
	}
	return nil
}

// typeText inserts text into the focused field.
func (a *App) typeText(ctx context.Context, text string) error {
	sess := a.currentLogin()
	if sess == nil {
		return errors.New("登录浏览器未启动")
	}
	sess.touch()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, e := sess.client.call(ctx, "Input.insertText", M{"text": text})
	return e
}

// pressKey sends one key with the usual virtual key code so Enter, Backspace and
// Tab behave like a real keyboard.
func (a *App) pressKey(ctx context.Context, key string) error {
	sess := a.currentLogin()
	if sess == nil {
		return errors.New("登录浏览器未启动")
	}
	sess.touch()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	devCode, vk, text := keyCode(key)
	base := M{"key": key, "code": devCode, "windowsVirtualKeyCode": vk, "nativeVirtualKeyCode": vk}
	if text != "" {
		base["text"] = text
	}
	for _, kind := range []string{"keyDown", "keyUp"} {
		params := M{}
		for k, v := range base {
			params[k] = v
		}
		params["type"] = kind
		if _, e := sess.client.call(ctx, "Input.dispatchKeyEvent", params); e != nil {
			return e
		}
	}
	return nil
}

// keyCode maps the few keys the login view exposes to their DevTools codes.
func keyCode(key string) (code string, vk int, text string) {
	switch key {
	case "Enter":
		return "Enter", 13, "\r"
	case "Backspace":
		return "Backspace", 8, ""
	case "Tab":
		return "Tab", 9, ""
	default:
		return key, 0, ""
	}
}

// navigate loads a URL in the login browser (used to return to the chat page).
func (a *App) navigate(ctx context.Context, url string) error {
	sess := a.currentLogin()
	if sess == nil {
		return errors.New("登录浏览器未启动")
	}
	if !strings.HasPrefix(url, "https://") {
		return errors.New("只允许 https 地址")
	}
	sess.touch()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	_, e := sess.client.call(ctx, "Page.navigate", M{"url": url})
	return e
}

// importFromLoginBrowser reads the jar out of the running login browser and saves
// the account. It is separate from the click loop so the console can trigger it
// automatically the moment a session appears.
func (a *App) importFromLoginBrowser(ctx context.Context, name string) (M, error) {
	sess := a.currentLogin()
	if sess == nil {
		return nil, errors.New("登录浏览器未启动")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cookies, _, e := readDoubaoCookiesVia(ctx, sess.client)
	if e != nil {
		return nil, e
	}
	sessionID := cookieSessionID(cookies)
	if sessionID == "" {
		return nil, errors.New("还没有登录：页面里没有 sessionid")
	}
	header := cookieHeaderFrom(cookies)
	if countCookies(header) < 2 {
		return nil, errors.New("读到的 Cookie 太少，请等页面登录完成再试")
	}
	return a.saveCredentialValue(ctx, credentialInput{
		SessionID: sessionID, CookieHeader: header, Name: name, Source: "container-browser",
	})
}

// saveCredentialValue is the storage half of saveCredential, callable from paths
// that need a value rather than an HTTP response.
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
			return nil, e
		}
		a.clearCooldown(existing.ID)
		return M{"ok": true, "id": existing.ID, "replaced": true, "check": info, "cookie_count": countCookies(in.CookieHeader)}, nil
	}
	acc := Account{
		ID: randomID(), Name: name, Enabled: true, SessionID: in.SessionID,
		CookieHeader: in.CookieHeader, UserID: info.UserID, Nickname: info.Nickname,
		Source: in.Source, Created: now, Updated: now, Check: checkRecord(info),
	}
	if e := a.store.putAccount(acc); e != nil {
		return nil, e
	}
	return M{"ok": true, "id": acc.ID, "check": info, "cookie_count": countCookies(in.CookieHeader)}, nil
}
