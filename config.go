package main

import (
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config is resolved once at startup from the environment. Every value has a
// documented default so `docker compose up` works with only the two required
// secrets.
type Config struct {
	Addr          string
	DataDir       string
	AdminPassword string
	MasterKey     string
	SecureCookie  bool

	AccountMode string
	Concurrency int
	QueueWait   time.Duration
	MinInterval time.Duration
	Timeout     time.Duration

	// ImageTimeout covers the whole image pipeline: reference upload plus the
	// upstream generation stream. Doubao routinely takes over a minute.
	ImageTimeout time.Duration
	// VideoTimeout covers submission and the full asynchronous render poll.
	VideoTimeout time.Duration

	// CdpURL, when set, makes the relay execute upstream calls inside a real
	// Chrome/Edge page over CDP. Doubao's risk control scores bare HTTP clients
	// far lower, so this is the supported way to keep a personal account usable.
	CdpURL string
	// Upstream mirrors the public site; kept configurable so tests never touch
	// the real network.
	Upstream string

	Version string
}

func env(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func envInt(k string, d, lo, hi int) int {
	raw := os.Getenv(k)
	if raw == "" {
		return d
	}
	n, e := strconv.Atoi(raw)
	if e != nil || n < lo || n > hi {
		log.Fatalf("%s 必须是 %d..%d 的整数", k, lo, hi)
	}
	return n
}

func loadConfig() Config {
	n := envInt("RELAY_MAX_CONCURRENT", 2, 1, 8)
	queue := envInt("RELAY_ACCOUNT_QUEUE_MS", 30000, 0, 300000)
	gap := envInt("RELAY_ACCOUNT_MIN_INTERVAL_MS", 0, 0, 60000)
	timeout := envInt("RELAY_UPSTREAM_TIMEOUT_SEC", 300, 30, 1200)
	image := envInt("RELAY_IMAGE_TIMEOUT_SEC", 300, 30, 1200)
	video := envInt("RELAY_VIDEO_TIMEOUT_SEC", 900, 60, 3600)
	mode := env("RELAY_ACCOUNT_MODE", AccountModeFailover)
	if mode != AccountModeFailover && mode != AccountModeBalance {
		log.Fatal("RELAY_ACCOUNT_MODE 必须是 failover 或 balance")
	}
	return Config{
		Addr:          env("RELAY_LISTEN", "0.0.0.0:"+env("PORT", "8317")),
		DataDir:       env("RELAY_DATA_DIR", "data"),
		AdminPassword: os.Getenv("RELAY_ADMIN_PASSWORD"),
		MasterKey:     os.Getenv("RELAY_MASTER_KEY"),
		SecureCookie:  env("RELAY_SECURE_COOKIE", "false") == "true",
		AccountMode:   mode,
		Concurrency:   n,
		QueueWait:     time.Duration(queue) * time.Millisecond,
		MinInterval:   time.Duration(gap) * time.Millisecond,
		Timeout:       time.Duration(timeout) * time.Second,
		ImageTimeout:  time.Duration(image) * time.Second,
		VideoTimeout:  time.Duration(video) * time.Second,
		CdpURL:        strings.TrimRight(strings.TrimSpace(os.Getenv("DOUBAO_CDP_URL")), "/"),
		Upstream:      strings.TrimRight(env("DOUBAO_UPSTREAM", "https://www.doubao.com"), "/"),
		Version:       "0.1.0",
	}
}

// newHTTPClient builds the transport used for every upstream call.
//
// Redirects are followed only when they stay on the same host and scheme. Doubao
// answers several endpoints (notably /passport/account/info/v2) with a 307 to the
// trailing-slash form of the same path; treating that as an auth failure made
// every credential probe fail while the credentials were fine. Cross-host
// redirects still surface as failures, because those are the login redirects that
// genuinely mean the session is gone.
func newHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 4 {
				return http.ErrUseLastResponse
			}
			first := via[0]
			if req.URL.Host != first.URL.Host || req.URL.Scheme != first.URL.Scheme {
				return http.ErrUseLastResponse
			}
			return nil
		},
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			MaxIdleConns:          32,
			MaxIdleConnsPerHost:   8,
			MaxConnsPerHost:       16,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: 45 * time.Second,
			ForceAttemptHTTP2:     true,
		},
	}
}
