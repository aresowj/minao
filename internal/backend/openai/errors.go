// Package openai implements the opt-in, read-only HTTP backend for
// OpenAI-compatible chat completions endpoints. It talks directly over
// net/http and never starts shells, installs tools, or reads repositories
// implicitly.
package openai

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/aresowj/freshayes/internal/review"
)

// ErrorKind classifies backend failures for callers and diagnostics. Each
// kind is stable and can be matched with errors.Is against the sentinel vars
// below.
type ErrorKind string

const (
	KindAuthentication      ErrorKind = "authentication"
	KindForbidden           ErrorKind = "forbidden"
	KindQuota               ErrorKind = "quota"
	KindRateLimit           ErrorKind = "rate_limit"
	KindTimeout             ErrorKind = "timeout"
	KindCanceled            ErrorKind = "canceled"
	KindTransport           ErrorKind = "transport"
	KindUnsafeRedirect      ErrorKind = "unsafe_redirect"
	KindHTTPStatus          ErrorKind = "http_status"
	KindResponse            ErrorKind = "response"
	KindTruncated           ErrorKind = "truncated"
	KindResponseTooLarge    ErrorKind = "response_too_large"
	KindContentFiltered     ErrorKind = "content_filtered"
	KindUnsupportedResponse ErrorKind = "unsupported_response"
	KindUnsupportedMedia    ErrorKind = "unsupported_media"
	KindInputTooLarge       ErrorKind = "input_too_large"
	KindBadRequest          ErrorKind = "bad_request"
	KindMissingCredential   ErrorKind = "missing_credential"
)

// Sentinel errors for errors.Is checks. They are matched by an *Error's Kind
// and preserve the review error class through the wrapping chain.
var (
	ErrAuthentication      = errors.New("openai: authentication failed")
	ErrForbidden           = errors.New("openai: permission denied")
	ErrQuota               = errors.New("openai: quota exhausted")
	ErrRateLimit           = errors.New("openai: rate limited")
	ErrTimeout             = errors.New("openai: request timed out")
	ErrCanceled            = errors.New("openai: request canceled")
	ErrTransport           = errors.New("openai: transport error")
	ErrUnsafeRedirect      = errors.New("openai: redirect blocked")
	ErrHTTPStatus          = errors.New("openai: unexpected HTTP status")
	ErrResponse            = errors.New("openai: invalid response")
	ErrTruncated           = errors.New("openai: completion truncated")
	ErrResponseTooLarge    = errors.New("openai: response too large")
	ErrContentFiltered     = errors.New("openai: response filtered")
	ErrUnsupportedResponse = errors.New("openai: unsupported response")
	ErrUnsupportedMedia    = errors.New("openai: unsupported media type")
	ErrInputTooLarge       = errors.New("openai: input too large")
	ErrBadRequest          = errors.New("openai: request rejected")
	ErrMissingCredential   = errors.New("openai: missing credential")
)

// Error is a typed backend failure. Message, Code, and ErrorType are
// sanitized and bounded so credentials and untrusted response text never leak
// through errors or logs.
type Error struct {
	Kind              ErrorKind     `json:"kind"`
	Op                string        `json:"op,omitempty"`
	StatusCode        int           `json:"status_code,omitempty"`
	Code              string        `json:"code,omitempty"`
	ErrorType         string        `json:"error_type,omitempty"`
	RetryAfter        time.Duration `json:"-"`
	RetryAfterSeconds int           `json:"retry_after_seconds,omitempty"`
	Message           string        `json:"message,omitempty"`
	Err               error         `json:"-"`
}

// Error implements error without including request payloads or credentials.
func (e *Error) Error() string {
	if e == nil {
		return "<nil>"
	}
	var b strings.Builder
	b.WriteString("openai")
	if e.Op != "" {
		b.WriteString(": ")
		b.WriteString(e.Op)
	}
	b.WriteString(": ")
	b.WriteString(string(e.Kind))
	if e.StatusCode != 0 {
		b.WriteString(" (status ")
		b.WriteString(strconv.Itoa(e.StatusCode))
		b.WriteString(")")
	}
	if e.Code != "" {
		b.WriteString(" [")
		b.WriteString(e.Code)
		b.WriteString("]")
	}
	if e.RetryAfter > 0 {
		b.WriteString(" (retry after ")
		b.WriteString(e.RetryAfter.Round(time.Second).String())
		b.WriteString(")")
	}
	if e.Message != "" {
		b.WriteString(": ")
		b.WriteString(e.Message)
	}
	if e.Err != nil {
		b.WriteString(": ")
		b.WriteString(e.Err.Error())
	}
	return b.String()
}

// Unwrap exposes the underlying cause for errors.Is and errors.As.
func (e *Error) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// Is matches the sentinel for the error's kind.
func (e *Error) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == sentinelForKind(e.Kind)
}

func sentinelForKind(kind ErrorKind) error {
	switch kind {
	case KindAuthentication:
		return ErrAuthentication
	case KindForbidden:
		return ErrForbidden
	case KindQuota:
		return ErrQuota
	case KindRateLimit:
		return ErrRateLimit
	case KindTimeout:
		return ErrTimeout
	case KindCanceled:
		return ErrCanceled
	case KindTransport:
		return ErrTransport
	case KindUnsafeRedirect:
		return ErrUnsafeRedirect
	case KindHTTPStatus:
		return ErrHTTPStatus
	case KindResponse:
		return ErrResponse
	case KindTruncated:
		return ErrTruncated
	case KindResponseTooLarge:
		return ErrResponseTooLarge
	case KindContentFiltered:
		return ErrContentFiltered
	case KindUnsupportedResponse:
		return ErrUnsupportedResponse
	case KindUnsupportedMedia:
		return ErrUnsupportedMedia
	case KindInputTooLarge:
		return ErrInputTooLarge
	case KindBadRequest:
		return ErrBadRequest
	case KindMissingCredential:
		return ErrMissingCredential
	default:
		return nil
	}
}

func classForKind(kind ErrorKind) review.ErrorClass {
	switch kind {
	case KindTimeout:
		return review.ClassTimeout
	case KindCanceled:
		return review.ClassCanceled
	case KindResponse, KindTruncated, KindResponseTooLarge, KindContentFiltered:
		return review.ClassIncomplete
	case KindUnsupportedResponse, KindUnsupportedMedia:
		return review.ClassUnsupported
	case KindInputTooLarge, KindBadRequest:
		return review.ClassInvalidRequest
	default:
		return review.ClassUnavailable
	}
}

func newError(op string, kind ErrorKind, status int, code, errorType, message string, retryAfter time.Duration, cause error) error {
	e := &Error{
		Kind:       kind,
		Op:         op,
		StatusCode: status,
		Code:       sanitizeToken(code, 64),
		ErrorType:  sanitizeToken(errorType, 64),
		Message:    message,
		RetryAfter: retryAfter,
		Err:        cause,
	}
	if retryAfter > 0 {
		secs := int(retryAfter / time.Second)
		if retryAfter%time.Second != 0 {
			secs++
		}
		if secs > 0 {
			e.RetryAfterSeconds = secs
		}
	}
	return review.WrapError(classForKind(kind), op, e)
}

// sanitizeMessage turns an untrusted upstream message into a bounded,
// single-line diagnostic with the credential removed.
func sanitizeMessage(value, secret string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	value = redactSecret(value, secret)
	value = strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\r' || r == '\t':
			return ' '
		case unicode.IsControl(r):
			return -1
		default:
			return r
		}
	}, value)
	value = strings.Join(strings.Fields(value), " ")
	return truncateRunes(value, 256)
}

func redactSecret(value, secret string) string {
	if secret == "" {
		return value
	}
	return strings.ReplaceAll(value, secret, "[REDACTED]")
}

func sanitizeToken(value string, maxRunes int) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	value = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return -1
		}
		return r
	}, value)
	return truncateRunes(value, maxRunes)
}

func truncateRunes(value string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	count := 0
	for i := range value {
		if count == maxRunes {
			return value[:i]
		}
		count++
	}
	return value
}

func parseRetryAfter(header http.Header, now time.Time) time.Duration {
	raw := strings.TrimSpace(header.Get("Retry-After"))
	if raw == "" {
		return 0
	}
	if seconds, err := strconv.ParseInt(raw, 10, 64); err == nil {
		if seconds > 0 {
			return time.Duration(seconds) * time.Second
		}
		return 0
	}
	if when, err := http.ParseTime(raw); err == nil {
		delay := when.Sub(now)
		if delay > 0 {
			return delay
		}
	}
	return 0
}

func fallbackStatusMessage(status int) string {
	if text := http.StatusText(status); text != "" {
		return text
	}
	return fmt.Sprintf("HTTP status %d", status)
}
