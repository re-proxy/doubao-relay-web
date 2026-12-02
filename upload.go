package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"io"
	"mime"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// Doubao accepts reference images only after they are uploaded into its own
// ImageX service: prepare_upload mints temporary credentials, ImageX signs an
// upload slot, the bytes go to TOS, and the resulting store URI becomes the
// attachment key. This file reimplements that four-step flow.

const (
	imageXRegion  = "cn-north-1"
	imageXService = "imagex"
	maxRefBytes   = 20 << 20
)

// uploadedRef is one reference image that made it into Doubao's storage.
type uploadedRef struct {
	Key    string
	Name   string
	Width  int
	Height int
}

// uploadReferences uploads each reference in order and silently drops the ones
// that fail, matching the reference relay: one bad image should not fail a
// generation that could still run with the rest.
func (u *Upstream) uploadReferences(ctx context.Context, cookie string, refs []string) []uploadedRef {
	out := []uploadedRef{}
	for _, raw := range refs {
		ref, e := u.uploadOneReference(ctx, cookie, raw)
		if e != nil {
			continue
		}
		out = append(out, ref)
	}
	return out
}

type imageXAuth struct {
	serviceID    string
	uploadHost   string
	accessKey    string
	secretKey    string
	sessionToken string
}

func (u *Upstream) uploadOneReference(ctx context.Context, cookie, raw string) (uploadedRef, error) {
	data, mimeType, name, e := loadImageInput(ctx, raw)
	if e != nil {
		return uploadedRef{}, e
	}
	if len(data) > maxRefBytes {
		return uploadedRef{}, fmt.Errorf("参考图超过 20MB")
	}
	width, height := sniffDimensions(data)

	auth, e := u.prepareUpload(ctx, cookie)
	if e != nil {
		return uploadedRef{}, e
	}
	slot, e := applyImageUpload(ctx, auth, len(data), extForMime(mimeType))
	if e != nil {
		return uploadedRef{}, e
	}
	if e = uploadToTOS(ctx, slot, data, mimeType); e != nil {
		return uploadedRef{}, e
	}
	// Commit is best-effort: a failed commit still leaves a usable object.
	commitImageUpload(ctx, auth, slot)

	return uploadedRef{Key: slot.storeURI, Name: name, Width: width, Height: height}, nil
}

// loadImageInput turns a data URI, an http(s) URL, or bare base64 into bytes.
func loadImageInput(ctx context.Context, raw string) ([]byte, string, string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, "", "", fmt.Errorf("空的参考图")
	}
	if strings.HasPrefix(raw, "data:") {
		comma := strings.Index(raw, ",")
		if comma < 0 {
			return nil, "", "", fmt.Errorf("无效的 data URL")
		}
		header := raw[:comma]
		mimeType := "image/png"
		if semi := strings.Index(header, ";"); semi > 5 {
			mimeType = header[5:semi]
		}
		data, e := base64.StdEncoding.DecodeString(raw[comma+1:])
		if e != nil {
			return nil, "", "", fmt.Errorf("data URL 不是有效 base64")
		}
		return data, mimeType, "ref" + extForMime(mimeType), nil
	}
	if strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "https://") {
		req, e := http.NewRequestWithContext(ctx, "GET", raw, nil)
		if e != nil {
			return nil, "", "", e
		}
		req.Header.Set("User-Agent", doubaoUA)
		req.Header.Set("Accept", "image/*")
		resp, e := http.DefaultClient.Do(req)
		if e != nil {
			return nil, "", "", fmt.Errorf("下载参考图失败：%w", e)
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			return nil, "", "", fmt.Errorf("下载参考图失败：HTTP %d", resp.StatusCode)
		}
		data, e := io.ReadAll(io.LimitReader(resp.Body, maxRefBytes+1))
		if e != nil {
			return nil, "", "", fmt.Errorf("读取参考图失败")
		}
		mimeType := resp.Header.Get("Content-Type")
		if mimeType == "" {
			mimeType = "image/png"
		}
		if semi := strings.Index(mimeType, ";"); semi > 0 {
			mimeType = mimeType[:semi]
		}
		return data, mimeType, "ref" + extForMime(mimeType), nil
	}
	data, e := base64.StdEncoding.DecodeString(strings.ReplaceAll(raw, "\n", ""))
	if e != nil || len(data) < 32 {
		return nil, "", "", fmt.Errorf("参考图既不是 URL 也不是有效 base64")
	}
	return data, "image/png", "ref.png", nil
}

func extForMime(mimeType string) string {
	switch strings.ToLower(mimeType) {
	case "image/jpeg", "image/jpg":
		return ".jpg"
	case "image/webp":
		return ".webp"
	default:
		return ".png"
	}
}

// prepareUpload mints the temporary ImageX credentials.
func (u *Upstream) prepareUpload(ctx context.Context, cookie string) (imageXAuth, error) {
	body := M{"tenant_id": "5", "scene_id": "5", "resource_type": 2}
	resp, e := u.request(ctx, "POST", "/alice/resource/prepare_upload", cookie, body, 30*time.Second)
	if e != nil {
		return imageXAuth{}, e
	}
	defer resp.Body.Close()
	if e = checkStatus(resp); e != nil {
		return imageXAuth{}, e
	}
	raw, e := readAll(resp.Body, 1<<20)
	if e != nil {
		return imageXAuth{}, upstreamErr(failUpstream, "", "读取上传凭证失败")
	}
	var payload M
	if e = json.Unmarshal([]byte(raw), &payload); e != nil {
		return imageXAuth{}, upstreamErr(failUpstream, "", "上传凭证不是有效 JSON")
	}
	data := payload
	if inner := obj(payload["data"]); len(inner) > 0 {
		data = inner
	}
	token := obj(data["upload_auth_token"])
	if len(token) == 0 {
		return imageXAuth{}, upstreamErr(failUpstream, "", "豆包未返回上传凭证：参考图上传被拒绝")
	}
	return imageXAuth{
		serviceID:    str(data, "service_id"),
		uploadHost:   str(data, "upload_host"),
		accessKey:    str(token, "access_key"),
		secretKey:    str(token, "secret_key"),
		sessionToken: str(token, "session_token"),
	}, nil
}

type uploadSlot struct {
	storeURI string
	auth     string
	tosHost  string
}

// applyImageUpload asks ImageX to allocate a storage slot and receives the
// signed authorization for the actual byte upload.
func applyImageUpload(ctx context.Context, auth imageXAuth, size int, ext string) (uploadSlot, error) {
	params := M{
		"Action":        "ApplyImageUpload",
		"Version":       "2018-08-01",
		"ServiceId":     auth.serviceID,
		"NeedFallback":  "true",
		"UploadNum":     "1",
		"FileSize":      fmt.Sprint(size),
		"FileExtension": ext,
	}
	flat := map[string]string{}
	for k, v := range params {
		flat[k] = fmt.Sprint(v)
	}
	authz, amzDate := signV4("GET", auth.uploadHost, "/", flat, auth.sessionToken, auth.accessKey, auth.secretKey, "", false)
	target := "https://" + auth.uploadHost + "/?" + canonicalQuery(flat)
	req, e := http.NewRequestWithContext(ctx, "GET", target, nil)
	if e != nil {
		return uploadSlot{}, e
	}
	req.Header.Set("x-amz-date", amzDate)
	req.Header.Set("x-amz-security-token", auth.sessionToken)
	req.Header.Set("X-Security-Token", auth.sessionToken)
	req.Header.Set("authorization", authz)

	resp, e := http.DefaultClient.Do(req)
	if e != nil {
		return uploadSlot{}, fmt.Errorf("申请上传槽位失败：%w", e)
	}
	defer resp.Body.Close()
	raw, e := readAll(resp.Body, 1<<20)
	if e != nil {
		return uploadSlot{}, fmt.Errorf("读取上传槽位失败")
	}
	var payload M
	if e = json.Unmarshal([]byte(raw), &payload); e != nil {
		return uploadSlot{}, fmt.Errorf("上传槽位不是有效 JSON")
	}
	address := obj(obj(payload["Result"])["UploadAddress"])
	infos := list(address["StoreInfos"])
	if len(infos) == 0 {
		return uploadSlot{}, fmt.Errorf("上传槽位为空：%s", snippet(raw, 200))
	}
	first := obj(infos[0])
	hosts := list(address["UploadHosts"])
	if len(hosts) == 0 {
		return uploadSlot{}, fmt.Errorf("上传槽位缺少主机")
	}
	host, _ := hosts[0].(string)
	return uploadSlot{storeURI: str(first, "StoreUri"), auth: str(first, "Auth"), tosHost: host}, nil
}

func uploadToTOS(ctx context.Context, slot uploadSlot, data []byte, mimeType string) error {
	if slot.storeURI == "" || slot.tosHost == "" {
		return fmt.Errorf("上传槽位不完整")
	}
	target := "https://" + slot.tosHost + "/upload/v1/" + slot.storeURI
	req, e := http.NewRequestWithContext(ctx, "POST", target, strings.NewReader(string(data)))
	if e != nil {
		return e
	}
	req.Header.Set("Authorization", slot.auth)
	req.Header.Set("Content-CRC32", crc32Hex(data))
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	req.Header.Set("Content-Type", mimeType)
	resp, e := http.DefaultClient.Do(req)
	if e != nil {
		return fmt.Errorf("上传参考图失败：%w", e)
	}
	defer resp.Body.Close()
	raw, _ := readAll(resp.Body, 1<<20)
	var payload M
	_ = json.Unmarshal([]byte(raw), &payload)
	code := str(payload, "code")
	if resp.StatusCode != 200 || (code != "" && code != "2000") {
		return fmt.Errorf("上传参考图被拒：HTTP %d code=%s", resp.StatusCode, code)
	}
	return nil
}

func commitImageUpload(ctx context.Context, auth imageXAuth, slot uploadSlot) {
	params := map[string]string{
		"Action":    "CommitImageUpload",
		"Version":   "2018-08-01",
		"ServiceId": auth.serviceID,
	}
	session := M{
		"accountType": "ImageX",
		"appId":       "",
		"bizType":     "",
		"fileType":    "image",
		"legal":       "",
		"storeInfos":  mustJSONString([]any{M{"StoreUri": slot.storeURI, "Auth": slot.auth, "UploadID": "", "UploadHeader": nil, "StorageHeader": nil}}),
		"uploadHost":  slot.tosHost,
		"uri":         slot.storeURI,
		"userId":      "",
	}
	bodyStr := mustJSONString(M{"SessionKey": base64.StdEncoding.EncodeToString([]byte(mustJSONString(session)))})
	payloadHash := sha256HexHex([]byte(bodyStr))
	authz, amzDate := signV4("POST", auth.uploadHost, "/", params, auth.sessionToken, auth.accessKey, auth.secretKey, payloadHash, true)
	target := "https://" + auth.uploadHost + "/?" + canonicalQuery(params)
	req, e := http.NewRequestWithContext(ctx, "POST", target, strings.NewReader(bodyStr))
	if e != nil {
		return
	}
	req.Header.Set("x-amz-date", amzDate)
	req.Header.Set("x-amz-security-token", auth.sessionToken)
	req.Header.Set("x-amz-content-sha256", payloadHash)
	req.Header.Set("content-type", "application/json")
	req.Header.Set("authorization", authz)
	if resp, e := http.DefaultClient.Do(req); e == nil {
		drain(resp)
	}
}

// signV4 implements the AWS Signature V4 subset ImageX expects.
func signV4(method, host, path string, params map[string]string, sessionToken, accessKey, secretKey, payloadHash string, signContentSha bool) (string, string) {
	amzDate, dateStamp := amzDates(time.Now())
	headers := map[string]string{"host": host, "x-amz-date": amzDate}
	if sessionToken != "" {
		headers["x-amz-security-token"] = sessionToken
	}
	if payloadHash == "" {
		payloadHash = sha256HexHex(nil)
	}
	if signContentSha {
		headers["x-amz-content-sha256"] = payloadHash
	}
	names := make([]string, 0, len(headers))
	for k := range headers {
		names = append(names, k)
	}
	sort.Strings(names)
	var canonicalHeaders strings.Builder
	for _, k := range names {
		canonicalHeaders.WriteString(k + ":" + headers[k] + "\n")
	}
	signedHeaders := strings.Join(names, ";")
	canonicalRequest := strings.Join([]string{
		method, path, canonicalQuery(params), canonicalHeaders.String(), signedHeaders, payloadHash,
	}, "\n")
	scope := dateStamp + "/" + imageXRegion + "/" + imageXService + "/aws4_request"
	stringToSign := strings.Join([]string{"AWS4-HMAC-SHA256", amzDate, scope, sha256HexHex([]byte(canonicalRequest))}, "\n")

	kDate := hmacSHA256([]byte("AWS4"+secretKey), dateStamp)
	kRegion := hmacSHA256(kDate, imageXRegion)
	kService := hmacSHA256(kRegion, imageXService)
	kSigning := hmacSHA256(kService, "aws4_request")
	signature := hex.EncodeToString(hmacSHA256(kSigning, stringToSign))
	authz := "AWS4-HMAC-SHA256 Credential=" + accessKey + "/" + scope + ", SignedHeaders=" + signedHeaders + ", Signature=" + signature
	return authz, amzDate
}

func sha256HexHex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func hmacSHA256(key []byte, data string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(data))
	return h.Sum(nil)
}

func canonicalQuery(params map[string]string) string {
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, rfc3986(k)+"="+rfc3986(params[k]))
	}
	return strings.Join(parts, "&")
}

func rfc3986(s string) string {
	return strings.ReplaceAll(url.QueryEscape(s), "+", "%20")
}

func amzDates(t time.Time) (string, string) {
	utc := t.UTC()
	dateStamp := utc.Format("20060102")
	return utc.Format("20060102T150405Z"), dateStamp
}

func crc32Hex(data []byte) string {
	return fmt.Sprintf("%08x", crc32.ChecksumIEEE(data))
}

// sniffDimensions reads image dimensions without decoding pixel data.
func sniffDimensions(data []byte) (int, int) {
	if len(data) > 24 && data[0] == 0x89 && data[1] == 'P' && data[2] == 'N' && data[3] == 'G' {
		w := int(data[16])<<24 | int(data[17])<<16 | int(data[18])<<8 | int(data[19])
		h := int(data[20])<<24 | int(data[21])<<16 | int(data[22])<<8 | int(data[23])
		return w, h
	}
	if len(data) > 4 && data[0] == 0xFF && data[1] == 0xD8 {
		i := 2
		for i+9 < len(data) {
			if data[i] != 0xFF {
				i++
				continue
			}
			marker := data[i+1]
			if marker == 0xD8 || marker == 0x01 || (marker >= 0xD0 && marker <= 0xD7) {
				i += 2
				continue
			}
			length := int(data[i+2])<<8 | int(data[i+3])
			if marker >= 0xC0 && marker <= 0xC3 {
				h := int(data[i+5])<<8 | int(data[i+6])
				w := int(data[i+7])<<8 | int(data[i+8])
				return w, h
			}
			if length <= 0 {
				break
			}
			i += 2 + length
		}
	}
	_ = mime.TypeByExtension(".png")
	return 1, 1
}
