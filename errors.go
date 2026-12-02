package main

import (
	"errors"
	"fmt"
)

// Failure kinds cross the upstream boundary as typed errors so the HTTP layer
// can map them to OpenAI-shaped status codes without string matching.
const (
	failSession  = "session_missing"
	failRate     = "rate_limited"
	failBlocked  = "content_blocked"
	failQuota    = "quota_exhausted"
	failUpstream = "upstream_error"
	failTimeout  = "upstream_timeout"
)

// UpstreamError keeps the machine-readable kind next to the human message that
// the console and the API client both read.
type UpstreamError struct {
	Kind string
	Code string
	Msg  string
}

func (e *UpstreamError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("%s（%s）", e.Msg, e.Code)
	}
	return e.Msg
}

func upstreamErr(kind, code, msg string) *UpstreamError {
	return &UpstreamError{Kind: kind, Code: code, Msg: msg}
}

// kindOf reports the typed kind of an error, defaulting to a generic upstream
// failure so every path returns a stable code.
func kindOf(err error) string {
	var ue *UpstreamError
	if errors.As(err, &ue) {
		return ue.Kind
	}
	return failUpstream
}

// statusFor maps a failure kind to the HTTP status the OpenAI client should see.
func statusFor(kind string) int {
	switch kind {
	case failSession:
		return 401
	case failRate, failQuota:
		return 429
	case failBlocked:
		return 400
	case failTimeout:
		return 504
	default:
		return 502
	}
}
