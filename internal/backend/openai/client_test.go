package openai

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aresowj/freshayes/internal/review"
)

func mustNewBackend(t *testing.T, cfg Config) *Backend {
	t.Helper()
	backend, err := New(cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	return backend
}

func simpleRequest() review.ExecutionRequest {
	return review.ExecutionRequest{
		RequestID:    "review-1",
		Model:        review.Model{Provider: "local", ID: "review-model"},
		Instructions: "Trusted instructions for the reviewer.",
		Context: review.ReviewContext{
			Text: []review.LabeledText{{Label: "main.go", Text: "package main"}},
		},
	}
}

func TestNewValidatesTrustedConfig(t *testing.T) {
	valid := Config{BaseURL: "https://api.example.com/v1", Model: "local/review-model"}
	if _, err := New(valid); err != nil {
		t.Fatalf("valid remote HTTPS config rejected: %v", err)
	}
	for _, base := range []string{
		"https://api.example.com",
		"https://api.example.com:8443/v1/",
		"http://localhost:11434/v1",
		"http://127.0.0.1:8080/v1",
		"http://127.0.0.2/v1",
		"http://[::1]:11434/v1",
	} {
		cfg := Config{BaseURL: base, Model: "local/review-model"}
		if _, err := New(cfg); err != nil {
			t.Errorf("valid base URL %q rejected: %v", base, err)
		}
	}

	tests := []struct {
		name string
		cfg  Config
	}{
		{name: "missing base URL", cfg: Config{Model: "m"}},
		{name: "surrounding space", cfg: Config{BaseURL: " https://api.example.com/v1", Model: "m"}},
		{name: "plain http remote", cfg: Config{BaseURL: "http://api.example.com/v1", Model: "m"}},
		{name: "loopback lookalike", cfg: Config{BaseURL: "http://localhost.example.com/v1", Model: "m"}},
		{name: "unsupported scheme", cfg: Config{BaseURL: "ftp://api.example.com/v1", Model: "m"}},
		{name: "userinfo", cfg: Config{BaseURL: "https://user:pass@api.example.com/v1", Model: "m"}},
		{name: "query", cfg: Config{BaseURL: "https://api.example.com/v1?x=1", Model: "m"}},
		{name: "fragment", cfg: Config{BaseURL: "https://api.example.com/v1#frag", Model: "m"}},
		{name: "dot segment", cfg: Config{BaseURL: "https://api.example.com/v1/../v2", Model: "m"}},
		{name: "bad port", cfg: Config{BaseURL: "https://api.example.com:99999/v1", Model: "m"}},
		{name: "trailing colon", cfg: Config{BaseURL: "https://api.example.com:/v1", Model: "m"}},
		{name: "missing model", cfg: Config{BaseURL: "https://api.example.com/v1"}},
		{name: "model whitespace", cfg: Config{BaseURL: "https://api.example.com/v1", Model: " m "}},
		{name: "model control", cfg: Config{BaseURL: "https://api.example.com/v1", Model: "m\n"}},
		{name: "invalid env name", cfg: Config{BaseURL: "https://api.example.com/v1", Model: "m", APIKeyEnv: "BAD-NAME"}},
		{name: "negative input limit", cfg: Config{BaseURL: "https://api.example.com/v1", Model: "m", MaxInputBytes: -1}},
		{name: "negative response limit", cfg: Config{BaseURL: "https://api.example.com/v1", Model: "m", MaxResponseBytes: -1}},
		{name: "negative timeout", cfg: Config{BaseURL: "https://api.example.com/v1", Model: "m", MaxTimeoutSeconds: -1}},
		{name: "negative image limit", cfg: Config{BaseURL: "https://api.example.com/v1", Model: "m", MaxImageBytes: -1}},
		{name: "negative attachment count", cfg: Config{BaseURL: "https://api.example.com/v1", Model: "m", MaxAttachments: -1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := New(tt.cfg)
			if err == nil {
				t.Fatal("New() succeeded, want error")
			}
			if got := review.ErrorClassOf(err); got != review.ClassInvalidRequest {
				t.Errorf("class = %q, want invalid_request", got)
			}
			if strings.Contains(err.Error(), "user:pass") {
				t.Errorf("error leaked URL credentials: %v", err)
			}
		})
	}
}

func TestCapabilitiesAndDefaults(t *testing.T) {
	backend := mustNewBackend(t, Config{BaseURL: "https://api.example.com/v1", Model: "local/review-model"})
	if backend.ID() != DefaultID {
		t.Errorf("ID() = %q, want %q", backend.ID(), DefaultID)
	}
	caps := backend.Capabilities()
	if !caps.ReadOnly || !caps.NetworkAccess {
		t.Errorf("unexpected capabilities: %+v", caps)
	}
	if caps.MaxInputBytes != DefaultMaxInputBytes ||
		caps.MaxTimeoutSeconds != DefaultMaxTimeoutSeconds ||
		len(caps.SupportedMediaTypes) != 3 {
		t.Errorf("unexpected capability limits: %+v", caps)
	}
	if err := caps.Validate(); err != nil {
		t.Errorf("capabilities invalid: %v", err)
	}
	if backend.timeoutFor(0) != 120*time.Second || backend.timeoutFor(10) != 10*time.Second || backend.timeoutFor(999) != 120*time.Second {
		t.Errorf("timeout clamping is wrong: %v %v %v", backend.timeoutFor(0), backend.timeoutFor(10), backend.timeoutFor(999))
	}

	custom := mustNewBackend(t, Config{
		ID:                "local-http",
		BaseURL:           "https://api.example.com/v1",
		Model:             "local/review-model",
		MaxInputBytes:     1234,
		MaxResponseBytes:  4321,
		MaxTimeoutSeconds: 30,
		MaxImageBytes:     999,
		MaxAttachments:    2,
	})
	if custom.ID() != "local-http" {
		t.Errorf("custom ID() = %q", custom.ID())
	}
	if custom.timeoutFor(300) != 30*time.Second {
		t.Errorf("custom timeout clamp = %v", custom.timeoutFor(300))
	}
	caps = custom.Capabilities()
	if caps.MaxInputBytes != 1234 || caps.MaxTimeoutSeconds != 30 {
		t.Errorf("custom capabilities = %+v", caps)
	}
}

func TestNewDoesNotMutateProvidedHTTPClient(t *testing.T) {
	original := &http.Client{Timeout: 5 * time.Second}
	backend := mustNewBackend(t, Config{
		BaseURL:    "https://api.example.com/v1",
		Model:      "local/review-model",
		HTTPClient: original,
	})
	if original.Timeout != 5*time.Second || original.CheckRedirect != nil {
		t.Errorf("original http.Client was mutated: %+v", original)
	}
	if backend.client == original {
		t.Error("backend reused the caller's client pointer")
	}
	if backend.client.Timeout != 0 || backend.client.CheckRedirect == nil {
		t.Errorf("backend client not safely copied: %+v", backend.client)
	}
}

func TestDoctorIsLocalOnly(t *testing.T) {
	var hits int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	t.Setenv("FRESHAYES_TEST_OPENAI_KEY", "test-secret-key")
	backend := mustNewBackend(t, Config{
		BaseURL:   server.URL + "/v1",
		Model:     "local/review-model",
		APIKeyEnv: "FRESHAYES_TEST_OPENAI_KEY",
	})
	if err := backend.Doctor(context.Background(), review.Model{}); err != nil {
		t.Fatalf("Doctor() error = %v", err)
	}
	if err := backend.Doctor(context.Background(), review.Model{Provider: "local", ID: "review-model"}); err != nil {
		t.Fatalf("Doctor() provider-qualified model error = %v", err)
	}
	if err := backend.Doctor(context.Background(), review.Model{ID: "other-model"}); err == nil {
		t.Fatal("Doctor() accepted a different model")
	} else if review.ErrorClassOf(err) != review.ClassInvalidRequest {
		t.Errorf("mismatch class = %q", review.ErrorClassOf(err))
	}
	if got := atomic.LoadInt32(&hits); got != 0 {
		t.Fatalf("Doctor() made %d network requests, want 0", got)
	}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := backend.Doctor(canceled, review.Model{}); !errors.Is(err, ErrCanceled) || review.ErrorClassOf(err) != review.ClassCanceled {
		t.Errorf("canceled Doctor() error = %v (class %q)", err, review.ErrorClassOf(err))
	}
	expired, cancelExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelExpired()
	if err := backend.Doctor(expired, review.Model{}); !errors.Is(err, ErrTimeout) || review.ErrorClassOf(err) != review.ClassTimeout {
		t.Errorf("expired Doctor() error = %v (class %q)", err, review.ErrorClassOf(err))
	}

	missing := mustNewBackend(t, Config{
		BaseURL:   server.URL + "/v1",
		Model:     "local/review-model",
		APIKeyEnv: "FRESHAYES_MISSING_TEST_KEY",
	})
	t.Setenv("FRESHAYES_MISSING_TEST_KEY", "")
	if err := missing.Doctor(context.Background(), review.Model{}); !errors.Is(err, ErrMissingCredential) {
		t.Errorf("missing credential Doctor() error = %v", err)
	} else if review.ErrorClassOf(err) != review.ClassUnavailable {
		t.Errorf("missing credential class = %q", review.ErrorClassOf(err))
	}
}

func TestExecuteHappyPathPayloadAndObserver(t *testing.T) {
	dir := t.TempDir()
	imagePath := filepath.Join(dir, "shot.png")
	imageBytes := []byte{0x89, 'P', 'N', 'G', 0x01, 0x02, 0x03}
	if err := os.WriteFile(imagePath, imageBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	secret := "test-secret-key-123"
	t.Setenv("FRESHAYES_TEST_OPENAI_KEY", secret)

	var captured []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", r.Method)
		}
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("path = %s, want /v1/chat/completions", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer "+secret {
			t.Errorf("Authorization = %q", got)
		}
		if got := r.Header.Get("Content-Type"); got != "application/json" {
			t.Errorf("Content-Type = %q", got)
		}
		if got := r.Header.Get("Accept"); got != "application/json" {
			t.Errorf("Accept = %q", got)
		}
		if got := r.Header.Get("User-Agent"); got == "" {
			t.Error("User-Agent is empty")
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request: %v", err)
		}
		captured = body
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"index":0,"message":{"role":"assistant","content":"## Review\nLooks good."},"finish_reason":"stop"}]}`)
	}))
	defer server.Close()

	request := simpleRequest()
	request.Instructions = "Review the patch for races."
	request.Context = review.ReviewContext{
		Text: []review.LabeledText{{Label: "main.go", Text: "func main() {}"}},
		Git:  &review.GitScope{BaseSHA: strings.Repeat("a", 40), HeadSHA: strings.Repeat("b", 40)},
		Attachments: []review.Attachment{
			{Name: "shot.png", MediaType: "image/png", Path: imagePath},
		},
	}
	var events []review.Progress
	observer := review.ObserverFunc(func(progress review.Progress) {
		events = append(events, progress)
	})

	backend := mustNewBackend(t, Config{
		ID:        "local-http",
		BaseURL:   server.URL + "/v1/",
		Model:     "local/review-model",
		APIKeyEnv: "FRESHAYES_TEST_OPENAI_KEY",
	})
	result, err := backend.Execute(context.Background(), request, observer)
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if result.Status != review.StatusCompleted || result.Verdict != review.VerdictComment || result.Markdown != "## Review\nLooks good." {
		t.Errorf("unexpected result: %+v", result)
	}
	if len(result.Findings) != 0 || len(result.Limitations) != 0 {
		t.Errorf("unexpected findings/limitations: %+v", result)
	}
	if len(captured) == 0 {
		t.Fatal("server did not receive a request body")
	}
	var body map[string]any
	if err := json.Unmarshal(captured, &body); err != nil {
		t.Fatalf("request body is not JSON: %v", err)
	}
	if _, ok := body["tools"]; ok {
		t.Error("request body contains tools")
	}
	if got := body["model"]; got != "local/review-model" {
		t.Errorf("model = %v", got)
	}
	raw := string(captured)
	for _, want := range []string{"main.go", "func main() {}", "BEGIN GIT CONTEXT", "data:image/png;base64,"} {
		if !strings.Contains(raw, want) {
			t.Errorf("request body missing %q", want)
		}
	}
	if len(events) < 2 {
		t.Fatalf("observer got %d events, want at least 2", len(events))
	}
	for _, event := range events {
		combined := event.Stage + event.Message + event.Backend + event.Model
		for _, forbidden := range []string{secret, request.Instructions, "func main()", "data:image"} {
			if strings.Contains(combined, forbidden) {
				t.Errorf("observer event leaked %q: %+v", forbidden, event)
			}
		}
	}
}

func TestExecuteWithoutAPIKeySendsNoAuthorization(t *testing.T) {
	var sawAuthorization atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			sawAuthorization.Store(true)
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer server.Close()

	backend := mustNewBackend(t, Config{BaseURL: server.URL + "/v1", Model: "local/review-model"})
	if _, err := backend.Execute(context.Background(), simpleRequest(), nil); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if sawAuthorization.Load() {
		t.Fatal("Authorization header was sent without an APIKeyEnv")
	}
}

func TestHTTPStatusClassificationAndRedaction(t *testing.T) {
	secret := "sk-test-secret-key"
	t.Setenv("FRESHAYES_TEST_OPENAI_KEY", secret)

	tests := []struct {
		name      string
		status    int
		body      string
		headers   map[string]string
		wantErr   error
		wantClass review.ErrorClass
		wantKind  ErrorKind
		wantRetry time.Duration
	}{
		{
			name:      "401 authentication",
			status:    http.StatusUnauthorized,
			body:      `{"error":{"message":"bad key ` + secret + `","type":"invalid_request_error","code":"invalid_api_key"}}`,
			wantErr:   ErrAuthentication,
			wantClass: review.ClassUnavailable,
			wantKind:  KindAuthentication,
		},
		{
			name:      "403 forbidden",
			status:    http.StatusForbidden,
			body:      `{"error":{"message":"denied","type":"permission_error","code":"forbidden"}}`,
			wantErr:   ErrForbidden,
			wantClass: review.ClassUnavailable,
			wantKind:  KindForbidden,
		},
		{
			name:      "403 quota",
			status:    http.StatusForbidden,
			body:      `{"error":{"message":"no credit","type":"insufficient_quota","code":"insufficient_quota"}}`,
			wantErr:   ErrQuota,
			wantClass: review.ClassUnavailable,
			wantKind:  KindQuota,
		},
		{
			name:      "402 quota",
			status:    http.StatusPaymentRequired,
			body:      `{"error":{"message":"payment required"}}`,
			wantErr:   ErrQuota,
			wantClass: review.ClassUnavailable,
			wantKind:  KindQuota,
		},
		{
			name:      "429 rate limit",
			status:    http.StatusTooManyRequests,
			body:      `{"error":{"message":"slow down","type":"rate_limit_error","code":"rate_limit_exceeded"}}`,
			headers:   map[string]string{"Retry-After": "3"},
			wantErr:   ErrRateLimit,
			wantClass: review.ClassUnavailable,
			wantKind:  KindRateLimit,
			wantRetry: 3 * time.Second,
		},
		{
			name:      "429 quota",
			status:    http.StatusTooManyRequests,
			body:      `{"error":{"message":"quota exhausted","type":"insufficient_quota","code":"insufficient_quota"}}`,
			headers:   map[string]string{"Retry-After": "7"},
			wantErr:   ErrQuota,
			wantClass: review.ClassUnavailable,
			wantKind:  KindQuota,
			wantRetry: 7 * time.Second,
		},
		{
			name:      "408 timeout",
			status:    http.StatusRequestTimeout,
			body:      `{"error":{"message":"request timeout"}}`,
			wantErr:   ErrTimeout,
			wantClass: review.ClassTimeout,
			wantKind:  KindTimeout,
		},
		{
			name:      "504 timeout",
			status:    http.StatusGatewayTimeout,
			body:      `upstream timeout`,
			wantErr:   ErrTimeout,
			wantClass: review.ClassTimeout,
			wantKind:  KindTimeout,
		},
		{
			name:      "400 bad request",
			status:    http.StatusBadRequest,
			body:      `{"error":{"message":"invalid model","type":"invalid_request_error","code":"model_not_found"}}`,
			wantErr:   ErrBadRequest,
			wantClass: review.ClassInvalidRequest,
			wantKind:  KindBadRequest,
		},
		{
			name:      "413 too large",
			status:    http.StatusRequestEntityTooLarge,
			body:      `{"error":{"message":"too large"}}`,
			wantErr:   ErrInputTooLarge,
			wantClass: review.ClassInvalidRequest,
			wantKind:  KindInputTooLarge,
		},
		{
			name:      "415 unsupported media",
			status:    http.StatusUnsupportedMediaType,
			body:      `{"error":{"message":"unsupported"}}`,
			wantErr:   ErrUnsupportedMedia,
			wantClass: review.ClassUnsupported,
			wantKind:  KindUnsupportedMedia,
		},
		{
			name:      "500 server error",
			status:    http.StatusInternalServerError,
			body:      `{"error":{"message":"internal ` + secret + `","type":"server_error","code":"internal_error"}}`,
			wantErr:   ErrHTTPStatus,
			wantClass: review.ClassUnavailable,
			wantKind:  KindHTTPStatus,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				for key, value := range tt.headers {
					w.Header().Set(key, value)
				}
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			}))
			defer server.Close()

			backend := mustNewBackend(t, Config{
				BaseURL:   server.URL + "/v1",
				Model:     "local/review-model",
				APIKeyEnv: "FRESHAYES_TEST_OPENAI_KEY",
			})
			result, err := backend.Execute(context.Background(), simpleRequest(), nil)
			if err == nil {
				t.Fatal("Execute() succeeded, want error")
			}
			if result.Status != "" {
				t.Errorf("non-zero result on error: %+v", result)
			}
			if !errors.Is(err, tt.wantErr) {
				t.Errorf("errors.Is(%v, %v) = false", err, tt.wantErr)
			}
			if got := review.ErrorClassOf(err); got != tt.wantClass {
				t.Errorf("class = %q, want %q", got, tt.wantClass)
			}
			var apiErr *Error
			if !errors.As(err, &apiErr) {
				t.Fatalf("error is not *openai.Error: %v", err)
			}
			if apiErr.Kind != tt.wantKind {
				t.Errorf("kind = %q, want %q", apiErr.Kind, tt.wantKind)
			}
			if apiErr.StatusCode != tt.status {
				t.Errorf("status = %d, want %d", apiErr.StatusCode, tt.status)
			}
			if apiErr.RetryAfter != tt.wantRetry {
				t.Errorf("retry after = %v, want %v", apiErr.RetryAfter, tt.wantRetry)
			}
			if strings.Contains(err.Error(), secret) {
				t.Errorf("error leaked secret: %v", err)
			}
			if strings.Contains(err.Error(), "Trusted instructions") || strings.Contains(err.Error(), "package main") {
				t.Errorf("error leaked request content: %v", err)
			}
		})
	}
}

func TestExecuteResponseFailures(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		body    string
		wantErr error
		class   review.ErrorClass
	}{
		{
			name:    "invalid JSON",
			status:  http.StatusOK,
			body:    `{"choices":`,
			wantErr: ErrResponse,
			class:   review.ClassIncomplete,
		},
		{
			name:    "empty choices",
			status:  http.StatusOK,
			body:    `{"choices":[]}`,
			wantErr: ErrResponse,
			class:   review.ClassIncomplete,
		},
		{
			name:    "truncated completion",
			status:  http.StatusOK,
			body:    `{"choices":[{"message":{"role":"assistant","content":"partial"},"finish_reason":"length"}]}`,
			wantErr: ErrTruncated,
			class:   review.ClassIncomplete,
		},
		{
			name:    "tool call response",
			status:  http.StatusOK,
			body:    `{"choices":[{"message":{"role":"assistant","content":"x","tool_calls":[{"id":"1"}]},"finish_reason":"stop"}]}`,
			wantErr: ErrUnsupportedResponse,
			class:   review.ClassUnsupported,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			}))
			defer server.Close()
			backend := mustNewBackend(t, Config{BaseURL: server.URL + "/v1", Model: "local/review-model"})
			_, err := backend.Execute(context.Background(), simpleRequest(), nil)
			if !errors.Is(err, tt.wantErr) {
				t.Errorf("errors.Is(%v, %v) = false", err, tt.wantErr)
			}
			if got := review.ErrorClassOf(err); got != tt.class {
				t.Errorf("class = %q, want %q", got, tt.class)
			}
		})
	}
}

func TestExecuteBoundsResponseBody(t *testing.T) {
	large := `{"choices":[{"message":{"role":"assistant","content":"` + strings.Repeat("x", 200) + `"},"finish_reason":"stop"}]}`
	for _, chunked := range []bool{false, true} {
		name := "content-length"
		if chunked {
			name = "chunked"
		}
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if chunked {
					if flusher, ok := w.(http.Flusher); ok {
						w.WriteHeader(http.StatusOK)
						_, _ = io.WriteString(w, large[:10])
						flusher.Flush()
						_, _ = io.WriteString(w, large[10:])
						return
					}
				}
				_, _ = io.WriteString(w, large)
			}))
			defer server.Close()
			backend := mustNewBackend(t, Config{
				BaseURL:          server.URL + "/v1",
				Model:            "local/review-model",
				MaxResponseBytes: 64,
			})
			_, err := backend.Execute(context.Background(), simpleRequest(), nil)
			if !errors.Is(err, ErrResponseTooLarge) {
				t.Errorf("errors.Is(%v, %v) = false", err, ErrResponseTooLarge)
			}
			if got := review.ErrorClassOf(err); got != review.ClassIncomplete {
				t.Errorf("class = %q, want incomplete", got)
			}
		})
	}
}

func TestExecuteCancellationAndTimeout(t *testing.T) {
	t.Run("parent cancellation", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(started)
			select {
			case <-r.Context().Done():
			case <-release:
			}
		}))
		defer server.Close()
		defer close(release)
		backend := mustNewBackend(t, Config{BaseURL: server.URL + "/v1", Model: "local/review-model"})
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			<-started
			cancel()
		}()
		start := time.Now()
		_, err := backend.Execute(ctx, simpleRequest(), nil)
		if time.Since(start) > 3*time.Second {
			t.Error("Execute did not return promptly after cancellation")
		}
		if !errors.Is(err, ErrCanceled) || !errors.Is(err, context.Canceled) {
			t.Errorf("error = %v, want canceled", err)
		}
		if got := review.ErrorClassOf(err); got != review.ClassCanceled {
			t.Errorf("class = %q, want canceled", got)
		}
	})

	t.Run("deadline timeout", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(started)
			select {
			case <-r.Context().Done():
			case <-release:
			}
		}))
		defer server.Close()
		defer close(release)
		backend := mustNewBackend(t, Config{BaseURL: server.URL + "/v1", Model: "local/review-model"})
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		_, err := backend.Execute(ctx, simpleRequest(), nil)
		if !errors.Is(err, ErrTimeout) || !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("error = %v, want timeout", err)
		}
		if got := review.ErrorClassOf(err); got != review.ClassTimeout {
			t.Errorf("class = %q, want timeout", got)
		}
	})

	t.Run("pre-canceled", func(t *testing.T) {
		var hits int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			atomic.AddInt32(&hits, 1)
		}))
		defer server.Close()
		backend := mustNewBackend(t, Config{BaseURL: server.URL + "/v1", Model: "local/review-model"})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := backend.Execute(ctx, simpleRequest(), nil)
		if !errors.Is(err, ErrCanceled) || review.ErrorClassOf(err) != review.ClassCanceled {
			t.Errorf("error = %v", err)
		}
		if atomic.LoadInt32(&hits) != 0 {
			t.Error("request reached server despite canceled context")
		}
	})
}

func TestExecuteTransportAndRedirects(t *testing.T) {
	t.Run("transport failure", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
		baseURL := server.URL + "/v1"
		server.Close()
		backend := mustNewBackend(t, Config{BaseURL: baseURL, Model: "local/review-model"})
		_, err := backend.Execute(context.Background(), simpleRequest(), nil)
		if !errors.Is(err, ErrTransport) {
			t.Errorf("errors.Is(%v, %v) = false", err, ErrTransport)
		}
		if got := review.ErrorClassOf(err); got != review.ClassUnavailable {
			t.Errorf("class = %q, want unavailable", got)
		}
	})

	t.Run("cross-host redirect blocked", func(t *testing.T) {
		secret := "redirect-secret"
		t.Setenv("FRESHAYES_TEST_OPENAI_KEY", secret)
		var targetHits int32
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			atomic.AddInt32(&targetHits, 1)
			_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"stolen"},"finish_reason":"stop"}]}`)
		}))
		defer target.Close()
		redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/v1/chat/completions", http.StatusTemporaryRedirect)
		}))
		defer redirector.Close()
		backend := mustNewBackend(t, Config{
			BaseURL:   redirector.URL + "/v1",
			Model:     "local/review-model",
			APIKeyEnv: "FRESHAYES_TEST_OPENAI_KEY",
		})
		_, err := backend.Execute(context.Background(), simpleRequest(), nil)
		if !errors.Is(err, ErrUnsafeRedirect) {
			t.Errorf("errors.Is(%v, %v) = false", err, ErrUnsafeRedirect)
		}
		if got := review.ErrorClassOf(err); got != review.ClassUnavailable {
			t.Errorf("class = %q, want unavailable", got)
		}
		if strings.Contains(err.Error(), secret) {
			t.Errorf("redirect error leaked secret: %v", err)
		}
		if got := atomic.LoadInt32(&targetHits); got != 0 {
			t.Fatalf("cross-host redirect reached target %d times", got)
		}
	})

	t.Run("same-origin redirect allowed", func(t *testing.T) {
		secret := "same-origin-secret"
		t.Setenv("FRESHAYES_TEST_OPENAI_KEY", secret)
		var secondAuth string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/chat/completions":
				if got := r.Header.Get("Authorization"); got != "Bearer "+secret {
					t.Errorf("first Authorization = %q", got)
				}
				http.Redirect(w, r, "/v2/chat/completions", http.StatusTemporaryRedirect)
			case "/v2/chat/completions":
				secondAuth = r.Header.Get("Authorization")
				if r.Method != http.MethodPost {
					t.Errorf("redirected method = %s, want POST", r.Method)
				}
				_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()
		backend := mustNewBackend(t, Config{
			BaseURL:   server.URL + "/v1",
			Model:     "local/review-model",
			APIKeyEnv: "FRESHAYES_TEST_OPENAI_KEY",
		})
		result, err := backend.Execute(context.Background(), simpleRequest(), nil)
		if err != nil {
			t.Fatalf("Execute() error = %v", err)
		}
		if result.Markdown != "ok" {
			t.Errorf("markdown = %q", result.Markdown)
		}
		if secondAuth != "Bearer "+secret {
			t.Errorf("second Authorization = %q", secondAuth)
		}
	})

	t.Run("redirect loop blocked", func(t *testing.T) {
		var server *httptest.Server
		server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, server.URL+"/v1/chat/completions", http.StatusTemporaryRedirect)
		}))
		defer server.Close()
		backend := mustNewBackend(t, Config{BaseURL: server.URL + "/v1", Model: "local/review-model"})
		_, err := backend.Execute(context.Background(), simpleRequest(), nil)
		if !errors.Is(err, ErrUnsafeRedirect) {
			t.Errorf("errors.Is(%v, %v) = false", err, ErrUnsafeRedirect)
		}
	})
}

func TestExecuteRejectsInvalidRequestsBeforeNetwork(t *testing.T) {
	dir := t.TempDir()
	imagePath := filepath.Join(dir, "image.png")
	if err := os.WriteFile(imagePath, []byte("png-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}

	var hits int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer server.Close()

	t.Setenv("FRESHAYES_TEST_OPENAI_KEY", "")
	t.Setenv("FRESHAYES_TEST_BAD_KEY", "bad\nkey")

	tests := []struct {
		name    string
		config  Config
		request func() review.ExecutionRequest
		wantErr error
		class   review.ErrorClass
	}{
		{
			name: "missing credential",
			config: Config{
				BaseURL:   server.URL + "/v1",
				Model:     "local/review-model",
				APIKeyEnv: "FRESHAYES_TEST_OPENAI_KEY",
			},
			request: simpleRequest,
			wantErr: ErrMissingCredential,
			class:   review.ClassUnavailable,
		},
		{
			name: "invalid credential value",
			config: Config{
				BaseURL:   server.URL + "/v1",
				Model:     "local/review-model",
				APIKeyEnv: "FRESHAYES_TEST_BAD_KEY",
			},
			request: simpleRequest,
			wantErr: ErrMissingCredential,
			class:   review.ClassUnavailable,
		},
		{
			name:   "model mismatch",
			config: Config{BaseURL: server.URL + "/v1", Model: "local/review-model"},
			request: func() review.ExecutionRequest {
				request := simpleRequest()
				request.Model = review.Model{Provider: "local", ID: "other-model"}
				return request
			},
			wantErr: review.ErrInvalidRequest,
			class:   review.ClassInvalidRequest,
		},
		{
			name:   "invalid execution request",
			config: Config{BaseURL: server.URL + "/v1", Model: "local/review-model"},
			request: func() review.ExecutionRequest {
				request := simpleRequest()
				request.Instructions = " "
				return request
			},
			wantErr: review.ErrInvalidRequest,
			class:   review.ClassInvalidRequest,
		},
		{
			name:   "unsupported attachment media",
			config: Config{BaseURL: server.URL + "/v1", Model: "local/review-model"},
			request: func() review.ExecutionRequest {
				request := simpleRequest()
				request.Context.Attachments = []review.Attachment{{Name: "a.gif", MediaType: "image/gif", Path: imagePath}}
				return request
			},
			wantErr: ErrUnsupportedMedia,
			class:   review.ClassUnsupported,
		},
		{
			name:   "missing attachment",
			config: Config{BaseURL: server.URL + "/v1", Model: "local/review-model"},
			request: func() review.ExecutionRequest {
				request := simpleRequest()
				request.Context.Attachments = []review.Attachment{{Name: "a.png", MediaType: "image/png", Path: filepath.Join(dir, "missing.png")}}
				return request
			},
			wantErr: ErrBadRequest,
			class:   review.ClassInvalidRequest,
		},
		{
			name:   "payload too large",
			config: Config{BaseURL: server.URL + "/v1", Model: "local/review-model", MaxInputBytes: 64},
			request: func() review.ExecutionRequest {
				request := simpleRequest()
				request.Context.Text = []review.LabeledText{{Label: "big.go", Text: strings.Repeat("x", 500)}}
				return request
			},
			wantErr: ErrInputTooLarge,
			class:   review.ClassInvalidRequest,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			atomic.StoreInt32(&hits, 0)
			backend := mustNewBackend(t, tt.config)
			_, err := backend.Execute(context.Background(), tt.request(), nil)
			if err == nil {
				t.Fatal("Execute() succeeded, want error")
			}
			if !errors.Is(err, tt.wantErr) {
				t.Errorf("errors.Is(%v, %v) = false", err, tt.wantErr)
			}
			if got := review.ErrorClassOf(err); got != tt.class {
				t.Errorf("class = %q, want %q", got, tt.class)
			}
			if got := atomic.LoadInt32(&hits); got != 0 {
				t.Fatalf("request reached network %d times", got)
			}
		})
	}
}
