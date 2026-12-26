package openai

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/aresowj/freshayes/internal/brand"
	"github.com/aresowj/freshayes/internal/review"
)

const (
	// DefaultID is used when Config.ID is empty.
	DefaultID = "http"
	// DefaultMaxInputBytes bounds the serialized JSON request body.
	DefaultMaxInputBytes int64 = 8 << 20
	// DefaultMaxResponseBytes bounds the response body.
	DefaultMaxResponseBytes int64 = 2 << 20
	// DefaultMaxTimeoutSeconds is both the capability limit and default timeout.
	DefaultMaxTimeoutSeconds = 120
	// DefaultMaxImageBytes bounds one encoded attachment file.
	DefaultMaxImageBytes int64 = 5 << 20
	// DefaultMaxAttachments bounds the number of images per request.
	DefaultMaxAttachments = 16

	maxErrorBodyBytes = 64 << 10
	maxRedirects      = 5
)

// Config configures the opt-in OpenAI-compatible HTTP backend. BaseURL and
// Model are trusted operator configuration; APIKeyEnv is only an environment
// variable name and never a credential value.
type Config struct {
	ID                string
	BaseURL           string
	Model             string
	APIKeyEnv         string
	MaxInputBytes     int64
	MaxResponseBytes  int64
	MaxTimeoutSeconds int
	MaxImageBytes     int64
	MaxAttachments    int
	// HTTPClient is optional (for custom transports in tests or deployments).
	// It is cloned; Timeout, Jar, and CheckRedirect are replaced with safe
	// values for each backend.
	HTTPClient *http.Client
}

// Backend is a read-only OpenAI-compatible HTTP review backend.
type Backend struct {
	id                string
	model             string
	endpoint          string
	apiKeyEnv         string
	maxInputBytes     int64
	maxResponseBytes  int64
	maxTimeoutSeconds int
	maxImageBytes     int64
	maxAttachments    int
	client            *http.Client
}

var _ review.Backend = (*Backend)(nil)

// New validates trusted configuration and returns an isolated Backend. It
// performs no network I/O.
func New(cfg Config) (*Backend, error) {
	const op = "openai.New"
	baseURL, err := validateBaseURL(cfg.BaseURL)
	if err != nil {
		return nil, review.WrapError(review.ClassInvalidRequest, op, err)
	}
	if err := validateModelID(cfg.Model); err != nil {
		return nil, review.WrapError(review.ClassInvalidRequest, op, err)
	}
	if cfg.APIKeyEnv != "" && !validEnvName(cfg.APIKeyEnv) {
		return nil, review.WrapError(review.ClassInvalidRequest, op, errors.New("api key env must be a valid environment variable name"))
	}
	if cfg.MaxInputBytes < 0 || cfg.MaxResponseBytes < 0 || cfg.MaxTimeoutSeconds < 0 ||
		cfg.MaxImageBytes < 0 || cfg.MaxAttachments < 0 {
		return nil, review.WrapError(review.ClassInvalidRequest, op, errors.New("limits must not be negative"))
	}

	id := strings.TrimSpace(cfg.ID)
	if id == "" {
		id = DefaultID
	}
	maxInput := cfg.MaxInputBytes
	if maxInput == 0 {
		maxInput = DefaultMaxInputBytes
	}
	maxResponse := cfg.MaxResponseBytes
	if maxResponse == 0 {
		maxResponse = DefaultMaxResponseBytes
	}
	maxTimeout := cfg.MaxTimeoutSeconds
	if maxTimeout == 0 {
		maxTimeout = DefaultMaxTimeoutSeconds
	}
	maxImage := cfg.MaxImageBytes
	if maxImage == 0 {
		maxImage = DefaultMaxImageBytes
	}
	maxAttachments := cfg.MaxAttachments
	if maxAttachments == 0 {
		maxAttachments = DefaultMaxAttachments
	}

	client := cloneHTTPClient(cfg.HTTPClient)
	endpoint := buildEndpoint(baseURL)

	return &Backend{
		id:                id,
		model:             cfg.Model,
		endpoint:          endpoint,
		apiKeyEnv:         cfg.APIKeyEnv,
		maxInputBytes:     maxInput,
		maxResponseBytes:  maxResponse,
		maxTimeoutSeconds: maxTimeout,
		maxImageBytes:     maxImage,
		maxAttachments:    maxAttachments,
		client:            client,
	}, nil
}

// ID returns the stable backend identifier.
func (b *Backend) ID() string {
	if b == nil {
		return ""
	}
	return b.id
}

// Capabilities declares the technical bounds of this HTTP adapter. It is
// always read-only and has no fix capability.
func (b *Backend) Capabilities() review.Capabilities {
	if b == nil {
		return review.Capabilities{}
	}
	return review.Capabilities{
		ReadOnly:            true,
		NetworkAccess:       true,
		MaxInputBytes:       b.maxInputBytes,
		MaxTimeoutSeconds:   b.maxTimeoutSeconds,
		SupportedMediaTypes: SupportedMediaTypes(),
	}
}

// Doctor validates local configuration without contacting the endpoint or
// mutating state.
func (b *Backend) Doctor(ctx context.Context, model review.Model) error {
	const op = "Doctor"
	if b == nil {
		return review.WrapError(review.ClassInvalidRequest, op, errors.New("backend is nil"))
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return contextFailure(op, err)
	}
	if err := validateModelID(b.model); err != nil {
		return review.WrapError(review.ClassInvalidRequest, op, err)
	}
	if strings.TrimSpace(model.ID) != "" && !modelMatches(b.model, model) {
		return review.WrapError(review.ClassInvalidRequest, op, errors.New("requested model does not match configured model"))
	}
	if _, err := b.credential(op); err != nil {
		return err
	}
	return nil
}

// Execute runs one read-only chat completion request and returns the raw
// assistant Markdown with a conservative comment verdict. It never invokes a
// shell, tools, or repository access.
func (b *Backend) Execute(ctx context.Context, request review.ExecutionRequest, observer review.Observer) (review.ExecutionResult, error) {
	const op = "Execute"
	if b == nil {
		return review.ExecutionResult{}, review.WrapError(review.ClassInvalidRequest, op, errors.New("backend is nil"))
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := request.Validate(); err != nil {
		return review.ExecutionResult{}, err
	}
	if !modelMatches(b.model, request.Model) {
		return review.ExecutionResult{}, review.WrapError(review.ClassInvalidRequest, op, errors.New("requested model does not match configured model"))
	}
	if err := ctx.Err(); err != nil {
		return review.ExecutionResult{}, contextFailure(op, err)
	}
	secret, err := b.credential(op)
	if err != nil {
		return review.ExecutionResult{}, err
	}

	payload, err := buildPayload(b.model, request, requestLimits{
		MaxInputBytes:  b.maxInputBytes,
		MaxImageBytes:  b.maxImageBytes,
		MaxAttachments: b.maxAttachments,
	})
	if err != nil {
		return review.ExecutionResult{}, err
	}

	timeout := b.timeoutFor(request.TimeoutSeconds)
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	review.NotifyObserver(observer, review.Progress{
		Stage:   "http.request",
		Message: "sending review request",
		Backend: b.id,
		Model:   b.model,
	})

	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, b.endpoint, bytes.NewReader(payload))
	if err != nil {
		return review.ExecutionResult{}, newError(op, KindTransport, 0, "", "", "failed to build HTTP request", 0, nil)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	httpReq.Header.Set("User-Agent", brand.Name)
	if secret != "" {
		httpReq.Header.Set("Authorization", "Bearer "+secret)
	}

	resp, err := b.client.Do(httpReq)
	if err != nil {
		return review.ExecutionResult{}, classifyTransportError(op, ctx, reqCtx, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		limit := b.maxResponseBytes
		if limit > maxErrorBodyBytes {
			limit = maxErrorBodyBytes
		}
		body, _, _ := readBoundedResponse(resp.Body, limit)
		apiErr := parseAPIError(body)
		retryAfter := parseRetryAfter(resp.Header, time.Now())
		return review.ExecutionResult{}, errorFromAPIError(resp.StatusCode, apiErr, retryAfter, secret, op)
	}

	if resp.ContentLength > b.maxResponseBytes {
		return review.ExecutionResult{}, newError(op, KindResponseTooLarge, resp.StatusCode, "", "", "response body exceeds size limit", 0, nil)
	}
	body, tooLarge, err := readBoundedResponse(resp.Body, b.maxResponseBytes)
	if err != nil {
		return review.ExecutionResult{}, classifyTransportError(op, ctx, reqCtx, err)
	}
	if tooLarge {
		return review.ExecutionResult{}, newError(op, KindResponseTooLarge, resp.StatusCode, "", "", "response body exceeds size limit", 0, nil)
	}
	text, err := parseChatResponse(body, secret)
	if err != nil {
		return review.ExecutionResult{}, err
	}
	review.NotifyObserver(observer, review.Progress{
		Stage:   "http.complete",
		Message: "review response received",
		Backend: b.id,
		Model:   b.model,
	})
	return review.ExecutionResult{
		Status:   review.StatusCompleted,
		Verdict:  review.VerdictComment,
		Markdown: text,
	}, nil
}

func (b *Backend) timeoutFor(requestedSeconds int) time.Duration {
	seconds := requestedSeconds
	if seconds <= 0 || seconds > b.maxTimeoutSeconds {
		seconds = b.maxTimeoutSeconds
	}
	if seconds <= 0 {
		seconds = DefaultMaxTimeoutSeconds
	}
	return time.Duration(seconds) * time.Second
}

func (b *Backend) credential(op string) (string, error) {
	if b.apiKeyEnv == "" {
		return "", nil
	}
	value, ok := os.LookupEnv(b.apiKeyEnv)
	if !ok || strings.TrimSpace(value) == "" {
		return "", newError(op, KindMissingCredential, 0, "", "", "environment variable "+b.apiKeyEnv+" is not set", 0, nil)
	}
	value = strings.TrimSpace(value)
	if strings.ContainsAny(value, "\r\n\x00") {
		return "", newError(op, KindMissingCredential, 0, "", "", "credential contains invalid characters", 0, nil)
	}
	return value, nil
}

func cloneHTTPClient(base *http.Client) *http.Client {
	var client http.Client
	if base != nil {
		client = *base
	}
	client.Timeout = 0
	client.Jar = nil
	originalCheck := client.CheckRedirect
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if err := checkSafeRedirect(req, via); err != nil {
			return err
		}
		if originalCheck != nil {
			return originalCheck(req, via)
		}
		return nil
	}
	return &client
}

func checkSafeRedirect(req *http.Request, via []*http.Request) error {
	if len(via) == 0 {
		return nil
	}
	if len(via) >= maxRedirects {
		return ErrUnsafeRedirect
	}
	if req == nil || req.URL == nil || req.URL.User != nil {
		return ErrUnsafeRedirect
	}
	previous := via[len(via)-1]
	if previous == nil || previous.URL == nil || !sameOrigin(previous.URL, req.URL) {
		return ErrUnsafeRedirect
	}
	return nil
}

func sameOrigin(a, b *url.URL) bool {
	if !strings.EqualFold(a.Scheme, b.Scheme) {
		return false
	}
	if !strings.EqualFold(a.Hostname(), b.Hostname()) {
		return false
	}
	return effectivePort(a) == effectivePort(b)
}

func effectivePort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return "443"
	case "http":
		return "80"
	default:
		return ""
	}
}

func validateBaseURL(raw string) (*url.URL, error) {
	if raw == "" || raw != strings.TrimSpace(raw) {
		return nil, errors.New("base URL is required and must not have surrounding whitespace")
	}
	for _, r := range raw {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return nil, errors.New("base URL contains invalid characters")
		}
	}
	parsed, err := url.Parse(raw)
	if err != nil || !parsed.IsAbs() || parsed.Opaque != "" {
		return nil, errors.New("base URL must be an absolute URL")
	}
	if parsed.User != nil {
		return nil, errors.New("base URL must not contain credentials")
	}
	if parsed.Host == "" || parsed.Hostname() == "" || strings.HasSuffix(parsed.Host, ":") {
		return nil, errors.New("base URL must include a host")
	}
	if parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" || strings.Contains(raw, "#") {
		return nil, errors.New("base URL must not include a query or fragment")
	}
	if parsed.Path != "" && !strings.HasPrefix(parsed.Path, "/") {
		return nil, errors.New("base URL path must be absolute")
	}
	if strings.Contains(parsed.Path, "\\") {
		return nil, errors.New("base URL path is invalid")
	}
	for _, segment := range strings.Split(strings.TrimPrefix(parsed.Path, "/"), "/") {
		if segment == "." || segment == ".." {
			return nil, errors.New("base URL path must not contain dot segments")
		}
	}
	if port := parsed.Port(); port != "" {
		number, err := strconv.Atoi(port)
		if err != nil || number < 1 || number > 65535 {
			return nil, errors.New("base URL has an invalid port")
		}
	}
	scheme := strings.ToLower(parsed.Scheme)
	switch scheme {
	case "https":
	case "http":
		host := strings.ToLower(parsed.Hostname())
		ip := net.ParseIP(host)
		if host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return nil, errors.New("http is allowed only for loopback hosts; use https")
		}
	default:
		return nil, errors.New("base URL scheme must be https or loopback http")
	}
	parsed.Scheme = scheme
	return parsed, nil
}

func buildEndpoint(base *url.URL) string {
	endpoint := *base
	endpoint.Path = strings.TrimRight(endpoint.Path, "/") + "/chat/completions"
	endpoint.RawPath = ""
	return endpoint.String()
}

func validateModelID(value string) error {
	if value == "" || value != strings.TrimSpace(value) {
		return errors.New("model is required and must not have surrounding whitespace")
	}
	if len(value) > 256 {
		return errors.New("model is too long")
	}
	for _, r := range value {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return errors.New("model contains invalid characters")
		}
	}
	return nil
}

func modelMatches(configured string, model review.Model) bool {
	if strings.TrimSpace(model.ID) == "" {
		return false
	}
	if model.ID == configured || model.String() == configured {
		return true
	}
	if model.Provider != "" && model.Provider+"/"+model.ID == configured {
		return true
	}
	return false
}

func validEnvName(name string) bool {
	if name == "" || len(name) > 128 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if i == 0 {
			if !(c == '_' || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')) {
				return false
			}
			continue
		}
		if !(c == '_' || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')) {
			return false
		}
	}
	return true
}

func readBoundedResponse(reader io.Reader, limit int64) ([]byte, bool, error) {
	if limit <= 0 {
		limit = DefaultMaxResponseBytes
	}
	data, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if err != nil {
		return nil, false, err
	}
	if int64(len(data)) > limit {
		return data[:limit], true, nil
	}
	return data, false, nil
}

func classifyTransportError(op string, parent, requestCtx context.Context, err error) error {
	if parent != nil && parent.Err() != nil {
		return contextFailure(op, parent.Err())
	}
	if errors.Is(err, ErrUnsafeRedirect) {
		return newError(op, KindUnsafeRedirect, 0, "", "", "cross-origin or unsafe redirect blocked", 0, nil)
	}
	if errors.Is(err, context.DeadlineExceeded) || (requestCtx != nil && errors.Is(requestCtx.Err(), context.DeadlineExceeded)) {
		return newError(op, KindTimeout, 0, "", "", "request timed out", 0, context.DeadlineExceeded)
	}
	if errors.Is(err, context.Canceled) || (requestCtx != nil && errors.Is(requestCtx.Err(), context.Canceled)) {
		return newError(op, KindCanceled, 0, "", "", "request canceled", 0, context.Canceled)
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return newError(op, KindTimeout, 0, "", "", "request timed out", 0, context.DeadlineExceeded)
	}
	return newError(op, KindTransport, 0, "", "", "transport failure", 0, err)
}

func contextFailure(op string, err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return newError(op, KindTimeout, 0, "", "", "request timed out", 0, context.DeadlineExceeded)
	}
	return newError(op, KindCanceled, 0, "", "", "request canceled", 0, context.Canceled)
}

func errorFromAPIError(status int, apiErr apiErrorBody, retryAfter time.Duration, secret, op string) error {
	code := redactSecret(apiErr.codeString(), secret)
	errorType := redactSecret(apiErr.Type, secret)
	message := sanitizeMessage(apiErr.Message, secret)
	quota := status == http.StatusPaymentRequired || isQuotaSignal(code, errorType)

	kind := KindHTTPStatus
	switch status {
	case 0:
		kind = KindResponse
		if quota {
			kind = KindQuota
		}
		if message == "" {
			message = "upstream returned an error"
		}
	case http.StatusUnauthorized:
		kind = KindAuthentication
	case http.StatusForbidden:
		if quota {
			kind = KindQuota
		} else {
			kind = KindForbidden
		}
	case http.StatusPaymentRequired:
		kind = KindQuota
	case http.StatusRequestTimeout, http.StatusGatewayTimeout:
		kind = KindTimeout
	case http.StatusTooManyRequests:
		if quota {
			kind = KindQuota
		} else {
			kind = KindRateLimit
		}
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		kind = KindBadRequest
	case http.StatusRequestEntityTooLarge:
		kind = KindInputTooLarge
	case http.StatusUnsupportedMediaType:
		kind = KindUnsupportedMedia
	default:
		if quota {
			kind = KindQuota
		}
	}
	if message == "" && status != 0 {
		message = fallbackStatusMessage(status)
	}
	return newError(op, kind, status, code, errorType, message, retryAfter, nil)
}

func isQuotaSignal(code, errorType string) bool {
	joined := strings.ToLower(code + " " + errorType)
	for _, needle := range []string{
		"insufficient_quota",
		"quota",
		"billing",
		"payment",
		"credit_balance",
		"insufficient_credit",
		"credits_exhausted",
		"balance",
	} {
		if strings.Contains(joined, needle) {
			return true
		}
	}
	return false
}
