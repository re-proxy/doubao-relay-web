package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// fakeCDP is a DevTools-Protocol-shaped server: an HTTP discovery endpoint plus a
// WebSocket that answers Storage.getCookies. This exercises the handshake, framing
// and cookie extraction without needing a real browser.
type fakeCDP struct {
	cookies []cdpCookie
	targets string
	// omitStorage makes Storage.getCookies fail so the Network fallback runs.
	omitStorage bool
	gotMethods  []string
}

func (f *fakeCDP) start(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	var srv *httptest.Server
	mux.HandleFunc("/json/version", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(M{"Browser": "Chrome/158.0.0.0", "Protocol-Version": "1.3"})
	})
	mux.HandleFunc("/json/list", func(w http.ResponseWriter, r *http.Request) {
		ws := "ws" + strings.TrimPrefix(srv.URL, "http") + "/devtools/page/TARGET1"
		_ = json.NewEncoder(w).Encode([]M{
			{"type": "other", "url": "chrome://newtab", "webSocketDebuggerUrl": ws + "x"},
			{"type": "page", "url": f.targets, "webSocketDebuggerUrl": ws},
		})
	})
	mux.HandleFunc("/devtools/page/TARGET1", func(w http.ResponseWriter, r *http.Request) {
		f.serveWS(t, w, r)
	})
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func (f *fakeCDP) serveWS(t *testing.T, w http.ResponseWriter, r *http.Request) {
	conn, brw, e := http.NewResponseController(w).Hijack()
	if e != nil {
		t.Errorf("hijack: %v", e)
		return
	}
	defer conn.Close()
	// Complete the upgrade by hand so the test owns the socket.
	key := r.Header.Get("Sec-WebSocket-Key")
	if key == "" {
		t.Error("client did not send Sec-WebSocket-Key")
		return
	}
	_, _ = conn.Write([]byte("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + wsAccept(key) + "\r\n\r\n"))

	ws := &wsConn{conn: conn, br: brw.Reader}
	for {
		raw, e := ws.ReadMessage(context.Background())
		if e != nil {
			return
		}
		var req struct {
			ID     int64  `json:"id"`
			Method string `json:"method"`
		}
		if json.Unmarshal(raw, &req) != nil {
			continue
		}
		f.gotMethods = append(f.gotMethods, req.Method)
		var result any = M{}
		switch req.Method {
		case "Storage.getCookies":
			if f.omitStorage {
				result = nil
			} else {
				result = M{"cookies": f.cookies}
			}
		case "Network.getCookies":
			result = M{"cookies": f.cookies}
		case "Runtime.evaluate":
			result = M{"result": M{"value": f.targets, "type": "string"}}
		}
		resp := M{"id": req.ID}
		if result == nil {
			resp["error"] = M{"message": "method not found"}
		} else {
			resp["result"] = result
		}
		if e := ws.WriteText([]byte(mustJSONString(resp))); e != nil {
			return
		}
	}
}

func TestCDPImportReadsCookieJar(t *testing.T) {
	f := &fakeCDP{
		targets: "https://www.doubao.com/chat/",
		cookies: []cdpCookie{
			{Name: "sessionid", Value: "aaaa1111bbbb2222cccc3333dddd4444", Domain: ".doubao.com", Path: "/"},
			{Name: "sessionid_ss", Value: "aaaa1111bbbb2222cccc3333dddd4444", Domain: ".doubao.com", Path: "/"},
			{Name: "ttwid", Value: "1%7Cabc", Domain: ".doubao.com", Path: "/"},
			{Name: "passport_csrf_token", Value: "csrf-token-value", Domain: ".doubao.com", Path: "/"},
			// A cookie for another site must never be imported.
			{Name: "sessionid", Value: "other-site-value", Domain: ".example.com", Path: "/"},
		},
	}
	srv := f.start(t)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	cookies, target, e := readDoubaoCookies(ctx, srv.URL)
	if e != nil {
		t.Fatalf("readDoubaoCookies: %v", e)
	}
	if target != "https://www.doubao.com/chat/" {
		t.Fatalf("target = %q", target)
	}
	if len(cookies) != 4 {
		t.Fatalf("cookie count = %d, want 4 doubao cookies only: %+v", len(cookies), cookies)
	}
	for _, c := range cookies {
		if !isDoubaoDomain(c.Domain) {
			t.Fatalf("foreign cookie leaked into the import: %+v", c)
		}
	}
	if sid := cookieSessionID(cookies); sid != "aaaa1111bbbb2222cccc3333dddd4444" {
		t.Fatalf("session id = %q", sid)
	}
	header := cookieHeaderFrom(cookies)
	for _, want := range []string{"sessionid=", "ttwid=1%7Cabc", "passport_csrf_token=csrf-token-value"} {
		if !strings.Contains(header, want) {
			t.Fatalf("header %q missing %q", header, want)
		}
	}
	if strings.Contains(header, "example.com") {
		t.Fatalf("header contains a foreign value: %q", header)
	}
}

func TestCDPFallsBackToNetworkCookies(t *testing.T) {
	f := &fakeCDP{
		targets:     "https://www.doubao.com/chat/",
		omitStorage: true,
		cookies: []cdpCookie{
			{Name: "sessionid", Value: "bbbb", Domain: ".doubao.com"},
			{Name: "ttwid", Value: "t", Domain: ".doubao.com"},
		},
	}
	srv := f.start(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	cookies, _, e := readDoubaoCookies(ctx, srv.URL)
	if e != nil {
		t.Fatalf("fallback failed: %v", e)
	}
	if len(cookies) != 2 {
		t.Fatalf("cookies = %+v", cookies)
	}
	// The storage call must have been attempted first.
	if len(f.gotMethods) == 0 || f.gotMethods[0] != "Storage.getCookies" {
		t.Fatalf("methods = %v", f.gotMethods)
	}
}

// probeCDP must report an unreachable endpoint as configured-but-not-ok rather
// than as a login failure, so the console can tell the two apart.
func TestProbeCDPStates(t *testing.T) {
	u := newUpstream(Config{Upstream: "http://127.0.0.1:1", Timeout: 5 * time.Second})

	if st := u.probeCDP(context.Background(), ""); st.Configured || st.OK {
		t.Fatalf("unconfigured state = %+v", st)
	}

	// Reserve a port and close it so nothing is listening.
	ln, e := net.Listen("tcp", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	dead := "http://" + ln.Addr().String()
	ln.Close()
	st := u.probeCDP(context.Background(), dead)
	if !st.Configured {
		t.Fatalf("configured flag not set: %+v", st)
	}
	if st.OK {
		t.Fatalf("dead endpoint reported as reachable: %+v", st)
	}

	// A reachable browser with no doubao cookie is "connected, not logged in".
	f := &fakeCDP{targets: "about:blank", cookies: []cdpCookie{{Name: "x", Value: "y", Domain: ".example.com"}}}
	srv := f.start(t)
	st = u.probeCDP(context.Background(), srv.URL)
	if !st.OK || !st.Configured {
		t.Fatalf("reachable browser not detected: %+v", st)
	}
	if st.HasLogin {
		t.Fatalf("endpoint without doubao cookies claimed a login: %+v", st)
	}
}

// A logged-in jar must be reported with its cookie count and a session.
func TestProbeCDPReportsLogin(t *testing.T) {
	f := &fakeCDP{
		targets: "https://www.doubao.com/chat/",
		cookies: []cdpCookie{
			{Name: "sessionid", Value: "abc", Domain: ".doubao.com"},
			{Name: "ttwid", Value: "t", Domain: ".doubao.com"},
			{Name: "passport_csrf_token", Value: "c", Domain: ".doubao.com"},
		},
	}
	srv := f.start(t)
	u := newUpstream(Config{Upstream: "http://127.0.0.1:1", Timeout: 5 * time.Second})
	st := u.probeCDP(context.Background(), srv.URL)
	if !st.OK || !st.HasLogin {
		t.Fatalf("login not detected: %+v", st)
	}
	if st.WithCookie != 3 || st.CookieCount != 3 {
		t.Fatalf("cookie counts = %d/%d", st.WithCookie, st.CookieCount)
	}
	if st.TargetURL != "https://www.doubao.com/chat/" {
		t.Fatalf("target url = %q", st.TargetURL)
	}
}

// wsAccept is the Sec-WebSocket-Accept derivation the server side needs.
func wsAccept(key string) string {
	return base64Std(sha1Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11")))
}
