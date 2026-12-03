package main

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

//go:embed web/*
var assets embed.FS

// consolePages are the addresses of the management console. Each keeps its own
// URL so a link can be shared and a reload lands on the same view; the browser
// renders the panel that matches the path.
var consolePages = map[string]bool{
	"/":         true,
	"/accounts": true,
	"/studio":   true,
	"/keys":     true,
	"/access":   true,
	"/usage":    true,
}

type App struct {
	cfg    Config
	store  *Store
	client *Upstream
	root   context.Context

	mu       sync.Mutex
	busy     map[string]int
	lastUsed map[string]time.Time
	failures map[string]M
	cooling  map[string]time.Time
	cursor   int

	adminSessions map[string]time.Time
	requests      chan struct{}
	loginGate     chan struct{}

	// loginMu guards the in-flight QR login. Only one scan can be pending at a
	// time; a second tab reuses it rather than burning another token.
	loginMu sync.Mutex
	qrLogin *qrLoginSession
}

func newApp(cfg Config) (*App, error) {
	if cfg.AdminPassword == "" {
		return nil, errMissingAdminPassword
	}
	s, e := openStore(cfg.DataDir, cfg.MasterKey)
	if e != nil {
		return nil, e
	}
	a := &App{
		cfg:           cfg,
		store:         s,
		client:        newUpstream(cfg),
		root:          context.Background(),
		busy:          map[string]int{},
		lastUsed:      map[string]time.Time{},
		failures:      map[string]M{},
		cooling:       map[string]time.Time{},
		adminSessions: map[string]time.Time{},
		requests:      make(chan struct{}, 64),
		loginGate:     make(chan struct{}, 2),
	}
	return a, nil
}

func (a *App) handler() http.Handler { return http.HandlerFunc(a.serve) }

func (a *App) serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Cache-Control", "no-store")

	if r.URL.Path == "/health" && r.Method == "GET" {
		writeJSON(w, 200, M{"status": "ok"})
		return
	}

	if strings.HasPrefix(r.URL.Path, "/admin/") {
		select {
		case a.requests <- struct{}{}:
			defer func() { <-a.requests }()
		default:
			fail(w, 503, "server_busy")
			return
		}
		a.admin(w, r)
		return
	}

	if consolePages[r.URL.Path] && r.Method == "GET" {
		b, e := assets.ReadFile("web/index.html")
		if e != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		// Image and video results are served by Doubao's CDN, so the console must
		// be allowed to load media over https from an arbitrary host. Scripts and
		// styles stay locked to this origin.
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' https: data: blob:; media-src 'self' https: blob:; connect-src 'self'; object-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		_, _ = w.Write(b)
		return
	}

	if r.URL.Path == "/favicon.svg" {
		b, e := assets.ReadFile("web/favicon.svg")
		if e != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "image/svg+xml")
		_, _ = w.Write(b)
		return
	}

	if r.URL.Path == "/app.js" || r.URL.Path == "/auto-refresh.js" || r.URL.Path == "/style.css" {
		b, e := assets.ReadFile("web" + r.URL.Path)
		if e != nil {
			http.NotFound(w, r)
			return
		}
		if strings.HasSuffix(r.URL.Path, ".js") {
			w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		} else {
			w.Header().Set("Content-Type", "text/css; charset=utf-8")
		}
		_, _ = w.Write(b)
		return
	}

	if !strings.HasPrefix(r.URL.Path, "/v1/") {
		http.NotFound(w, r)
		return
	}

	select {
	case a.requests <- struct{}{}:
		defer func() { <-a.requests }()
	default:
		fail(w, 503, "server_busy")
		return
	}

	// A credential-bearing proxy must not answer cross-origin CORS preflights.
	if r.Method == "OPTIONS" {
		w.Header().Set("Allow", "GET, POST, OPTIONS")
		w.WriteHeader(204)
		return
	}

	key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if key == "" {
		key = r.Header.Get("X-API-Key")
	}
	if !a.store.validKey(key) {
		fail(w, 401, "invalid_api_key")
		return
	}

	switch {
	case r.URL.Path == "/v1/models" && r.Method == "GET":
		a.listModels(w)
	case r.URL.Path == "/v1/chat/completions" && r.Method == "POST":
		a.chatCompletions(w, r)
	case r.URL.Path == "/v1/images/generations" && r.Method == "POST":
		a.imageGenerations(w, r)
	case r.URL.Path == "/v1/videos/generations" && r.Method == "POST",
		r.URL.Path == "/v1/videos" && r.Method == "POST",
		r.URL.Path == "/v1/video/generations" && r.Method == "POST":
		a.videoGenerations(w, r)
	default:
		http.NotFound(w, r)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// fail emits the OpenAI error envelope so every client library can render it.
func fail(w http.ResponseWriter, status int, code string) {
	writeJSON(w, status, M{"error": M{"type": "relay_error", "code": code, "message": code}})
}

// failUpstreamError maps a typed upstream failure onto the API surface while
// keeping the upstream code visible for debugging.
func failUpstreamError(w http.ResponseWriter, err error) {
	kind := kindOf(err)
	msg := err.Error()
	code := kind
	var ue *UpstreamError
	if asUpstream(err, &ue) && ue.Code != "" {
		code = ue.Code
	}
	failWithMessage(w, statusFor(kind), code, kind, msg)
}

func failWithMessage(w http.ResponseWriter, status int, code, kind, message string) {
	writeJSON(w, status, M{"error": M{"type": kind, "code": code, "message": message}})
}

func asUpstream(err error, out **UpstreamError) bool {
	for err != nil {
		if ue, ok := err.(*UpstreamError); ok {
			*out = ue
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}

// decode reads a bounded JSON body and rejects trailing garbage, which is what
// distinguishes a malformed client from a merely unusual one.
func decode(w http.ResponseWriter, r *http.Request, v any) error {
	r.Body = http.MaxBytesReader(w, r.Body, 96<<20)
	d := json.NewDecoder(r.Body)
	d.UseNumber()
	if e := d.Decode(v); e != nil {
		return e
	}
	var extra any
	if e := d.Decode(&extra); e != io.EOF {
		return errTrailingJSON
	}
	return nil
}

var (
	errTrailingJSON         = &UpstreamError{Kind: failUpstream, Msg: "请求体包含多余内容"}
	errMissingAdminPassword = &UpstreamError{Kind: failUpstream, Msg: "RELAY_ADMIN_PASSWORD 不能为空"}
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "keygen" {
		// stdout, not stderr: this value is captured by shell substitution in the
		// documented setup flow.
		fmt.Println(base64Key())
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		// Probe the port this process would actually listen on, so a deployment
		// that overrides RELAY_LISTEN does not get a false unhealthy verdict.
		c := http.Client{Timeout: 3 * time.Second}
		resp, e := c.Get("http://127.0.0.1:" + healthcheckPort() + "/health")
		if e != nil {
			os.Exit(1)
		}
		resp.Body.Close()
		if resp.StatusCode != 200 {
			os.Exit(1)
		}
		return
	}

	cfg := loadConfig()
	a, e := newApp(cfg)
	if e != nil {
		logFatal(e)
	}
	if _, e = a.store.ensureBootstrapKey(); e != nil {
		logFatal(e)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	a.root = ctx

	srv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           a.handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    32 << 10,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	go func() {
		<-ctx.Done()
		c, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = srv.Shutdown(c)
	}()

	a.logf("豆包中继已启动：%s（管理页 http://127.0.0.1:%s ）", cfg.Addr, portOf(cfg.Addr))
	if e = srv.ListenAndServe(); e != nil && !strings.Contains(e.Error(), "Server closed") {
		logFatal(e)
	}
}

// healthcheckPort resolves the local port from RELAY_LISTEN, then PORT, then the
// default. A host wildcard such as 0.0.0.0 still means loopback for a self-check.
func healthcheckPort() string {
	if listen := strings.TrimSpace(os.Getenv("RELAY_LISTEN")); listen != "" {
		if _, port, e := net.SplitHostPort(listen); e == nil && port != "" {
			return port
		}
	}
	return env("PORT", "8317")
}

func portOf(addr string) string {
	if i := strings.LastIndex(addr, ":"); i >= 0 {
		if p := addr[i+1:]; p != "" {
			return p
		}
	}
	return strconv.Itoa(8317)
}
