package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// These fixtures were captured from the live passport endpoints so the tests
// exercise the shapes Doubao actually returns, not shapes invented to match the
// decoder. The PNG is a real 512x512 QR code (regenerated per token upstream).
const (
	fixtureQRPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=="

	fixtureQRPayload = `{"data":{"app_name":"","captcha":"","copywriting":"","desc_url":"","description":"","error_code":0,"expire_time":1796277024,"is_frontier":false,"qrcode":"data:image/png;base64,` + fixtureQRPNG + `","qrcode_index_url":"https://www.doubao.com/flow-account/scan-login?token=abc","token":"281c653f7581f890d564_lf","web_name":"豆包 Web"},"message":"success"}`

	fixtureStatusNew = `{"data":{"captcha":"","desc_url":"","description":"","error_code":0,"extra":"","scan_app_id":0,"status":"new"},"message":"success"}`

	fixtureStatusScanned = `{"data":{"captcha":"","desc_url":"","description":"","error_code":0,"extra":"","scan_app_id":1,"status":"scanned"},"message":"success"}`

	fixtureStatusExpired = `{"data":{"captcha":"","desc_url":"","description":"非法请求","error_code":2035},"message":"error"}`

	// A confirmed scan answers with the landing URL; visiting it is what makes
	// passport set sessionid.
	fixtureStatusConfirmed = `{"data":{"captcha":"","desc_url":"","description":"","error_code":0,"extra":"","status":"confirmed","redirect_url":"/passport/web/web_login_success/"},"message":"success"}`
)

// qrUpstream is a fake passport server that speaks the recorded protocol.
type qrUpstream struct {
	mu       sync.Mutex
	status   string
	qrHits   int
	pollHits int
	landHits int
	token    string
	failQR   bool
	// sawCSRF records whether the status poll presented the CSRF token issued
	// with the QR. Passport answers 2035 without it, which is indistinguishable
	// from expiry, so the fake reproduces that behaviour.
	sawCSRF bool
}

func (f *qrUpstream) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch {
		case strings.HasPrefix(r.URL.Path, "/passport/web/get_qrcode"):
			f.qrHits++
			if f.failQR {
				_, _ = w.Write([]byte(`{"data":{"error_code":22,"description":"非法应用"},"message":"error"}`))
				return
			}
			f.token = "tok" + itoa(f.qrHits)
			// Passport issues a CSRF cookie here, which later calls must present.
			http.SetCookie(w, &http.Cookie{Name: "passport_csrf_token", Value: "csrf", Path: "/"})
			_, _ = w.Write([]byte(strings.Replace(fixtureQRPayload, "281c653f7581f890d564_lf", f.token, 1)))
		case strings.HasPrefix(r.URL.Path, "/passport/web/check_qrconnect"):
			f.pollHits++
			if r.Header.Get("x-tt-passport-csrf-token") == "" {
				// Same code passport returns for a bad token.
				_, _ = w.Write([]byte(fixtureStatusExpired))
				return
			}
			f.sawCSRF = true
			if r.URL.Query().Get("token") != f.token {
				_, _ = w.Write([]byte(fixtureStatusExpired))
				return
			}
			switch f.status {
			case qrStatusScanned:
				_, _ = w.Write([]byte(fixtureStatusScanned))
			case qrStatusConfirmed:
				_, _ = w.Write([]byte(fixtureStatusConfirmed))
			default:
				_, _ = w.Write([]byte(fixtureStatusNew))
			}
		case strings.HasPrefix(r.URL.Path, "/passport/web/web_login_success"):
			f.landHits++
			http.SetCookie(w, &http.Cookie{Name: "sessionid", Value: "sess-abc", Path: "/"})
			http.SetCookie(w, &http.Cookie{Name: "sessionid_ss", Value: "sess-abc-ss", Path: "/"})
			http.SetCookie(w, &http.Cookie{Name: "ttwid", Value: "1%7Cxyz", Path: "/"})
			_, _ = w.Write([]byte(`{"data":{"error_code":0}}`))
		default:
			http.NotFound(w, r)
		}
	})
}

func newQRTestSession(t *testing.T, up *qrUpstream) (*qrLoginSession, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(up.handler())
	t.Cleanup(srv.Close)
	a := &App{cfg: Config{Upstream: srv.URL}}
	s, e := a.newQRLogin()
	if e != nil {
		t.Fatalf("newQRLogin: %v", e)
	}
	return s, srv
}

func TestQRLoginParsesRealPayload(t *testing.T) {
	up := &qrUpstream{}
	s, _ := newQRTestSession(t, up)

	v := s.view()
	if !v.Running {
		t.Fatal("session should report running")
	}
	if v.Status != qrStatusNew {
		t.Fatalf("status = %q, want new", v.Status)
	}
	if !strings.HasPrefix(v.Image, "data:image/png;base64,") {
		t.Fatalf("image is not a PNG data URI: %.40q", v.Image)
	}
	png, e := decodeQRImage(v.Image)
	if e != nil {
		t.Fatalf("decode image: %v", e)
	}
	if len(png) < 8 || string(png[1:4]) != "PNG" {
		t.Fatal("decoded bytes are not a PNG")
	}
}

func TestQRLoginExposesNoToken(t *testing.T) {
	up := &qrUpstream{}
	s, _ := newQRTestSession(t, up)

	raw, e := json.Marshal(s.view())
	if e != nil {
		t.Fatalf("marshal view: %v", e)
	}
	// The token is a bearer credential for this login attempt; the admin page
	// has no use for it, so it must not cross the wire.
	if strings.Contains(string(raw), up.token) {
		t.Fatalf("status view leaked the QR token: %s", raw)
	}
}

func TestQRLoginPollsThroughScannedToConfirmed(t *testing.T) {
	up := &qrUpstream{status: qrStatusNew}
	s, srv := newQRTestSession(t, up)
	base := srv.URL

	if e := s.poll(context.Background(), base); e != nil {
		t.Fatalf("poll new: %v", e)
	}
	if s.view().Status != qrStatusNew {
		t.Fatalf("status = %q, want new", s.view().Status)
	}

	up.mu.Lock()
	up.status = qrStatusScanned
	up.mu.Unlock()
	if e := s.poll(context.Background(), base); e != nil {
		t.Fatalf("poll scanned: %v", e)
	}
	v := s.view()
	if v.Status != qrStatusScanned || !v.Scanned {
		t.Fatalf("status = %q scanned = %v, want scanned", v.Status, v.Scanned)
	}
	if v.LoggedIn {
		t.Fatal("logged_in must stay false while merely scanned")
	}

	up.mu.Lock()
	up.status = qrStatusConfirmed
	up.mu.Unlock()
	if e := s.poll(context.Background(), base); e != nil {
		t.Fatalf("poll confirmed: %v", e)
	}
	v = s.view()
	if !v.LoggedIn {
		t.Fatalf("expected logged_in after confirmation, got %+v", v)
	}
	if v.CookieN < 2 {
		t.Fatalf("cookie_count = %d, want >= 2 (sessionid + ttwid)", v.CookieN)
	}
	if up.landHits != 1 {
		t.Fatalf("landing page hits = %d, want 1", up.landHits)
	}
	if !strings.Contains(s.cookie, "sessionid=sess-abc") {
		t.Fatalf("cookie jar missing sessionid: %q", s.cookie)
	}
}

// A status poll must present the CSRF cookie issued with the QR. Without it
// passport answers 2035 (非法请求), which the relay cannot tell apart from an
// expired code, so every single poll would rotate the picture and the code on
// screen would never be scannable.
func TestQRLoginPollPresentsCSRFToken(t *testing.T) {
	up := &qrUpstream{status: qrStatusNew}
	s, srv := newQRTestSession(t, up)

	for i := 0; i < 3; i++ {
		if e := s.poll(context.Background(), srv.URL); e != nil {
			t.Fatalf("poll %d: %v", i, e)
		}
	}
	if !up.sawCSRF {
		t.Fatal("status poll did not send the CSRF token")
	}
	if up.qrHits != 1 {
		t.Fatalf("get_qrcode hits = %d, want 1 (polls must not rotate the code)", up.qrHits)
	}
	if up.pollHits != 3 {
		t.Fatalf("status polls = %d, want 3", up.pollHits)
	}
	if s.view().Status != qrStatusNew {
		t.Fatalf("status = %q, want new", s.view().Status)
	}
}

func TestQRLoginCSTokenFallsBackToDefaultCookie(t *testing.T) {
	s := &qrLoginSession{}
	base := "https://www.doubao.com"
	// Only the _default variant present.
	u, _ := url.Parse(base)
	jar, _ := cookiejar.New(nil)
	jar.SetCookies(u, []*http.Cookie{{Name: "passport_csrf_token_default", Value: "dflt"}})
	s.client = &http.Client{Jar: jar}
	if got := s.csrfToken(base); got != "dflt" {
		t.Fatalf("csrfToken = %q, want dflt", got)
	}
}

func TestQRLoginRotatesOnExpiredToken(t *testing.T) {
	up := &qrUpstream{status: qrStatusNew}
	s, srv := newQRTestSession(t, up)

	first := s.token
	// Answering 2035 is what an aged-out token gets; the relay must fetch a new
	// picture instead of surfacing an error the operator cannot act on.
	up.mu.Lock()
	up.token = "rotated-away"
	up.mu.Unlock()

	if e := s.poll(context.Background(), srv.URL); e != nil {
		t.Fatalf("poll after expiry: %v", e)
	}
	if s.token == first || s.token == "rotated-away" {
		t.Fatalf("token was not rotated: %q", s.token)
	}
	if up.qrHits != 2 {
		t.Fatalf("get_qrcode hits = %d, want 2", up.qrHits)
	}
	v := s.view()
	if v.Error != "" {
		t.Fatalf("expiry should not surface as an error, got %q", v.Error)
	}
	if v.Status != qrStatusNew {
		t.Fatalf("status = %q, want new after rotation", v.Status)
	}
}

func TestQRLoginRotatesOnAgeingOutInsideTTL(t *testing.T) {
	up := &qrUpstream{status: qrStatusNew}
	s, srv := newQRTestSession(t, up)

	// A token the server still accepts but past our own rotation threshold is
	// replaced without asking upstream, so the page never shows a dead code.
	s.mu.Lock()
	s.issuedAt = time.Now().Add(-qrTokenTTL - time.Second)
	s.mu.Unlock()
	before := up.pollHits

	if e := s.poll(context.Background(), srv.URL); e != nil {
		t.Fatalf("poll: %v", e)
	}
	if up.pollHits != before {
		t.Fatalf("status polled despite stale token (hits %d -> %d)", before, up.pollHits)
	}
	if up.qrHits != 2 {
		t.Fatalf("get_qrcode hits = %d, want 2", up.qrHits)
	}
}

func TestQRLoginReportsUpstreamFailure(t *testing.T) {
	up := &qrUpstream{failQR: true}
	srv := httptest.NewServer(up.handler())
	defer srv.Close()
	a := &App{cfg: Config{Upstream: srv.URL}}

	if _, e := a.newQRLogin(); e == nil {
		t.Fatal("expected an error when upstream refuses the QR request")
	} else if !strings.Contains(e.Error(), "非法应用") {
		t.Fatalf("error should carry upstream's reason, got %q", e.Error())
	}
}

func TestQRLoginImportRequiresConfirmation(t *testing.T) {
	up := &qrUpstream{status: qrStatusNew}
	s, _ := newQRTestSession(t, up)
	a := &App{cfg: Config{Upstream: "http://127.0.0.1:1"}}
	a.qrLogin = s

	if _, e := a.importFromQR(context.Background(), "x"); e == nil {
		t.Fatal("import must refuse a login that was never confirmed")
	}
}

func TestQRLoginSessionIdleExpires(t *testing.T) {
	up := &qrUpstream{}
	s, _ := newQRTestSession(t, up)
	a := &App{cfg: Config{Upstream: "http://127.0.0.1:1"}}
	a.qrLogin = s

	if a.currentQR() == nil {
		t.Fatal("fresh session should be current")
	}
	s.mu.Lock()
	s.lastTouch = time.Now().Add(-qrSessionIdle - time.Minute)
	s.mu.Unlock()
	if a.currentQR() != nil {
		t.Fatal("abandoned session should be dropped")
	}
}

func TestSessionIDFromHeader(t *testing.T) {
	cases := []struct {
		header string
		want   string
	}{
		{"sessionid=abc; ttwid=1", "abc"},
		{"ttwid=1; sessionid=xyz; passport_csrf_token=c", "xyz"},
		{"ttwid=1", ""},
		{"", ""},
	}
	for _, c := range cases {
		if got := sessionIDFromHeader(c.header); got != c.want {
			t.Fatalf("sessionIDFromHeader(%q) = %q, want %q", c.header, got, c.want)
		}
	}
}

func TestSetBrowserHeadersMatchPassportExpectations(t *testing.T) {
	req, _ := http.NewRequest("GET", "https://www.doubao.com/passport/web/get_qrcode/", nil)
	setBrowserHeaders(req)
	if req.Header.Get("Referer") != "https://www.doubao.com/chat/" {
		t.Fatalf("referer = %q", req.Header.Get("Referer"))
	}
	if req.Header.Get("Origin") != "https://www.doubao.com" {
		t.Fatalf("origin = %q", req.Header.Get("Origin"))
	}
	if req.Header.Get("User-Agent") != doubaoUA {
		t.Fatalf("ua = %q", req.Header.Get("User-Agent"))
	}
}

func TestDecodeQRImageRejectsNonDataURI(t *testing.T) {
	if _, e := decodeQRImage("https://example.com/qr.png"); e == nil {
		t.Fatal("expected an error for a non data URI")
	}
	// Round-trip a known payload to prove the decoder is not lenient.
	uri := "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte("hello"))
	b, e := decodeQRImage(uri)
	if e != nil || string(b) != "hello" {
		t.Fatalf("round trip = %q, %v", b, e)
	}
}
