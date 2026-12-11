package appstore

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/velixio/paymux/pkg/connector"
)

const (
	tokenLifetime = 20 * time.Minute // Apple's maximum
	tokenRefresh  = time.Minute      // renew this long before expiry
)

// bearer returns the signed API token, reusing it until it is nearly expired.
func (c *Connector) bearer() (string, error) {
	c.tokMu.Lock()
	defer c.tokMu.Unlock()
	now := c.deps.Now()
	if c.token != "" && now.Add(tokenRefresh).Before(c.tokExp) {
		return c.token, nil
	}
	tok, err := signJWT(c.key, c.cfg, now)
	if err != nil {
		return "", err
	}
	c.token, c.tokExp = tok, now.Add(tokenLifetime)
	return tok, nil
}

// signJWT builds the ES256 token App Store Connect asks for.
func signJWT(key *ecdsa.PrivateKey, cfg config, now time.Time) (string, error) {
	enc := base64.RawURLEncoding
	hdr, err := json.Marshal(map[string]string{"alg": "ES256", "kid": cfg.KeyID, "typ": "JWT"})
	if err != nil {
		return "", err
	}
	claims, err := json.Marshal(map[string]any{
		"iss": cfg.IssuerID, "iat": now.Unix(), "exp": now.Add(tokenLifetime).Unix(),
		"aud": "appstoreconnect-v1", "bid": cfg.BundleID,
	})
	if err != nil {
		return "", err
	}
	input := enc.EncodeToString(hdr) + "." + enc.EncodeToString(claims)
	sum := sha256.Sum256([]byte(input))
	r, s, err := ecdsa.Sign(rand.Reader, key, sum[:])
	if err != nil {
		return "", fmt.Errorf("appstore: signing the API token: %w", err)
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return input + "." + enc.EncodeToString(sig), nil
}

func (c *Connector) apiGet(ctx context.Context, path string, dst any) error {
	return c.do(ctx, http.MethodGet, path, nil, dst)
}

func (c *Connector) apiPost(ctx context.Context, path string, body, dst any) error {
	return c.do(ctx, http.MethodPost, path, body, dst)
}

func (c *Connector) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.apiBase+path, body)
	if err != nil {
		return err
	}
	tok, err := c.bearer()
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w: %v", connector.ErrTemporary, errors.Unwrap(err))
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return fmt.Errorf("%w: reading response: %v", connector.ErrTemporary, err)
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if out == nil || len(bytes.TrimSpace(raw)) == 0 {
			return nil
		}
		if err := json.Unmarshal(raw, out); err != nil {
			connector.ReportDecodeError(resp, err)
			return fmt.Errorf("appstore: decoding %s %s: %w", method, path, err)
		}
		return nil
	}
	return classify(resp, raw)
}

// classify maps an error response to a typed connector error. Apple's body is
// {"errorCode":4040010,"errorMessage":"..."}.
func classify(resp *http.Response, raw []byte) error {
	var env struct {
		ErrorCode    int    `json:"errorCode"`
		ErrorMessage string `json:"errorMessage"`
	}
	_ = json.Unmarshal(raw, &env)
	msg := env.ErrorMessage
	if len(msg) > 200 {
		msg = msg[:200]
	}
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		return fmt.Errorf("%w: Apple rejected the API key (check key_id, issuer_id, private_key and the bundle_id): %s", connector.ErrInvalidCredentials, msg)
	case resp.StatusCode == http.StatusNotFound:
		return fmt.Errorf("%w: %s", connector.ErrNotFound, msg)
	case resp.StatusCode == http.StatusTooManyRequests:
		after := time.Minute
		if n, err := strconv.Atoi(strings.TrimSpace(resp.Header.Get("Retry-After"))); err == nil && n > 0 {
			after = time.Duration(n) * time.Second
		}
		return connector.ErrRateLimited{RetryAfter: after}
	case resp.StatusCode >= 500:
		return fmt.Errorf("%w: Apple answered %d", connector.ErrTemporary, resp.StatusCode)
	}
	return fmt.Errorf("%w: Apple answered %d %d: %s", connector.ErrRejected, resp.StatusCode, env.ErrorCode, msg)
}

// TestConnection implements connector.ConnectionTester: it asks Apple to send
// a TEST notification, which needs a valid API key and changes nothing.
func (c *Connector) TestConnection(ctx context.Context) error {
	return c.apiPost(ctx, "/inApps/v1/notifications/test", nil, nil)
}
