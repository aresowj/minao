// Package intake implements GitHub event gating, PR metadata resolution, API
// transport, prior-review lookup, and same-head review debouncing for the
// standalone reviewer.
package intake

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/aresowj/freshayes/internal/brand"
)

const (
	// DefaultBaseURL is the GitHub REST API endpoint.
	DefaultBaseURL = "https://api.github.com"
	// DefaultMaxAttempts is the bounded retry count inherited from the legacy
	// gh_api_retry helper (one initial attempt plus two retries).
	DefaultMaxAttempts = 3
	// DefaultRetryBaseDelay is the initial retry delay; it doubles per retry.
	DefaultRetryBaseDelay = time.Second
	// DefaultPageSize asks GitHub for full pages while following Link headers.
	DefaultPageSize = 100
	// DefaultMaxPages bounds pagination so a looping or hostile Link header
	// cannot retain a request indefinitely.
	DefaultMaxPages = 100
	// DefaultMaxResponseBytes bounds one API response before decoding.
	DefaultMaxResponseBytes = 16 << 20
)

// ErrInvalidRequest classifies malformed local client input.
var ErrInvalidRequest = errors.New("github intake: invalid request")

// ClientOptions configures an API Client. Zero values select safe defaults.
type ClientOptions struct {
	BaseURL          string
	Token            string
	HTTPClient       *http.Client
	MaxAttempts      int
	RetryBaseDelay   time.Duration
	MaxPages         int
	MaxResponseBytes int64
	UserAgent        string
}

// Client is a small GitHub REST transport with bounded retries, replayable
// request bodies, and bounded Link-header pagination. It never logs request
// headers or response bodies and is safe for concurrent use.
type Client struct {
	base             *url.URL
	token            string
	httpClient       *http.Client
	maxAttempts      int
	retryBaseDelay   time.Duration
	maxPages         int
	maxResponseBytes int64
	userAgent        string
}

// Request describes one API call. Body is a byte slice so retries replay the
// exact same bytes rather than consuming a one-shot reader. MaxAttempts of 1
// disables retries; callers submitting ambiguous POSTs should set it.
type Request struct {
	Method      string
	Path        string
	Body        []byte
	Headers     http.Header
	MaxAttempts int
}

// Response is a bounded successful API response.
type Response struct {
	StatusCode int
	Header     http.Header
	Body       []byte
}

// HTTPError reports a non-2xx API response after the retry budget is spent.
type HTTPError struct {
	Method     string
	Path       string
	StatusCode int
	Status     string
	Body       string
	Attempts   int
}

// Error implements error without exposing request credentials.
func (e *HTTPError) Error() string {
	if e == nil {
		return "<nil>"
	}
	msg := fmt.Sprintf("github api: %s %s: HTTP %d", e.Method, e.Path, e.StatusCode)
	if e.Attempts > 1 {
		msg += fmt.Sprintf(" after %d attempts", e.Attempts)
	}
	if e.Body != "" {
		msg += ": " + e.Body
	}
	return msg
}

// NewClient validates options and constructs a reusable API transport.
func NewClient(opts ClientOptions) (*Client, error) {
	baseURL := strings.TrimSpace(opts.BaseURL)
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	base, err := url.Parse(baseURL)
	if err != nil {
		return nil, fmt.Errorf("%w: base url: %v", ErrInvalidRequest, err)
	}
	if base.Host == "" || (base.Scheme != "https" && base.Scheme != "http") {
		return nil, fmt.Errorf("%w: base url must be absolute http(s)", ErrInvalidRequest)
	}
	if base.User != nil {
		return nil, fmt.Errorf("%w: base url must not carry credentials", ErrInvalidRequest)
	}
	if base.Scheme == "http" && !isLoopbackHost(base.Hostname()) {
		return nil, fmt.Errorf("%w: plain http is only allowed for loopback", ErrInvalidRequest)
	}
	if !strings.HasSuffix(base.Path, "/") {
		base.Path += "/"
	}
	base.RawQuery = ""
	base.Fragment = ""

	maxAttempts := opts.MaxAttempts
	if maxAttempts == 0 {
		maxAttempts = DefaultMaxAttempts
	}
	if maxAttempts < 1 || maxAttempts > 10 {
		return nil, fmt.Errorf("%w: max attempts must be between 1 and 10", ErrInvalidRequest)
	}
	delay := opts.RetryBaseDelay
	if delay == 0 {
		delay = DefaultRetryBaseDelay
	}
	if delay < 0 {
		return nil, fmt.Errorf("%w: retry delay must not be negative", ErrInvalidRequest)
	}
	maxPages := opts.MaxPages
	if maxPages == 0 {
		maxPages = DefaultMaxPages
	}
	if maxPages < 1 {
		return nil, fmt.Errorf("%w: max pages must be positive", ErrInvalidRequest)
	}
	maxBytes := opts.MaxResponseBytes
	if maxBytes == 0 {
		maxBytes = DefaultMaxResponseBytes
	}
	if maxBytes < 1 {
		return nil, fmt.Errorf("%w: max response bytes must be positive", ErrInvalidRequest)
	}
	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{
			Timeout: 30 * time.Second,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 10 {
					return errors.New("stopped after 10 redirects")
				}
				if !sameOrigin(base, req.URL) {
					return errors.New("refusing cross-origin redirect")
				}
				return nil
			},
		}
	}
	userAgent := strings.TrimSpace(opts.UserAgent)
	if userAgent == "" {
		userAgent = brand.Name
	}
	return &Client{
		base:             base,
		token:            opts.Token,
		httpClient:       httpClient,
		maxAttempts:      maxAttempts,
		retryBaseDelay:   delay,
		maxPages:         maxPages,
		maxResponseBytes: maxBytes,
		userAgent:        userAgent,
	}, nil
}

// Get performs a GET request with the client's default retry budget.
func (c *Client) Get(ctx context.Context, path string) (Response, error) {
	return c.Do(ctx, Request{Method: http.MethodGet, Path: path})
}

// Post performs a POST request. Callers that must not replay an ambiguous
// write should use Do with MaxAttempts set to 1.
func (c *Client) Post(ctx context.Context, path string, body []byte) (Response, error) {
	return c.Do(ctx, Request{Method: http.MethodPost, Path: path, Body: body})
}

// Patch performs a PATCH request.
func (c *Client) Patch(ctx context.Context, path string, body []byte) (Response, error) {
	return c.Do(ctx, Request{Method: http.MethodPatch, Path: path, Body: body})
}

// Put performs a PUT request.
func (c *Client) Put(ctx context.Context, path string, body []byte) (Response, error) {
	return c.Do(ctx, Request{Method: http.MethodPut, Path: path, Body: body})
}

// Do executes one API request with bounded exponential-backoff retries.
func (c *Client) Do(ctx context.Context, req Request) (Response, error) {
	if c == nil || c.base == nil || c.httpClient == nil {
		return Response{}, fmt.Errorf("%w: nil or uninitialized client", ErrInvalidRequest)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	target, err := c.resolvePath(req.Path)
	if err != nil {
		return Response{}, err
	}
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	if method == "" {
		method = http.MethodGet
	}
	attempts := req.MaxAttempts
	if attempts == 0 {
		attempts = c.maxAttempts
	}
	if attempts < 1 || attempts > 10 {
		return Response{}, fmt.Errorf("%w: request max attempts must be between 1 and 10", ErrInvalidRequest)
	}
	return c.doURL(ctx, method, req.Path, target, req.Body, req.Headers, attempts)
}

func (c *Client) doURL(ctx context.Context, method, displayPath string, target *url.URL, body []byte, headers http.Header, attempts int) (Response, error) {
	delay := c.retryBaseDelay
	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return Response{}, err
		}
		var reader io.Reader
		if body != nil {
			reader = bytes.NewReader(body)
		}
		httpReq, err := http.NewRequestWithContext(ctx, method, target.String(), reader)
		if err != nil {
			return Response{}, fmt.Errorf("%w: build request: %v", ErrInvalidRequest, err)
		}
		for key, values := range headers {
			for _, value := range values {
				httpReq.Header.Add(key, value)
			}
		}
		if httpReq.Header.Get("Accept") == "" {
			httpReq.Header.Set("Accept", "application/vnd.github+json")
		}
		if httpReq.Header.Get("User-Agent") == "" {
			httpReq.Header.Set("User-Agent", c.userAgent)
		}
		if httpReq.Header.Get("X-GitHub-Api-Version") == "" {
			httpReq.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		}
		if body != nil && httpReq.Header.Get("Content-Type") == "" {
			httpReq.Header.Set("Content-Type", "application/json")
		}
		if c.token != "" && httpReq.Header.Get("Authorization") == "" {
			httpReq.Header.Set("Authorization", "Bearer "+c.token)
		}

		resp, reqErr := c.httpClient.Do(httpReq)
		if reqErr != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return Response{}, ctxErr
			}
			lastErr = fmt.Errorf("github api: %s %s: %w", method, displayPath, reqErr)
			if attempt < attempts {
				if waitErr := sleepContext(ctx, delay); waitErr != nil {
					return Response{}, waitErr
				}
				delay *= 2
			}
			continue
		}
		limited := io.LimitReader(resp.Body, c.maxResponseBytes+1)
		respBody, readErr := io.ReadAll(limited)
		closeErr := resp.Body.Close()
		if readErr != nil {
			lastErr = fmt.Errorf("github api: %s %s: read body: %w", method, displayPath, readErr)
			if attempt < attempts {
				if waitErr := sleepContext(ctx, delay); waitErr != nil {
					return Response{}, waitErr
				}
				delay *= 2
			}
			continue
		}
		if int64(len(respBody)) > c.maxResponseBytes {
			return Response{}, fmt.Errorf("github api: %s %s: response exceeds %d bytes", method, displayPath, c.maxResponseBytes)
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			if closeErr != nil {
				return Response{}, fmt.Errorf("github api: %s %s: close body: %w", method, displayPath, closeErr)
			}
			return Response{
				StatusCode: resp.StatusCode,
				Header:     resp.Header.Clone(),
				Body:       respBody,
			}, nil
		}
		snippet := sanitizeSnippet(respBody, c.token)
		httpErr := &HTTPError{
			Method:     method,
			Path:       displayPath,
			StatusCode: resp.StatusCode,
			Status:     resp.Status,
			Body:       snippet,
			Attempts:   attempt,
		}
		lastErr = httpErr
		if attempt < attempts {
			if waitErr := sleepContext(ctx, delay); waitErr != nil {
				return Response{}, waitErr
			}
			delay *= 2
		}
	}
	if lastErr != nil {
		if httpErr, ok := lastErr.(*HTTPError); ok {
			httpErr.Attempts = attempts
		}
		return Response{}, lastErr
	}
	return Response{}, fmt.Errorf("github api: %s %s: no attempts made", method, displayPath)
}

// GetPages walks Link-header pagination in order, invoking handle once per
// successful page response. Each page honors the client's retry budget.
func (c *Client) GetPages(ctx context.Context, path string, handle func(Response) error) error {
	if c == nil || c.base == nil || c.httpClient == nil {
		return fmt.Errorf("%w: nil or uninitialized client", ErrInvalidRequest)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	next, err := c.firstPageURL(path)
	if err != nil {
		return err
	}
	seen := make(map[string]bool)
	for page := 1; next != ""; page++ {
		if page > c.maxPages {
			return fmt.Errorf("github api: pagination exceeded %d pages", c.maxPages)
		}
		if seen[next] {
			return fmt.Errorf("github api: pagination loop at %s", next)
		}
		seen[next] = true
		target, err := c.validateSameOriginURL(next)
		if err != nil {
			return err
		}
		displayPath := target.RequestURI()
		resp, err := c.doURL(ctx, http.MethodGet, displayPath, target, nil, nil, c.maxAttempts)
		if err != nil {
			return err
		}
		if handle != nil {
			if err := handle(resp); err != nil {
				return err
			}
		}
		next = nextLink(resp.Header, target)
	}
	return nil
}

// GetPaginated decodes JSON array pages and returns all items in page order.
func (c *Client) GetPaginated(ctx context.Context, path string) ([]json.RawMessage, error) {
	var items []json.RawMessage
	err := c.GetPages(ctx, path, func(resp Response) error {
		var page []json.RawMessage
		if err := json.Unmarshal(resp.Body, &page); err != nil {
			return fmt.Errorf("github api: decode paginated response %s: %w", path, err)
		}
		items = append(items, page...)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return items, nil
}

func (c *Client) firstPageURL(path string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", fmt.Errorf("%w: path is required", ErrInvalidRequest)
	}
	clean := strings.TrimPrefix(path, "/")
	if strings.Contains(clean, "://") || strings.HasPrefix(clean, "//") {
		return "", fmt.Errorf("%w: path must be relative to the API base", ErrInvalidRequest)
	}
	rel, err := url.Parse(clean)
	if err != nil {
		return "", fmt.Errorf("%w: parse path: %v", ErrInvalidRequest, err)
	}
	rel.Path = strings.TrimPrefix(rel.Path, "/")
	target := c.base.ResolveReference(rel)
	query := target.Query()
	if query.Get("per_page") == "" {
		query.Set("per_page", strconv.Itoa(DefaultPageSize))
	}
	target.RawQuery = query.Encode()
	if err := sameOriginRequired(c.base, target); err != nil {
		return "", err
	}
	return target.String(), nil
}

func (c *Client) resolvePath(path string) (*url.URL, error) {
	if strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("%w: path is required", ErrInvalidRequest)
	}
	clean := strings.TrimPrefix(path, "/")
	if strings.Contains(clean, "://") || strings.HasPrefix(clean, "//") {
		return nil, fmt.Errorf("%w: path must be relative to the API base", ErrInvalidRequest)
	}
	rel, err := url.Parse(clean)
	if err != nil {
		return nil, fmt.Errorf("%w: parse path: %v", ErrInvalidRequest, err)
	}
	rel.Path = strings.TrimPrefix(rel.Path, "/")
	target := c.base.ResolveReference(rel)
	if err := sameOriginRequired(c.base, target); err != nil {
		return nil, err
	}
	return target, nil
}

func (c *Client) validateSameOriginURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("github api: invalid pagination url: %w", err)
	}
	if u.Scheme == "" || u.Host == "" {
		u = c.base.ResolveReference(u)
	}
	if err := sameOriginRequired(c.base, u); err != nil {
		return nil, err
	}
	return u, nil
}

func sameOriginRequired(base, target *url.URL) error {
	if !sameOrigin(base, target) {
		return fmt.Errorf("%w: refusing request to a different origin", ErrInvalidRequest)
	}
	return nil
}

func sameOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	return strings.EqualFold(a.Scheme, b.Scheme) && strings.EqualFold(a.Host, b.Host)
}

func nextLink(header http.Header, current *url.URL) string {
	for _, part := range strings.Split(header.Get("Link"), ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		sections := strings.Split(part, ";")
		if len(sections) < 2 {
			continue
		}
		link := strings.TrimSpace(sections[0])
		rels := ""
		for _, attr := range sections[1:] {
			attr = strings.TrimSpace(attr)
			if strings.HasPrefix(strings.ToLower(attr), `rel="`) && strings.HasSuffix(attr, `"`) {
				rels = attr[len(`rel="`) : len(attr)-1]
			} else if strings.HasPrefix(strings.ToLower(attr), "rel=") {
				rels = strings.Trim(attr[len("rel="):], `"`)
			}
		}
		hasNext := false
		for _, rel := range strings.Fields(rels) {
			if strings.EqualFold(rel, "next") {
				hasNext = true
			}
		}
		if !hasNext {
			continue
		}
		if !strings.HasPrefix(link, "<") || !strings.HasSuffix(link, ">") {
			continue
		}
		raw := strings.TrimSpace(link[1 : len(link)-1])
		parsed, err := url.Parse(raw)
		if err != nil {
			continue
		}
		if parsed.Scheme == "" || parsed.Host == "" {
			parsed = current.ResolveReference(parsed)
		}
		return parsed.String()
	}
	return ""
}

func sleepContext(ctx context.Context, delay time.Duration) error {
	if delay <= 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
			return nil
		}
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func sanitizeSnippet(body []byte, token string) string {
	const max = 512
	text := strings.TrimSpace(string(body))
	if token != "" {
		text = strings.ReplaceAll(text, token, "[REDACTED]")
	}
	if len(text) > max {
		text = text[:max] + "..."
	}
	return text
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// RepositoryPath validates owner/name and returns the API prefix.
func RepositoryPath(repository string) (string, error) {
	parts := strings.Split(repository, "/")
	if len(parts) != 2 || !validRepoPart(parts[0]) || !validRepoPart(parts[1]) {
		return "", fmt.Errorf("%w: repository must be owner/name", ErrInvalidRequest)
	}
	return "repos/" + parts[0] + "/" + parts[1], nil
}

func validRepoPart(part string) bool {
	if part == "" || part == "." || part == ".." {
		return false
	}
	for _, r := range part {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			continue
		}
		return false
	}
	return true
}
