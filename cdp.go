package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Browser login: instead of asking the operator to dig cookies out of DevTools,
// the relay talks to a Chrome/Edge that is already signed in to Doubao and reads
// the jar directly over the DevTools Protocol. That is both far less error-prone
// (a bare sessionid is rejected by risk control) and how every other relay of
// this kind does it.

// CdpStatus is what the console shows about the debug browser connection.
type CdpStatus struct {
	Configured  bool   `json:"configured"`
	OK          bool   `json:"ok"`
	Endpoint    string `json:"endpoint,omitempty"`
	Browser     string `json:"browser,omitempty"`
	HasLogin    bool   `json:"has_login"`
	TargetURL   string `json:"target_url,omitempty"`
	CookieCount int    `json:"cookie_count,omitempty"`
	Message     string `json:"message,omitempty"`
	// WithCookie counts only the cookies that are credentials for doubao.com.
	WithCookie int `json:"with_cookie,omitempty"`
}

// cdpClient is a tiny DevTools Protocol client over one page target.
type cdpClient struct {
	ws      *wsConn
	mu      sync.Mutex
	nextID  int64
	pending map[int64]chan json.RawMessage
	closed  chan struct{}
}

func dialCDP(ctx context.Context, endpoint string) (*cdpClient, error) {
	wsURL, e := cdpPageSocket(ctx, endpoint)
	if e != nil {
		return nil, e
	}
	ws, e := wsDial(ctx, wsURL)
	if e != nil {
		return nil, e
	}
	c := &cdpClient{ws: ws, pending: map[int64]chan json.RawMessage{}, closed: make(chan struct{})}
	go c.readLoop()
	return c, nil
}

// cdpPageSocket resolves an HTTP endpoint to the WebSocket URL of a doubao page
// (or any page when none is open yet).
func cdpPageSocket(ctx context.Context, endpoint string) (string, error) {
	endpoint = strings.TrimRight(endpoint, "/")
	if strings.HasPrefix(endpoint, "ws://") || strings.HasPrefix(endpoint, "wss://") {
		return endpoint, nil
	}
	// Prefer a doubao tab so the cookie jar we read is the logged-in one.
	req, e := http.NewRequestWithContext(ctx, "GET", endpoint+"/json/list", nil)
	if e != nil {
		return "", e
	}
	resp, e := (&http.Client{Timeout: 6 * time.Second}).Do(req)
	if e != nil {
		return "", fmt.Errorf("无法连接调试端口 %s：%w", endpoint, e)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("调试端口返回 HTTP %d", resp.StatusCode)
	}
	var targets []struct {
		Type                 string `json:"type"`
		URL                  string `json:"url"`
		WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
	}
	if e = json.NewDecoder(resp.Body).Decode(&targets); e != nil {
		return "", errors.New("调试端口返回了无法解析的目标列表")
	}
	fallback := ""
	for _, t := range targets {
		if t.Type != "page" || t.WebSocketDebuggerURL == "" {
			continue
		}
		if strings.Contains(t.URL, "doubao.com") {
			return t.WebSocketDebuggerURL, nil
		}
		if fallback == "" {
			fallback = t.WebSocketDebuggerURL
		}
	}
	if fallback != "" {
		return fallback, nil
	}
	return "", errors.New("调试浏览器里没有可用页面：请先打开 https://www.doubao.com/chat/ 并登录")
}

func (c *cdpClient) readLoop() {
	defer close(c.closed)
	for {
		raw, e := c.ws.ReadMessage(context.Background())
		if e != nil {
			return
		}
		var msg struct {
			ID     int64           `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(raw, &msg) != nil {
			continue
		}
		if msg.ID == 0 {
			continue // event
		}
		c.mu.Lock()
		ch, ok := c.pending[msg.ID]
		delete(c.pending, msg.ID)
		c.mu.Unlock()
		if !ok {
			continue
		}
		if msg.Error != nil {
			ch <- json.RawMessage(`{"__error":` + mustJSONString(msg.Error.Message) + `}`)
			continue
		}
		ch <- msg.Result
	}
}

// call issues one CDP command and waits for its result.
func (c *cdpClient) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	ch := make(chan json.RawMessage, 1)
	c.pending[id] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}()

	payload := M{"id": id, "method": method}
	if params != nil {
		payload["params"] = params
	}
	if e := c.ws.WriteText([]byte(mustJSONString(payload))); e != nil {
		return nil, e
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.closed:
		return nil, errors.New("调试浏览器连接已断开")
	case res := <-ch:
		var probe struct {
			Err string `json:"__error"`
		}
		if json.Unmarshal(res, &probe) == nil && probe.Err != "" {
			return nil, errors.New(probe.Err)
		}
		return res, nil
	}
}

func (c *cdpClient) Close() { _ = c.ws.Close() }

// cdpCookie is the subset of a DevTools cookie this relay needs.
type cdpCookie struct {
	Name     string  `json:"name"`
	Value    string  `json:"value"`
	Domain   string  `json:"domain"`
	Path     string  `json:"path"`
	Expires  float64 `json:"expires"`
	HTTPOnly bool    `json:"httpOnly"`
	Secure   bool    `json:"secure"`
	Session  bool    `json:"session"`
}

// cdpSession is one opened tab plus its client.
type cdpSession struct {
	client *cdpClient
	close  func()
}

// withCDP connects to the endpoint, runs fn, and always tears the socket down.
// The browser itself is never closed: it is the operator's own window.
func withCDP(ctx context.Context, endpoint string, fn func(*cdpClient) error) error {
	client, e := dialCDP(ctx, endpoint)
	if e != nil {
		return e
	}
	defer client.Close()
	return fn(client)
}

// probeCDP reports whether the debug browser is reachable and signed in.
func (u *Upstream) probeCDP(ctx context.Context, endpoint string) CdpStatus {
	st := CdpStatus{Configured: endpoint != "", Endpoint: endpoint}
	if endpoint == "" {
		st.Message = "未配置 DOUBAO_CDP_URL"
		return st
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	// A reachability check that does not need a tab.
	req, e := http.NewRequestWithContext(ctx, "GET", strings.TrimRight(endpoint, "/")+"/json/version", nil)
	if e == nil {
		if resp, e2 := (&http.Client{Timeout: 5 * time.Second}).Do(req); e2 == nil {
			var v struct {
				Browser string `json:"Browser"`
			}
			_ = json.NewDecoder(resp.Body).Decode(&v)
			resp.Body.Close()
			if resp.StatusCode == 200 {
				st.OK = true
				st.Browser = v.Browser
			}
		}
	}
	if !st.OK {
		st.Message = "无法连接调试端口：" + endpoint
		return st
	}

	cookies, targetURL, e := readDoubaoCookies(ctx, endpoint)
	if e != nil {
		st.Message = errText(e)
		return st
	}
	st.TargetURL = targetURL
	st.CookieCount = len(cookies)
	for _, c := range cookies {
		if isDoubaoDomain(c.Domain) && c.Name != "" {
			st.WithCookie++
		}
	}
	st.HasLogin = cookieSessionID(cookies) != ""
	if !st.HasLogin {
		st.Message = "调试浏览器还没有登录豆包：请在弹出的窗口里登录"
	}
	return st
}

func isDoubaoDomain(domain string) bool {
	d := strings.TrimPrefix(strings.ToLower(domain), ".")
	return d == "doubao.com" || strings.HasSuffix(d, ".doubao.com")
}

// readDoubaoCookies reads the jar via Storage.getCookies, which returns cookies
// for every domain the browser holds, then filters to doubao.com.
func readDoubaoCookies(ctx context.Context, endpoint string) ([]cdpCookie, string, error) {
	var cookies []cdpCookie
	var targetURL string
	e := withCDP(ctx, endpoint, func(c *cdpClient) error {
		if res, e := c.call(ctx, "Storage.getCookies", M{}); e == nil {
			var out struct {
				Cookies []cdpCookie `json:"cookies"`
			}
			if json.Unmarshal(res, &out) == nil && len(out.Cookies) > 0 {
				cookies = out.Cookies
			}
		}
		if len(cookies) == 0 {
			// Older/limited targets only expose Network.getCookies.
			if res, e := c.call(ctx, "Network.getCookies", M{"urls": []string{"https://www.doubao.com/chat/"}}); e == nil {
				var out struct {
					Cookies []cdpCookie `json:"cookies"`
				}
				if json.Unmarshal(res, &out) == nil {
					cookies = out.Cookies
				}
			}
		}
		if res, e := c.call(ctx, "Runtime.evaluate", M{"expression": "location.href", "returnByValue": true}); e == nil {
			var out struct {
				Result struct {
					Value string `json:"value"`
				} `json:"result"`
			}
			if json.Unmarshal(res, &out) == nil {
				targetURL = out.Result.Value
			}
		}
		return nil
	})
	if e != nil {
		return nil, "", e
	}
	out := make([]cdpCookie, 0, len(cookies))
	for _, c := range cookies {
		if isDoubaoDomain(c.Domain) {
			out = append(out, c)
		}
	}
	if len(out) == 0 {
		return nil, targetURL, errors.New("调试浏览器里没有 doubao.com 的 Cookie：请在该窗口登录豆包")
	}
	return out, targetURL, nil
}

// cookieSessionID extracts the credential that identifies the login.
func cookieSessionID(cookies []cdpCookie) string {
	for _, c := range cookies {
		if c.Name == "sessionid" && c.Value != "" {
			return c.Value
		}
	}
	return ""
}

// cookieHeaderFrom joins the jar into the single header Doubao expects. Cookies
// are sent in browser order so the value looks like a real request.
func cookieHeaderFrom(cookies []cdpCookie) string {
	parts := make([]string, 0, len(cookies))
	for _, c := range cookies {
		if c.Name == "" {
			continue
		}
		parts = append(parts, c.Name+"="+c.Value)
	}
	return strings.Join(parts, "; ")
}
