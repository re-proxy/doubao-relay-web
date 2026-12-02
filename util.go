package main

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"strconv"
	"strings"
	"time"
)

// M is the untyped JSON object used at the upstream boundary. Doubao's web
// protocol nests payloads as JSON strings inside JSON strings, so a strongly
// typed model would only be discarded again while decoding.
type M = map[string]any

func str(m M, k string) string {
	switch v := m[k].(type) {
	case string:
		return v
	case float64:
		return strconv.FormatInt(int64(v), 10)
	case json.Number:
		return v.String()
	}
	return ""
}

func obj(v any) M {
	m, _ := v.(map[string]any)
	if m == nil {
		return M{}
	}
	return m
}

func list(v any) []any {
	m, _ := v.([]any)
	return m
}

func boolean(m M, k string, d bool) bool {
	if v, ok := m[k].(bool); ok {
		return v
	}
	return d
}

func equal(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func randomID() string {
	b := make([]byte, 16)
	if _, e := rand.Read(b); e != nil {
		panic(e)
	}
	b[6] = (b[6] & 15) | 64
	b[8] = (b[8] & 63) | 128
	return fmtUUID(b)
}

func fmtUUID(b []byte) string {
	const h = "0123456789abcdef"
	out := make([]byte, 0, 36)
	for i, v := range b {
		if i == 4 || i == 6 || i == 8 || i == 10 {
			out = append(out, '-')
		}
		out = append(out, h[v>>4], h[v&15])
	}
	return string(out)
}

// secret returns a 256-bit URL-safe token for API keys and admin sessions.
func secret() string {
	b := make([]byte, 32)
	if _, e := rand.Read(b); e != nil {
		panic(e)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func base64Key() string {
	b := make([]byte, 32)
	if _, e := rand.Read(b); e != nil {
		panic(e)
	}
	return base64.StdEncoding.EncodeToString(b)
}

// randomDigits builds the 19-digit device identifiers Doubao's web client
// sends in every query string. They are not credentials; they only exist so the
// request looks like one coming from a browser session.
func randomDigits(n int) string {
	out := make([]byte, 0, n)
	for i := 0; i < n; i++ {
		var one [1]byte
		if _, e := rand.Read(one[:]); e != nil {
			panic(e)
		}
		out = append(out, '0'+one[0]%10)
	}
	return string(out)
}

func maskValue(v string) string {
	if len(v) < 12 {
		return "(空)"
	}
	return v[:6] + "…" + v[len(v)-4:]
}

func snippet(s string, max int) string {
	s = strings.TrimSpace(s)
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8Boundary(s, cut) {
		cut--
	}
	return s[:cut] + "…"
}

func utf8Boundary(s string, i int) bool {
	return i > 0 && i < len(s) && (s[i]&0xC0) != 0x80
}

func nowUnix() int64 { return time.Now().Unix() }

func unixTS() int64 { return time.Now().Unix() }

// clockKey renders a local calendar day used to make check-in style state
// idempotent across restarts.
func clockKey(t time.Time) string { return t.Format("20060102") }
