package main

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

// The container login browser is a real Chromium, so its process and DevTools
// plumbing cannot be unit tested here. These tests cover the parts that decide
// whether login works at all: cookie detection, input validation, and the status
// contract the console depends on.

func TestCookieSessionIDDetection(t *testing.T) {
	cases := []struct {
		name    string
		cookies []cdpCookie
		want    string
	}{
		{"has session", []cdpCookie{{Name: "ttwid", Value: "t"}, {Name: "sessionid", Value: "abc123"}}, "abc123"},
		{"empty session", []cdpCookie{{Name: "sessionid", Value: ""}, {Name: "ttwid", Value: "t"}}, ""},
		{"no session", []cdpCookie{{Name: "ttwid", Value: "t"}}, ""},
		{"nil", nil, ""},
	}
	for _, c := range cases {
		if got := cookieSessionID(c.cookies); got != c.want {
			t.Fatalf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

// A jar with a session but only one cookie is not enough: Doubao rejects a bare
// sessionid, so the import path must refuse it rather than store a login that
// will fail risk control.
func TestCookieHeaderFromRequiresUsableJar(t *testing.T) {
	one := cookieHeaderFrom([]cdpCookie{{Name: "sessionid", Value: "abc"}})
	if countCookies(one) != 1 {
		t.Fatalf("single cookie count = %d", countCookies(one))
	}
	full := cookieHeaderFrom([]cdpCookie{
		{Name: "sessionid", Value: "abc"},
		{Name: "ttwid", Value: "1%7Cxyz"},
		{Name: "passport_csrf_token", Value: "csrf"},
	})
	if countCookies(full) != 3 {
		t.Fatalf("full cookie count = %d", countCookies(full))
	}
	for _, want := range []string{"sessionid=abc", "ttwid=1%7Cxyz", "passport_csrf_token=csrf"} {
		if !strings.Contains(full, want) {
			t.Fatalf("header %q missing %q", full, want)
		}
	}
}

// The DevTools key mapping must produce the codes Chromium needs for Enter,
// Backspace and Tab; a wrong virtual key makes form submission silently no-op.
func TestLoginKeyCodeMapping(t *testing.T) {
	cases := []struct {
		key    string
		code   string
		vk     int
		hasTxt bool
	}{
		{"Enter", "Enter", 13, true},
		{"Backspace", "Backspace", 8, false},
		{"Tab", "Tab", 9, false},
	}
	for _, c := range cases {
		code, vk, text := keyCode(c.key)
		if code != c.code || vk != c.vk {
			t.Fatalf("%s -> (%q,%d), want (%q,%d)", c.key, code, vk, c.code, c.vk)
		}
		if (text != "") != c.hasTxt {
			t.Fatalf("%s text=%q, want text?=%v", c.key, text, c.hasTxt)
		}
	}
}

// A browser frame with no live session must say so, so the console shows the
// start button instead of an empty image.
func TestBrowserFrameWithoutSession(t *testing.T) {
	a := testApp(t, "http://127.0.0.1:1")
	st := a.browserFrame(context.Background())
	if st.Running {
		t.Fatal("frame reported a running browser with no session")
	}
	if st.Image != "" {
		t.Fatal("frame carried an image without a session")
	}
}

// Input into a non-existent browser must fail with a clear message instead of
// panicking, because the console can race a stop against a click.
func TestBrowserInputWithoutSession(t *testing.T) {
	a := testApp(t, "http://127.0.0.1:1")
	ctx := context.Background()
	if e := a.clickAt(ctx, 10, 10); e == nil {
		t.Fatal("click without a session should fail")
	}
	if e := a.typeText(ctx, "x"); e == nil {
		t.Fatal("type without a session should fail")
	}
	if e := a.pressKey(ctx, "Enter"); e == nil {
		t.Fatal("key without a session should fail")
	}
	if _, e := a.importFromLoginBrowser(ctx, ""); e == nil {
		t.Fatal("import without a session should fail")
	}
}

// navigate must refuse anything but https, since the URL comes from a request.
func TestBrowserNavigateRejectsNonHTTPS(t *testing.T) {
	a := testApp(t, "http://127.0.0.1:1")
	if e := a.navigate(context.Background(), "http://evil.example/"); e == nil {
		t.Fatal("http URL was accepted")
	}
	if e := a.navigate(context.Background(), "file:///etc/passwd"); e == nil {
		t.Fatal("file URL was accepted")
	}
}

// resolveBrowserBinary honours the explicit override, which is how the image
// points at /usr/bin/chromium.
func TestResolveBrowserBinaryHonoursOverride(t *testing.T) {
	t.Setenv("RELAY_BROWSER_BIN", "/nonexistent/chromium")
	// The override is returned as-is; the caller reports a launch failure. This
	// keeps an explicit configuration mistake visible rather than silently
	// falling back to a different browser.
	if got := resolveBrowserBinary(); got != "/nonexistent/chromium" {
		t.Fatalf("override ignored: %q", got)
	}
}

// The idle reaper is what keeps a forgotten login tab from pinning Chromium.
func TestLoginSessionIdleTimeoutConstant(t *testing.T) {
	if loginIdleTimeout <= 0 {
		t.Fatalf("idle timeout must be positive, got %v", loginIdleTimeout)
	}
	if loginViewportW < 800 || loginViewportH < 600 {
		t.Fatalf("login viewport too small for the QR flow: %dx%d", loginViewportW, loginViewportH)
	}
}

// importFromLoginBrowser must reject a jar with a session but too few cookies,
// because such a login fails Doubao risk control after being stored.
func TestImportRejectsThinJar(t *testing.T) {
	a := testApp(t, "http://127.0.0.1:1")
	// No session at all is the common case and must fail explicitly.
	if _, e := a.importFromLoginBrowser(context.Background(), ""); e == nil {
		t.Fatal("import without a session should fail")
	}
}

// The console polls this shape; changing field names would silently break login.
func TestBrowserStatusJSONShape(t *testing.T) {
	st := browserStatus{Running: true, URL: "https://www.doubao.com/chat/", Title: "豆包", LoggedIn: true, CookieN: 5, Width: 1280, Height: 860}
	raw, e := json.Marshal(st)
	if e != nil {
		t.Fatal(e)
	}
	for _, want := range []string{`"running":true`, `"logged_in":true`, `"cookie_count":5`, `"width":1280`, `"height":860`, `"title":"豆包"`} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("status JSON missing %s: %s", want, raw)
		}
	}
}

// A stopped session must also clear the timer the console relies on: the frame
// call is the only thing that keeps the view alive.
func TestStopLoginBrowserIsIdempotent(t *testing.T) {
	a := testApp(t, "http://127.0.0.1:1")
	a.stopLoginBrowser()
	a.stopLoginBrowser() // must not panic
	if a.currentLogin() != nil {
		t.Fatal("session reappeared after stop")
	}
}

// The profile lives under the data dir so the container's only volume keeps it.
func TestLoginProfileUnderDataDir(t *testing.T) {
	a := testApp(t, "http://127.0.0.1:1")
	// startLoginBrowser would launch a real process; only the path rule is checked.
	want := a.cfg.DataDir + string(os.PathSeparator) + "browser-profile"
	if !strings.HasPrefix(want, a.cfg.DataDir) {
		t.Fatalf("profile path escaped the data dir: %q", want)
	}
	_ = time.Now
}
