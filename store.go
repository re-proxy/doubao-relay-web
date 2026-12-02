package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// The whole relay state lives in one AES-256-GCM sealed file so a deployment is
// still a single binary plus one volume. Cookies are credentials: they are
// never written in plaintext and never rendered back to the browser.
const stateAAD = "doubao-relay-web:v1"

// errKeyLimit is the sentinel for the per-profile key cap, so the HTTP layer can
// answer 400 without re-parsing a message.
var errKeyLimit = errors.New("key_limit_reached")

type Account struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Enabled   bool   `json:"enabled"`
	SessionID string `json:"session_id"`
	// CookieHeader keeps the complete browser cookie jar, including ttwid and
	// passport_csrf_token. Doubao's risk control rejects a bare sessionid, so the
	// full header is the credential that actually works.
	CookieHeader string `json:"cookie_header"`
	UserID       string `json:"user_id,omitempty"`
	Nickname     string `json:"nickname,omitempty"`
	Source       string `json:"source,omitempty"`
	Created      int64  `json:"created"`
	Updated      int64  `json:"updated"`
	// Check mirrors the last credential probe so the console can show freshness.
	Check M `json:"check,omitempty"`
	// Exhausted marks an account the upstream refused for quota or risk reasons.
	// The pool keeps it as a last resort so the client sees the real error.
	Exhausted     bool   `json:"exhausted,omitempty"`
	ExhaustReason string `json:"exhaust_reason,omitempty"`
	ExhaustedAt   int64  `json:"exhausted_at,omitempty"`
}

type APIKey struct {
	ID      string    `json:"id"`
	Name    string    `json:"name"`
	Secret  string    `json:"secret"`
	Enabled bool      `json:"enabled"`
	Created time.Time `json:"created"`
}

type ModelSetting struct {
	Disabled bool   `json:"disabled"`
	Alias    string `json:"alias"`
}

// Usage is the per-request record shown in the console. It intentionally keeps
// prompt text at zero length: this relay carries images and video prompts users
// may consider private, so only metadata is retained.
type Usage struct {
	Time       time.Time `json:"time"`
	Kind       string    `json:"kind"`
	Model      string    `json:"model"`
	Account    string    `json:"account"`
	Success    bool      `json:"success"`
	Status     int       `json:"status"`
	DurationMS int64     `json:"duration_ms"`
	Detail     string    `json:"detail,omitempty"`
	Result     string    `json:"result,omitempty"`
	Images     []string  `json:"images,omitempty"`
}

type State struct {
	Accounts          []Account               `json:"accounts"`
	Keys              []APIKey                `json:"keys,omitempty"`
	Models            map[string]ModelSetting `json:"models,omitempty"`
	Usage             []Usage                 `json:"usage,omitempty"`
	AccountMode       string                  `json:"account_mode,omitempty"`
	StickyAccountID   string                  `json:"sticky_account_id,omitempty"`
	ControlSessionKey string                  `json:"control_session_key,omitempty"`
}

type Store struct {
	mu    sync.Mutex
	state State
	dir   string
	aead  cipher.AEAD
}

func openStore(dir, key string) (*Store, error) {
	raw, e := base64.StdEncoding.DecodeString(key)
	if e != nil || len(raw) != 32 {
		return nil, errors.New("RELAY_MASTER_KEY 必须是标准 Base64 编码的 32 字节密钥")
	}
	if e = os.MkdirAll(dir, 0o700); e != nil {
		return nil, e
	}
	block, e := aes.NewCipher(raw)
	if e != nil {
		return nil, e
	}
	aead, e := cipher.NewGCM(block)
	if e != nil {
		return nil, e
	}
	s := &Store{dir: dir, aead: aead, state: State{Models: map[string]ModelSetting{}}}
	b, e := os.ReadFile(filepath.Join(dir, "state.enc"))
	if os.IsNotExist(e) {
		return s, s.saveLocked()
	}
	if e != nil {
		return nil, e
	}
	if len(b) < aead.NonceSize() {
		return nil, errors.New("加密状态文件已损坏")
	}
	plain, e := aead.Open(nil, b[:aead.NonceSize()], b[aead.NonceSize():], []byte(stateAAD))
	if e != nil {
		return nil, errors.New("无法解密状态文件：请检查 RELAY_MASTER_KEY 是否与首次启动时一致")
	}
	if e = json.Unmarshal(plain, &s.state); e != nil {
		return nil, e
	}
	if s.state.Models == nil {
		s.state.Models = map[string]ModelSetting{}
	}
	return s, nil
}

// saveLocked must be called with s.mu held. It writes a temp file, fsyncs it and
// renames, so a crash cannot leave a half-written credential store.
func (s *Store) saveLocked() error {
	b, e := json.Marshal(s.state)
	if e != nil {
		return e
	}
	nonce := make([]byte, s.aead.NonceSize())
	if _, e = rand.Read(nonce); e != nil {
		return e
	}
	sealed := s.aead.Seal(nonce, nonce, b, []byte(stateAAD))
	tmp := filepath.Join(s.dir, "state.tmp")
	f, e := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if e != nil {
		return e
	}
	if _, e = f.Write(sealed); e == nil {
		e = f.Sync()
	}
	ce := f.Close()
	if e != nil {
		return e
	}
	if ce != nil {
		return ce
	}
	return os.Rename(tmp, filepath.Join(s.dir, "state.enc"))
}

func (s *Store) all() []Account {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Account{}, s.state.Accounts...)
}

func (s *Store) enabled() ([]Account, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []Account{}
	for _, a := range s.state.Accounts {
		if a.Enabled {
			out = append(out, a)
		}
	}
	return out, len(out) > 0
}

func (s *Store) find(id string) (Account, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.state.Accounts {
		if a.ID == id {
			return a, true
		}
	}
	return Account{}, false
}

// findBySession resolves the account a sessionid cookie belongs to. Cookie
// refresh keeps the same sessionid, so this is the stable identity.
func (s *Store) findBySession(sessionID string) (Account, bool) {
	if sessionID == "" {
		return Account{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.state.Accounts {
		if a.SessionID == sessionID && a.SessionID != "" {
			return a, true
		}
	}
	return Account{}, false
}

func (s *Store) putAccount(a Account) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, v := range s.state.Accounts {
		if v.ID == a.ID {
			s.state.Accounts[i] = a
			return s.saveLocked()
		}
	}
	s.state.Accounts = append(s.state.Accounts, a)
	return s.saveLocked()
}

func (s *Store) removeAccount(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.state.Accounts[:0]
	for _, a := range s.state.Accounts {
		if a.ID != id {
			out = append(out, a)
		}
	}
	if len(out) == 0 {
		s.state.Accounts = nil
	} else {
		s.state.Accounts = out
	}
	if s.state.StickyAccountID == id {
		s.state.StickyAccountID = ""
	}
	return s.saveLocked()
}

func (s *Store) setEnabled(id string, on bool) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.state.Accounts {
		if s.state.Accounts[i].ID == id {
			s.state.Accounts[i].Enabled = on
			return true, s.saveLocked()
		}
	}
	return false, nil
}

func (s *Store) rename(id, name string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.state.Accounts {
		if s.state.Accounts[i].ID == id {
			s.state.Accounts[i].Name = name
			return true, s.saveLocked()
		}
	}
	return false, nil
}

// touchAccount records the outcome of a credential probe.
func (s *Store) touchAccount(id string, check M) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.state.Accounts {
		if s.state.Accounts[i].ID == id {
			s.state.Accounts[i].Check = check
			s.state.Accounts[i].Updated = nowUnix()
			return s.saveLocked()
		}
	}
	return nil
}

// markExhausted keeps a drained or risk-blocked account out of normal rotation
// until an operator clears the mark or a probe proves it works again.
func (s *Store) markExhausted(id, reason string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.state.Accounts {
		acc := &s.state.Accounts[i]
		if acc.ID != id {
			continue
		}
		if acc.Exhausted && acc.ExhaustReason == reason {
			return true, nil
		}
		acc.Exhausted = true
		acc.ExhaustReason = reason
		acc.ExhaustedAt = nowUnix()
		return true, s.saveLocked()
	}
	return false, nil
}

func (s *Store) clearExhausted(id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.state.Accounts {
		acc := &s.state.Accounts[i]
		if acc.ID != id {
			continue
		}
		if !acc.Exhausted && acc.ExhaustReason == "" && acc.ExhaustedAt == 0 {
			return true, nil
		}
		acc.Exhausted, acc.ExhaustReason, acc.ExhaustedAt = false, "", 0
		return true, s.saveLocked()
	}
	return false, nil
}

func (s *Store) clearAllExhausted() (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	recovered := 0
	for i := range s.state.Accounts {
		acc := &s.state.Accounts[i]
		if !acc.Exhausted && acc.ExhaustReason == "" && acc.ExhaustedAt == 0 {
			continue
		}
		acc.Exhausted, acc.ExhaustReason, acc.ExhaustedAt = false, "", 0
		recovered++
	}
	if recovered == 0 {
		return 0, nil
	}
	return recovered, s.saveLocked()
}

func (s *Store) moveAccount(id string, delta int) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	index := -1
	for i := range s.state.Accounts {
		if s.state.Accounts[i].ID == id {
			index = i
			break
		}
	}
	if index < 0 {
		return false, nil
	}
	target := index + delta
	if target < 0 {
		target = 0
	}
	if target >= len(s.state.Accounts) {
		target = len(s.state.Accounts) - 1
	}
	if target == index {
		return true, nil
	}
	accounts := s.state.Accounts
	moved := accounts[index]
	rest := make([]Account, 0, len(accounts)-1)
	rest = append(rest, accounts[:index]...)
	rest = append(rest, accounts[index+1:]...)
	out := make([]Account, 0, len(accounts))
	out = append(out, rest[:target]...)
	out = append(out, moved)
	out = append(out, rest[target:]...)
	s.state.Accounts = out
	return true, s.saveLocked()
}

func (s *Store) moveToTop(id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	index := -1
	for i := range s.state.Accounts {
		if s.state.Accounts[i].ID == id {
			index = i
			break
		}
	}
	if index < 0 {
		return false, nil
	}
	if index == 0 {
		return true, nil
	}
	accounts := s.state.Accounts
	out := make([]Account, 0, len(accounts))
	out = append(out, accounts[index])
	out = append(out, accounts[:index]...)
	out = append(out, accounts[index+1:]...)
	s.state.Accounts = out
	return true, s.saveLocked()
}

func (s *Store) record(u Usage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.Usage = append(s.state.Usage, u)
	if len(s.state.Usage) > 500 {
		s.state.Usage = s.state.Usage[len(s.state.Usage)-500:]
	}
	return s.saveLocked()
}

func (s *Store) usage() []Usage {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Usage{}, s.state.Usage...)
}

func (s *Store) clearUsage() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.Usage = nil
	return s.saveLocked()
}

func (s *Store) setting(id string) ModelSetting {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state.Models[id]
}

func (s *Store) settings() map[string]ModelSetting {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]ModelSetting, len(s.state.Models))
	for k, v := range s.state.Models {
		out[k] = v
	}
	return out
}

func (s *Store) setSetting(id string, v ModelSetting) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state.Models == nil {
		s.state.Models = map[string]ModelSetting{}
	}
	if v.Disabled || v.Alias != "" {
		s.state.Models[id] = v
	} else {
		delete(s.state.Models, id)
	}
	return s.saveLocked()
}

func (s *Store) accountMode() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state.AccountMode
}

func (s *Store) setAccountMode(mode string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.AccountMode = mode
	return s.saveLocked()
}

func (s *Store) sticky() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state.StickyAccountID
}

func (s *Store) setSticky(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.StickyAccountID = id
	return s.saveLocked()
}

// keysLocked returns every usable API key, including the one generated on first
// boot. The legacy bootstrap key is not hidden so the console can revoke it.
func (s *Store) keysLocked() []APIKey {
	return append([]APIKey{}, s.state.Keys...)
}

func (s *Store) keys() []APIKey {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.keysLocked()
}

func (s *Store) validKey(key string) bool {
	if key == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range s.keysLocked() {
		if k.Enabled && equal(key, k.Secret) {
			return true
		}
	}
	return false
}

func (s *Store) createKey(name string) (APIKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.state.Keys) >= 32 {
		return APIKey{}, errKeyLimit
	}
	k := APIKey{ID: randomID(), Name: name, Secret: secret(), Enabled: true, Created: time.Now()}
	s.state.Keys = append(s.state.Keys, k)
	if e := s.saveLocked(); e != nil {
		return APIKey{}, e
	}
	return k, nil
}

func (s *Store) removeKey(id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.state.Keys[:0]
	found := false
	for _, k := range s.state.Keys {
		if k.ID == id {
			found = true
			continue
		}
		out = append(out, k)
	}
	if !found {
		return false, nil
	}
	if len(out) == 0 {
		s.state.Keys = nil
	} else {
		s.state.Keys = out
	}
	return true, s.saveLocked()
}

func (s *Store) toggleKey(id string, on bool) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.state.Keys {
		if s.state.Keys[i].ID == id {
			s.state.Keys[i].Enabled = on
			return true, s.saveLocked()
		}
	}
	return false, nil
}

// ensureBootstrapKey creates the first API key on an empty deployment so the
// console can show a working Base URL and key without an extra manual step.
func (s *Store) ensureBootstrapKey() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.state.Keys) > 0 {
		return "", nil
	}
	k := APIKey{ID: randomID(), Name: "默认密钥", Secret: secret(), Enabled: true, Created: time.Now()}
	s.state.Keys = append(s.state.Keys, k)
	if e := s.saveLocked(); e != nil {
		return "", e
	}
	return k.Secret, nil
}
