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
	// Expired distinguishes "this login is dead" from "the request failed", so
	// the console can tell an operator to log in again instead of to retry.
	Expired bool `json:"expired,omitempty"`
}

// probeAccount validates a cookie jar against the passport endpoint. It is the
// only read-only call that proves a session is still alive without spending an
// image or video generation.
//
// The path carries its trailing slash on purpose: Doubao 307-redirects the bare
// form, and the redirect is what originally made every probe look like a failure.
// The client follows same-host redirects as a second line of defence.
func (u *Upstream) probeAccount(ctx context.Context, cookie string) AccountInfo {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	resp, e := u.requestWithQuery(ctx, "POST", "/passport/account/info/v2/", cookie, M{},
		map[string]string{"account_sdk_source": "web"}, 15*time.Second)
	if e != nil {
		return AccountInfo{Error: errText(e)}
	}
	defer resp.Body.Close()
	if e = checkStatus(resp); e != nil {
		// A redirect that left the host is how an expired login is signalled.
		if kindOf(e) == failSession {
			return AccountInfo{Error: errText(e), Expired: true}
		}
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

	// The endpoint reports an expired session as HTTP 200 with an error envelope:
	// {"data":{"error_code":13,"description":"会话过期，请重新登录"},"message":"error"}
	if code := number(obj(payload["data"]), "error_code", 0); code != 0 {
		desc := firstNonEmpty(str(obj(payload["data"]), "description"), str(payload, "message"))
		if desc == "" {
			desc = "豆包拒绝了该登录态"
		}
		return AccountInfo{Error: desc, Expired: code == 13}
	}

	// The endpoint wraps its payload in different envelopes over time; walk both.
	data := payload
	if inner := obj(payload["data"]); len(inner) > 0 {
		data = inner
	}
	userID := firstNonEmpty(str(data, "user_id"), str(data, "user_id_str"), str(data, "uid"))
	if userID == "0" {
		userID = ""
	}
	nick := firstNonEmpty(str(data, "screen_name"), str(data, "nickname"), str(data, "name"))
	avatar := firstNonEmpty(str(data, "avatar_url"), str(data, "avatar_thumb"), str(data, "avatar_larger"))
	if userID == "" && nick == "" {
		return AccountInfo{Error: "豆包未返回账号信息，Cookie 可能已过期", Expired: true}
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
