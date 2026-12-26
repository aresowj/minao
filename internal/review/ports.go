package review

import (
	"context"
	"errors"
	"fmt"
)

// InputSource gathers untrusted review material for a request. Implementations
// must be read-only by default and report anything they could not collect in
// ReviewContext.Limitations.
type InputSource interface {
	Collect(ctx context.Context, request ReviewRequest) (ReviewContext, error)
}

// Backend is a review model adapter. ID and Capabilities are cheap, local
// metadata calls. Doctor validates local configuration without changing state.
// Execute runs one attempt and must honor ctx cancellation.
type Backend interface {
	ID() string
	Capabilities() Capabilities
	Doctor(ctx context.Context, model Model) error
	Execute(ctx context.Context, request ExecutionRequest, observer Observer) (ExecutionResult, error)
}

// Publisher submits a completed or failed review result. Publishing is an
// explicit side effect and must never be implied by collection or execution.
type Publisher interface {
	Publish(ctx context.Context, request ReviewRequest, result ReviewResult) error
}

// ReviewerRequester is the application-layer entry point that collects input,
// selects and runs backends, aggregates attempts, and returns a ReviewResult.
type ReviewerRequester interface {
	RequestReview(ctx context.Context, request ReviewRequest, observer Observer) (ReviewResult, error)
}

// Progress is a sanitized progress event. It must not contain raw prompts,
// credentials, image bytes, or model traces.
type Progress struct {
	Stage   string `json:"stage"`
	Message string `json:"message,omitempty"`
	Attempt int    `json:"attempt,omitempty"`
	Backend string `json:"backend,omitempty"`
	Model   string `json:"model,omitempty"`
}

// Observer receives progress events. Implementations should return quickly and
// must not panic on zero-value or repeated events.
type Observer interface {
	Observe(Progress)
}

// ObserverFunc adapts a function to Observer.
type ObserverFunc func(Progress)

// Observe calls f when non-nil.
func (f ObserverFunc) Observe(progress Progress) {
	if f != nil {
		f(progress)
	}
}

// NopObserver discards progress events.
var NopObserver Observer = ObserverFunc(nil)

// NotifyObserver sends progress to observer if it is non-nil.
func NotifyObserver(observer Observer, progress Progress) {
	if observer != nil {
		observer.Observe(progress)
	}
}

// ErrorClass is the stable class of a review error.
type ErrorClass string

const (
	ClassInvalidRequest ErrorClass = "invalid_request"
	ClassUnsupported    ErrorClass = "unsupported"
	ClassUnavailable    ErrorClass = "unavailable"
	ClassTimeout        ErrorClass = "timeout"
	ClassCanceled       ErrorClass = "canceled"
	ClassIncomplete     ErrorClass = "incomplete"
	ClassPublish        ErrorClass = "publish"
	ClassInternal       ErrorClass = "internal"
)

// Sentinel errors for use with errors.Is.
var (
	ErrInvalidRequest = errors.New("review: invalid request")
	ErrUnsupported    = errors.New("review: unsupported")
	ErrUnavailable    = errors.New("review: unavailable")
	ErrTimeout        = errors.New("review: timeout")
	ErrCanceled       = errors.New("review: canceled")
	ErrIncomplete     = errors.New("review: incomplete review")
	ErrPublish        = errors.New("review: publish failed")
	ErrInternal       = errors.New("review: internal error")
)

// Error carries a stable class and operation while preserving an underlying
// cause for errors.Is and errors.As.
type Error struct {
	Class ErrorClass `json:"class"`
	Op    string     `json:"op,omitempty"`
	Err   error      `json:"-"`
}

// Error implements the error interface without requiring Err to be non-nil.
func (e *Error) Error() string {
	if e == nil {
		return "<nil>"
	}
	switch {
	case e.Op != "" && e.Err != nil:
		return fmt.Sprintf("review: %s: %s: %v", e.Op, e.Class, e.Err)
	case e.Op != "":
		return fmt.Sprintf("review: %s: %s", e.Op, e.Class)
	case e.Err != nil:
		return fmt.Sprintf("review: %s: %v", e.Class, e.Err)
	default:
		return fmt.Sprintf("review: %s", e.Class)
	}
}

// Unwrap exposes the underlying cause.
func (e *Error) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// Is matches the sentinel error for the error's class.
func (e *Error) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == sentinelFor(e.Class)
}

// WrapError wraps err with a class and operation. A nil err returns nil.
func WrapError(class ErrorClass, op string, err error) error {
	if err == nil {
		return nil
	}
	if class == "" {
		class = ClassInternal
	}
	return &Error{Class: class, Op: op, Err: err}
}

// ErrorClassOf returns the typed class of err, classifying context
// cancellation and deadlines even when they were not wrapped.
func ErrorClassOf(err error) ErrorClass {
	if err == nil {
		return ""
	}
	var typed *Error
	if errors.As(err, &typed) && typed.Class != "" {
		return typed.Class
	}
	switch {
	case errors.Is(err, context.Canceled):
		return ClassCanceled
	case errors.Is(err, context.DeadlineExceeded):
		return ClassTimeout
	case errors.Is(err, ErrInvalidRequest):
		return ClassInvalidRequest
	case errors.Is(err, ErrUnsupported):
		return ClassUnsupported
	case errors.Is(err, ErrUnavailable):
		return ClassUnavailable
	case errors.Is(err, ErrTimeout):
		return ClassTimeout
	case errors.Is(err, ErrCanceled):
		return ClassCanceled
	case errors.Is(err, ErrIncomplete):
		return ClassIncomplete
	case errors.Is(err, ErrPublish):
		return ClassPublish
	default:
		return ClassInternal
	}
}

func sentinelFor(class ErrorClass) error {
	switch class {
	case ClassInvalidRequest:
		return ErrInvalidRequest
	case ClassUnsupported:
		return ErrUnsupported
	case ClassUnavailable:
		return ErrUnavailable
	case ClassTimeout:
		return ErrTimeout
	case ClassCanceled:
		return ErrCanceled
	case ClassIncomplete:
		return ErrIncomplete
	case ClassPublish:
		return ErrPublish
	default:
		return ErrInternal
	}
}
