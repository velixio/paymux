package paypal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/velixio/paymux/pkg/connector"
)

const (
	liveBase    = "https://api-m.paypal.com"
	sandboxBase = "https://api-m.sandbox.paypal.com"
	maxBody     = 4 << 20
)

// client is a thin typed client over the PayPal REST API. The access token is
// cached in Deps.KV for its lifetime.
type client struct {
	http       *http.Client
	kv         connector.KV
	base       string
	id, secret string
	tokenKey   string

	mu sync.Mutex // serializes token requests
}

// apiError is PayPal's error object. Issue is the code of its first detail,
// which is what tells one 422 from another.
type apiError struct {
	Status                        int
	Name, Issue, Message, DebugID string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("paypal: HTTP %d %s: %s (debug id %s)", e.Status, firstNonEmpty(e.Issue, e.Name), e.Message, e.DebugID)
}

// issueOf returns the PayPal error in err's chain, or an empty one.
func issueOf(err error) apiError {
	var ae *apiError
	if errors.As(err, &ae) {
		return *ae
	}
	return apiError{}
}

func (c *client) token(ctx context.Context, fresh bool) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !fresh {
		if b, ok, err := c.kv.Get(ctx, c.tokenKey); err == nil && ok {
			return string(b), nil
		}
	}
	req, err := http.NewRequestWithContext(ctx, "POST", c.base+"/v1/oauth2/token", strings.NewReader("grant_type=client_credentials"))
	if err != nil {
		return "", err
	}
	req.SetBasicAuth(c.id, c.secret)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, raw, err := c.send(ctx, req)
	if err != nil {
		return "", err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return "", fmt.Errorf("%w: PayPal refused the client ID and secret; check that both come from the same app, and from the %s side of the PayPal developer dashboard", connector.ErrInvalidCredentials, c.side())
	}
	if resp.StatusCode != http.StatusOK {
		return "", classify(resp, raw)
	}
	var tok struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(raw, &tok); err != nil || tok.AccessToken == "" {
		connector.ReportDecodeError(resp, errors.New("paypal: the token answer has no access token"))
		return "", fmt.Errorf("%w: paypal: the token answer has no access token", connector.ErrTemporary)
	}
	if ttl := time.Duration(tok.ExpiresIn)*time.Second - time.Minute; ttl > 0 {
		_ = c.kv.Set(ctx, c.tokenKey, []byte(tok.AccessToken), ttl)
	}
	return tok.AccessToken, nil
}

func (c *client) side() string {
	if c.base == sandboxBase {
		return "Sandbox"
	}
	return "Live"
}

func (c *client) send(ctx context.Context, req *http.Request) (*http.Response, []byte, error) {
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, nil, fmt.Errorf("%w: %v", connector.ErrTemporary, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return nil, nil, fmt.Errorf("%w: reading response: %v", connector.ErrTemporary, err)
	}
	return resp, raw, nil
}

// do calls the API. A 401 triggers one new token and one retry. idem, when set,
// is the PayPal-Request-Id: the same request with it is done once.
func (c *client) do(ctx context.Context, method, path string, query url.Values, in, out any, idem string) error {
	var body []byte
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = b
	}
	target := c.base + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	for attempt := 0; ; attempt++ {
		tok, err := c.token(ctx, attempt > 0)
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Accept", "application/json")
		if method != "GET" {
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Prefer", "return=representation")
		}
		if idem != "" {
			req.Header.Set("PayPal-Request-Id", idem)
		}
		resp, raw, err := c.send(ctx, req)
		if err != nil {
			return err
		}
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode > 299 {
			return classify(resp, raw)
		}
		if out == nil {
			return nil
		}
		if err := json.Unmarshal(raw, out); err != nil {
			connector.ReportDecodeError(resp, err)
			return fmt.Errorf("paypal: decoding %s %s: %w", method, path, err)
		}
		return nil
	}
}

// classify maps an error response to a typed SDK error, keeping the *apiError
// in the chain.
func classify(resp *http.Response, raw []byte) error {
	var env struct {
		Name    string `json:"name"`
		Message string `json:"message"`
		DebugID string `json:"debug_id"`
		Details []struct {
			Issue       string `json:"issue"`
			Description string `json:"description"`
		} `json:"details"`
	}
	_ = json.Unmarshal(raw, &env)
	ae := &apiError{Status: resp.StatusCode, Name: env.Name, Message: env.Message, DebugID: env.DebugID}
	if len(env.Details) > 0 {
		ae.Issue, ae.Message = env.Details[0].Issue, firstNonEmpty(env.Details[0].Description, env.Message)
	}
	switch {
	case ae.Issue == "PREVIOUS_REQUEST_IN_PROGRESS", ae.Issue == "ORDER_COMPLETION_IN_PROGRESS":
		return fmt.Errorf("%w: %w", connector.ErrTemporary, ae)
	case resp.StatusCode == http.StatusUnauthorized:
		return fmt.Errorf("%w: %w", connector.ErrInvalidCredentials, ae)
	case resp.StatusCode == http.StatusNotFound:
		return fmt.Errorf("%w: %w", connector.ErrNotFound, ae)
	case resp.StatusCode == http.StatusTooManyRequests:
		after := 30 * time.Second
		if s, err := strconv.Atoi(strings.TrimSpace(resp.Header.Get("Retry-After"))); err == nil && s >= 0 {
			after = time.Duration(s) * time.Second
		}
		return fmt.Errorf("%w: %w", connector.ErrRateLimited{RetryAfter: after}, ae)
	case resp.StatusCode >= 500:
		return fmt.Errorf("%w: %w", connector.ErrTemporary, ae)
	case resp.StatusCode >= 400:
		// A 403 too: the credentials work, but the app lacks a feature (disputes,
		// say) or the account a permission. PayPal's message says which.
		return fmt.Errorf("%w: %w", connector.ErrRejected, ae)
	}
	return ae
}
