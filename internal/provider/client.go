package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Client uses public API authentication; trusted tenant headers belong to the gateway.
type Client struct {
	clientSettings
	firewallRules firewallReads[firewallRuleLookup]
	firewallPages firewallReads[firewallPageLookup]
}

// Keep request settings separate from the locks so a shared GET can pin its
// identity for every attempt, without copying any synchronization state.
type clientSettings struct {
	endpoint         string
	token            string
	workspaceID      string
	userAgent        string
	http             *http.Client
	operationTimeout time.Duration
	pollInterval     time.Duration
	retryDelay       time.Duration
}

func NewClient(endpoint, token, workspaceID string) *Client {
	return &Client{clientSettings: clientSettings{
		endpoint: strings.TrimRight(endpoint, "/"), token: token, workspaceID: workspaceID,
		userAgent:        "terraform-provider-ibee/dev",
		http:             &http.Client{Timeout: 90 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		operationTimeout: 20 * time.Minute, pollInterval: 2 * time.Second, retryDelay: 250 * time.Millisecond,
	}}
}

type apiError struct {
	Status                int
	Body                  string
	Code                  string
	Message               string
	Reason                string
	RequiredScope         string
	BillingSKUCode        string
	AdmissionContextID    string
	RequestID             string
	billingReason         bool
	hasDetails            bool
	PublicOperationPaused bool
	// FieldErrors are a validation answer's detail[] entries as "field: message".
	FieldErrors []string
}

// Error relays the server's answer: status, code, reason, required scope,
// message and request id. The raw body is shown when there is no message or it
// carries more detail.
func (e *apiError) Error() string {
	message := fmt.Sprintf("IBEE API returned HTTP %d", e.Status)
	if e.Code != "" {
		message += " " + e.Code
	}
	if e.Reason != "" && e.Reason != e.Code {
		message += " (" + e.Reason + ")"
	}
	if e.RequiredScope != "" {
		message += " (needs " + e.RequiredScope + ")"
	}
	switch {
	case e.Message != "" && e.hasDetails:
		message += ": " + e.Message + " Response: " + e.Body
	case e.Message != "":
		message += ": " + e.Message
	case e.Body != "":
		message += ": " + e.Body
	}
	if e.RequestID != "" {
		message += " (request " + e.RequestID + ")"
	}
	if len(e.FieldErrors) > 0 && !(e.Message == "" || e.hasDetails) {
		message += ". Field errors: " + strings.Join(e.FieldErrors, "; ")
	}
	return message
}
func IsNotFound(err error) bool {
	var ae *apiError
	return errors.As(err, &ae) && ae.Status == http.StatusNotFound && !ae.PublicOperationPaused
}

// An empty 404 from a paused management family is not a deletion signal.
var pausedPublicAPIPath = regexp.MustCompile(`^/(?:v1/)?(?:object-storage|container-registry)(?:/|$)`)

// neverRetriedRead matches the identity access read (under any version
// prefix): every call of it mints a new AppRole credential, so a replay is
// not a safe read.
var neverRetriedRead = regexp.MustCompile(`(^|/)secret-store/identities/[^/]+/access/?$`)

// retryable allows reads (GET and HEAD) to retry on 429, 502, 503 and 504,
// except the credential-minting identity access read. Writes are never
// retried: after any error the write may already have been applied.
func retryable(method, path string, e *apiError) bool {
	if method != http.MethodGet && method != http.MethodHead {
		return false
	}
	if neverRetriedRead.MatchString(path) {
		return false
	}
	switch e.Status {
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// requestObserver is set only by tests: the contract route check records the
// method and path of every request the provider sends.
var requestObserver func(method, path string)

func (c *Client) do(ctx context.Context, method, path string, body any, out any) error {
	return c.doH(ctx, method, path, nil, body, out)
}
func (c *Client) doH(ctx context.Context, method, requestPath string, headers map[string]string, body any, out any) error {
	if !strings.HasPrefix(requestPath, "/") || strings.HasPrefix(requestPath, "//") {
		return fmt.Errorf("API path must be relative to the configured endpoint")
	}
	rel, err := url.Parse(requestPath)
	if err != nil || rel.IsAbs() || rel.Host != "" || rel.Fragment != "" {
		return fmt.Errorf("invalid API path")
	}
	for _, segment := range strings.Split(rel.Path, "/") {
		if segment == "." || segment == ".." {
			return fmt.Errorf("invalid API path segment")
		}
	}
	if requestObserver != nil {
		requestObserver(method, rel.EscapedPath())
	}
	u, err := url.Parse(c.endpoint + requestPath)
	if err != nil {
		return fmt.Errorf("invalid IBEE endpoint")
	}
	q := u.Query()
	q.Set("workspace_id", c.workspaceID)
	u.RawQuery = q.Encode()
	var payload []byte
	if body != nil {
		payload, err = json.Marshal(body)
		if err != nil {
			return fmt.Errorf("encode API request: %w", err)
		}
	}
	// Even an unsuccessful write may have reached the server. Don't let
	// refreshes join reads from before or during a mutation.
	if method != http.MethodGet && method != http.MethodHead {
		c.firewallRules.beginWrite()
		c.firewallPages.beginWrite()
		defer c.firewallRules.endWrite()
		defer c.firewallPages.endWrite()
	}
	var data []byte
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(payload))
		if err != nil {
			return fmt.Errorf("build API request: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+c.token)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("User-Agent", c.userAgent)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		for key, value := range headers {
			req.Header.Set(key, value)
		}
		res, err := c.http.Do(req)
		// A transport failure may occur after a mutation committed. Do not blindly replay it.
		if err != nil {
			return fmt.Errorf("IBEE request failed: %w", err)
		}
		const maxResponse = 16 << 20
		var readErr error
		data, readErr = io.ReadAll(io.LimitReader(res.Body, maxResponse+1))
		res.Body.Close()
		if readErr != nil {
			return fmt.Errorf("read API response: %w", readErr)
		}
		if len(data) > maxResponse {
			return fmt.Errorf("IBEE API response exceeds 16 MiB")
		}
		if res.StatusCode >= 200 && res.StatusCode <= 299 {
			break
		}
		apiErr := parseAPIError(res.StatusCode, data, res.Header.Get("X-Request-Id"), c.token)
		if res.StatusCode == http.StatusNotFound && len(bytes.TrimSpace(data)) == 0 && pausedPublicAPIPath.MatchString(rel.Path) {
			apiErr.PublicOperationPaused = true
			apiErr.Code = "public_operation_temporarily_paused"
			apiErr.Message = "This public API operation is temporarily paused. Existing Terraform state is retained; the empty 404 does not prove the resource was deleted."
		}
		if attempt < 3 && retryable(method, rel.Path, apiErr) {
			delay := c.retryDelay * time.Duration(1<<attempt)
			if value := res.Header.Get("Retry-After"); value != "" {
				if seconds, e := strconv.Atoi(value); e == nil && seconds >= 0 {
					if seconds > 30 {
						seconds = 30
					}
					delay = time.Duration(seconds) * time.Second
				} else if date, e := http.ParseTime(value); e == nil {
					delay = time.Until(date)
				}
			}
			if delay > 30*time.Second {
				delay = 30 * time.Second
			}
			if delay < 0 {
				delay = 0
			}
			if err := waitContext(ctx, delay); err != nil {
				return err
			}
			continue
		}
		return apiErr
	}
	if out != nil {
		if len(bytes.TrimSpace(data)) == 0 {
			return fmt.Errorf("IBEE API returned an empty response where JSON was required")
		}
		if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
			return fmt.Errorf("IBEE API returned null where an object or array was required")
		}
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("decode IBEE API response: %w", err)
		}
	}
	return nil
}
func waitContext(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
