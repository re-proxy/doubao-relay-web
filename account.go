package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"time"
)

// AccountInfo is what a credential probe recovers from Doubao. It is shown in
// the console so an operator can tell which login a row belongs to without ever
// reading the cookie back out of the encrypted store.
type AccountInfo struct {
	OK       bool   `json:"ok"`
	UserID   string `json:"user_id,omitempty"`
	Nickname string `json:"nickname,omitempty"`
	Avatar   string `json:"avatar,omitempty"`
	Error    string `json:"error,omitempty"`
}

// probeAccount validates a cookie jar against the passport endpoint. It is the
// only read-only call that proves a session is still alive without spending an
// image or video generation.
func (u *Upstream) probeAccount(ctx context.Context, cookie string) AccountInfo {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	resp, e := u.request(ctx, "POST", "/passport/account/info/v2", cookie, nil, 15*time.Second)
	if e != nil {
		return AccountInfo{Error: errText(e)}
	}
	defer resp.Body.Close()
	if e = checkStatus(resp); e != nil {
		return AccountInfo{Error: errText(e)}
	}
	body, e := readAll(resp.Body, 1<<20)
	if e != nil {
		return AccountInfo{Error: "读取账号信息失败"}
	}
	var payload M
	if e = json.Unmarshal([]byte(body), &payload); e != nil {
		return AccountInfo{Error: "账号信息不是有效 JSON"}
	}
	// The endpoint wraps its payload in different envelopes over time; walk both.
	data := payload
	if inner := obj(payload["data"]); len(inner) > 0 {
		data = inner
	}
	userID := firstNonEmpty(str(data, "user_id"), str(data, "user_id_str"), str(data, "uid"))
	nick := firstNonEmpty(str(data, "screen_name"), str(data, "nickname"), str(data, "name"))
	avatar := firstNonEmpty(str(data, "avatar_url"), str(data, "avatar_thumb"), str(data, "avatar_larger"))
	if userID == "" && nick == "" {
		return AccountInfo{Error: "豆包未返回账号信息，Cookie 可能已过期"}
	}
	return AccountInfo{OK: true, UserID: userID, Nickname: nick, Avatar: avatar}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// drain closes a response without caring about its body.
func drain(resp *http.Response) {
	if resp == nil || resp.Body == nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
}
