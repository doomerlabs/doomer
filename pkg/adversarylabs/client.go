package adversarylabs

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"syscall"
	"time"
)

type Client struct {
	BaseURL string
	HTTP    *http.Client
	Store   ConfigStore
}

type LoginOptions struct {
	ReviewUploads bool   `json:"review_uploads"`
	Name          string `json:"name,omitempty"`
	CI            bool   `json:"ci,omitempty"`
	Team          string `json:"team,omitempty"`
}

type PasswordLoginOptions struct {
	EmailAddress string `json:"email_address"`
	Email        string `json:"email,omitempty"`
	Password     string `json:"password"`
	Name         string `json:"name,omitempty"`
	CI           bool   `json:"ci,omitempty"`
	Team         string `json:"team,omitempty"`
}

type DeviceLogin struct {
	DeviceCode              string `json:"device_code"`
	UserCode                string `json:"user_code"`
	VerificationURI         string `json:"verification_uri"`
	VerificationURIComplete string `json:"verification_uri_complete"`
	ExpiresIn               int    `json:"expires_in"`
	Interval                int    `json:"interval"`
}

type TokenResponse struct {
	Scope             string `json:"scope"`
	Token             string `json:"token"`
	ClientID          string `json:"client_id"`
	ExpiresAt         string `json:"expires_at"`
	RegistryNamespace string `json:"registry_namespace,omitempty"`
	Namespace         string `json:"namespace,omitempty"`
	Team              string `json:"team,omitempty"`
}

type BrowserLoginOptions struct {
	RedirectURI   string
	State         string
	CodeChallenge string
	Name          string
	CI            bool
	Team          string
}

func NewClient(store ConfigStore) Client {
	return Client{BaseURL: ResolveAPIURL(""), HTTP: NewHTTPClient(), Store: store}
}

func NewClientWithBaseURL(store ConfigStore, baseURL string) Client {
	return Client{BaseURL: ResolveAPIURL(baseURL), HTTP: NewHTTPClient(), Store: store}
}

func ResolveAPIURL(override string) string {
	if value := strings.TrimSpace(override); value != "" {
		return strings.TrimRight(value, "/")
	}
	if env := strings.TrimSpace(os.Getenv("DOOMER_API_URL")); env != "" {
		return strings.TrimRight(env, "/")
	}
	return strings.TrimRight(DefaultAPIURL, "/")
}

func (c Client) BeginLogin(ctx context.Context, opts LoginOptions) (DeviceLogin, error) {
	var out DeviceLogin
	if err := c.postJSON(ctx, "/v1/auth/device/code", opts, "", &out); err != nil {
		return DeviceLogin{}, err
	}
	return out, nil
}

func (c Client) LoginWithPassword(ctx context.Context, opts PasswordLoginOptions) (TokenResponse, error) {
	opts.Email = opts.EmailAddress
	var out TokenResponse
	if err := c.postJSON(ctx, "/v1/auth/login", opts, "", &out); err != nil {
		return TokenResponse{}, err
	}
	if out.Token == "" {
		return TokenResponse{}, fmt.Errorf("login response did not include a token")
	}
	return out, nil
}

func (c Client) BrowserLoginURL(opts BrowserLoginOptions) (string, error) {
	if _, err := validateBaseURL(c.BaseURL); err != nil {
		return "", err
	}
	appBase := appBaseURL(c.BaseURL)
	u, err := url.Parse(appBase + "/login")
	if err != nil {
		return "", err
	}
	q := u.Query()
	q.Set("next", opts.RedirectURI)
	q.Set("redirect_uri", opts.RedirectURI)
	q.Set("cli", "true")
	q.Set("state", opts.State)
	q.Set("code_challenge", opts.CodeChallenge)
	q.Set("code_challenge_method", "S256")
	if opts.Name != "" {
		q.Set("name", opts.Name)
	}
	if opts.CI {
		q.Set("ci", "true")
	}
	if opts.Team != "" {
		q.Set("team", opts.Team)
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func (c Client) ExchangeCode(ctx context.Context, code, verifier, redirectURI string) (TokenResponse, error) {
	var out TokenResponse
	if err := c.postJSON(ctx, "/v1/auth/cli/exchange", map[string]string{
		"code": code, "code_verifier": verifier, "redirect_uri": redirectURI,
	}, "", &out); err != nil {
		return TokenResponse{}, err
	}
	if out.Token == "" {
		return TokenResponse{}, fmt.Errorf("login response did not include a token")
	}
	return out, nil
}

func (c Client) PollToken(ctx context.Context, deviceCode string) (TokenResponse, error) {
	payload := map[string]string{"device_code": deviceCode}
	var out TokenResponse
	if err := c.postJSON(ctx, "/v1/auth/device/token", payload, "", &out); err != nil {
		return TokenResponse{}, err
	}
	if out.Token == "" {
		return TokenResponse{}, fmt.Errorf("login response did not include a token")
	}
	return out, nil
}

func appBaseURL(apiBase string) string {
	apiBase = strings.TrimRight(apiBase, "/")
	if strings.HasSuffix(apiBase, "/api") {
		return strings.TrimSuffix(apiBase, "/api")
	}
	return apiBase
}

func (c Client) Revoke(ctx context.Context, token string) error {
	return c.postJSON(ctx, "/v1/auth/revoke", map[string]string{"token": token}, token, nil)
}

func (c Client) postJSON(ctx context.Context, path string, payload any, token string, out any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return c.postJSONBytes(ctx, path, data, token, out)
}

func (c Client) postJSONBytes(ctx context.Context, path string, data []byte, token string, out any) error {
	if _, err := validateBaseURL(c.BaseURL); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+path, bytes.NewReader(data))
	if err != nil {
		return err
	}
	// This endpoint addresses immutable manifests by content hash. Repeating the
	// exact body safely resumes preparation after a lost response.
	if path == "/v1/repositories" {
		req = req.WithContext(context.WithValue(req.Context(), retryRepositoryManifestKey{}, true))
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return responseError(resp, token)
	}
	if out == nil {
		return nil
	}
	return decodeLimited(resp.Body, out)
}

func (c Client) httpClient() *http.Client {
	client := c.HTTP
	if client == nil {
		client = NewHTTPClient()
	}
	copy := *client
	transport := copy.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	copy.Transport = noticeTransport{base: transport, origin: c.BaseURL}
	return &copy
}

func validateBaseURL(value string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(value))
	if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" || u.RawQuery != "" {
		return nil, fmt.Errorf("invalid API URL")
	}
	host := u.Hostname()
	loopback := strings.EqualFold(host, "localhost") || net.ParseIP(host) != nil && net.ParseIP(host).IsLoopback()
	if u.Scheme != "https" && !(u.Scheme == "http" && loopback) {
		return nil, fmt.Errorf("API URL must use HTTPS (or loopback HTTP)")
	}
	return u, nil
}

// NewHTTPClient returns the hardened, bounded client used for API traffic.
// Callers that replace it are responsible for preserving its timeout,
// redirect, and retry policies.
func NewHTTPClient() *http.Client {
	return newHTTPClientWithTimeout(2*time.Minute, 30*time.Second)
}

// NewStreamingHTTPClient relies on the caller to bound the wait for headers
// and stream activity. Connections and TLS handshakes retain their deadlines.
func NewStreamingHTTPClient() *http.Client {
	return newHTTPClientWithTimeout(0, 0)
}

func newHTTPClientWithTimeout(timeout, responseHeaderTimeout time.Duration) *http.Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	transport := &http.Transport{Proxy: http.ProxyFromEnvironment, DialContext: dialer.DialContext, TLSHandshakeTimeout: 10 * time.Second, ResponseHeaderTimeout: responseHeaderTimeout, ExpectContinueTimeout: time.Second, IdleConnTimeout: 90 * time.Second, MaxIdleConns: 32, MaxIdleConnsPerHost: 8}
	return &http.Client{Transport: apiRetryTransport{base: transport}, Timeout: timeout, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return fmt.Errorf("too many redirects")
		}
		if len(via) > 0 {
			previous := via[len(via)-1].URL
			if previous.Scheme == "https" && req.URL.Scheme != "https" {
				return fmt.Errorf("refusing HTTPS downgrade redirect")
			}
			if !strings.EqualFold(previous.Scheme, req.URL.Scheme) || !strings.EqualFold(previous.Host, req.URL.Host) {
				return fmt.Errorf("refusing cross-origin API redirect")
			}
		}
		return nil
	}}
}

const (
	apiRetryAttempts   = 3
	apiRetryBaseDelay  = 100 * time.Millisecond
	apiRetryAfterLimit = 10 * time.Second
)

type apiRetryTransport struct {
	base   http.RoundTripper
	wait   func(context.Context, time.Duration) error
	jitter func(time.Duration) time.Duration
	now    func() time.Time
}

type retryRepositoryManifestKey struct{}

func (t apiRetryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	manifest, _ := req.Context().Value(retryRepositoryManifestKey{}).(bool)
	if req.Method != http.MethodGet && req.Method != http.MethodHead && !(manifest && req.Method == http.MethodPost && req.GetBody != nil) {
		return t.base.RoundTrip(req)
	}
	for attempt := 0; ; attempt++ {
		if attempt > 0 && req.GetBody != nil {
			body, err := req.GetBody()
			if err != nil {
				return nil, err
			}
			req = req.Clone(req.Context())
			req.Body = body
		}
		resp, err := t.base.RoundTrip(req)
		transient := retryableAPIError(err)
		retryAfter := ""
		if err == nil {
			transient = resp.StatusCode == 429 || resp.StatusCode == 502 || resp.StatusCode == 503 || resp.StatusCode == 504
			retryAfter = resp.Header.Get("Retry-After")
		}
		if !transient || attempt == apiRetryAttempts-1 {
			return resp, err
		}
		if resp != nil && resp.Body != nil {
			resp.Body.Close()
		}
		delay := t.retryDelay(attempt, retryAfter)
		wait := t.wait
		if wait == nil {
			wait = waitForAPIRetry
		}
		if err := wait(req.Context(), delay); err != nil {
			return nil, err
		}
	}
}

// Only retry transport failures that can resolve on a new connection. Invalid
// certificates, permanent DNS failures and explicit cancellation remain errors.
func retryableAPIError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) {
		return true
	}
	var networkError net.Error
	return errors.As(err, &networkError) && networkError.Timeout()
}

func (t apiRetryTransport) retryDelay(attempt int, retryAfter string) time.Duration {
	now := time.Now
	if t.now != nil {
		now = t.now
	}
	if delay, ok := apiRetryAfterDelay(retryAfter, now()); ok {
		return delay
	}
	delay := time.Duration(1<<uint(attempt)) * apiRetryBaseDelay
	jitter := t.jitter
	if jitter == nil {
		jitter = boundedAPIRetryJitter
	}
	return jitter(delay)
}

func apiRetryAfterDelay(value string, now time.Time) (time.Duration, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, false
	}
	if value[0] >= '0' && value[0] <= '9' {
		return apiRetryDeltaSeconds(value)
	}
	when, err := http.ParseTime(value)
	if err != nil {
		return 0, false
	}
	return min(max(when.Sub(now), 0), apiRetryAfterLimit), true
}

func apiRetryDeltaSeconds(value string) (time.Duration, bool) {
	limit := uint64(apiRetryAfterLimit / time.Second)
	var seconds uint64
	for i := 0; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' {
			return 0, false
		}
		if seconds < limit {
			seconds = seconds*10 + uint64(value[i]-'0')
			if seconds > limit {
				seconds = limit
			}
		}
	}
	return time.Duration(seconds) * time.Second, true
}

// boundedAPIRetryJitter returns a full-width random delay in the upper half of
// the exponential window. Entropy failure retains bounded jitter rather than
// disabling the backoff policy.
func boundedAPIRetryJitter(delay time.Duration) time.Duration {
	lower := delay / 2
	span := delay - lower
	n, err := rand.Int(rand.Reader, big.NewInt(int64(span)+1))
	if err != nil {
		return lower + span/2
	}
	return lower + time.Duration(n.Int64())
}

func waitForAPIRetry(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func decodeLimited(body io.Reader, out any) error {
	return decodeJSONAtMost(body, out, 1)
}

func decodeJSONAtMost(body io.Reader, out any, limitMiB int64) error {
	limit := limitMiB << 20
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return err
	}
	if int64(len(data)) > limit {
		return fmt.Errorf("API response exceeds %d MiB limit", limitMiB)
	}
	return json.Unmarshal(data, out)
}

func PollInterval(login DeviceLogin) time.Duration {
	if login.Interval <= 0 {
		return 5 * time.Second
	}
	return time.Duration(login.Interval) * time.Second
}

// ValidateAPIURL enforces HTTPS except for local development servers.
func ValidateAPIURL(value string) error { _, err := validateBaseURL(value); return err }

// CreateSetupGrant creates a short-lived browser permission request. It carries
// scope metadata only, never repository source or a browser login cookie.
func (c Client) CreateSetupGrant(ctx context.Context, credential string, scope any) (string, error) {
	var out struct {
		URL                        string `json:"url"`
		ActivationReporting        bool   `json:"activationReporting"`
		ActivationReportingVersion int    `json:"activationReportingVersion"`
	}
	if err := c.postJSON(ctx, "/v1/setup/grants", scope, credential, &out); err != nil {
		return "", err
	}
	if reporting, ok := scope.(interface{ SetActivationReporting(bool) }); ok {
		reporting.SetActivationReporting(out.ActivationReporting && out.ActivationReportingVersion == 2)
	}
	return out.URL, nil
}
