// Package github reads the target repository as the orchestrator's GitHub App
// and receives authenticated webhook invalidations.
//
// A full resync uses ceil(open issues/50) + ceil(open PRs/50) GraphQL requests,
// with a minimum of one request per collection, plus one per additional page
// of up to 100 timeline events searched for a current label. An unchanged
// incremental pass uses two requests. Installation discovery is a separate
// REST request and token mints are separate, roughly hourly (five minutes
// before expiry when the client is active).
package github

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Client reads and writes a single repository with its App installation credentials.
// Deliberate duplication: kindling/internal/github/github.go also has a Client.
// Kindling refreshes earlier, retries a 401 and supplies tokens to workspace
// git. Revisit sharing the App machinery if a third client needs it.
type Client struct {
	baseURL, owner, repo string
	http                 *http.Client
	auth                 *appTransport
	appID                int64

	accountLookup chan struct{}
	accountSlug   string
	accountID     int64 // The App's bot account, kept once a read succeeds.

	idMu   sync.Mutex
	nodeID string // The repository's GraphQL node ID, read once.
}

const requestTimeout = 30 * time.Second

func NewClient(baseURL, repository, appID string, privateKey []byte) (*Client, error) {
	id, err := strconv.ParseInt(appID, 10, 64)
	if err != nil || id <= 0 {
		return nil, errors.New("GitHub App ID must be a positive integer")
	}
	owner, repo, auth, err := newAppTransport(baseURL, repository, appID, privateKey)
	if err != nil {
		return nil, err
	}
	return &Client{
		baseURL:       auth.baseURL,
		owner:         owner,
		repo:          repo,
		auth:          auth,
		appID:         id,
		http:          &http.Client{Timeout: requestTimeout, Transport: auth, CheckRedirect: noRedirect},
		accountLookup: make(chan struct{}, 1),
	}, nil
}

func newAppTransport(baseURL, repository, appID string, privateKey []byte) (owner, repo string, auth *appTransport, err error) {
	owner, repo, _ = strings.Cut(repository, "/")
	if owner == "" || repo == "" || strings.Contains(repo, "/") {
		return "", "", nil, errors.New("expected GitHub repository in owner/name form")
	}
	if baseURL == "" {
		baseURL = "https://api.github.com"
	}
	baseURL = strings.TrimRight(baseURL, "/")
	key, err := parsePrivateKey(privateKey)
	if err != nil {
		return "", "", nil, err
	}
	return owner, repo, &appTransport{
		baseURL:        baseURL,
		repo:           repo,
		repositoryPath: url.PathEscape(owner) + "/" + url.PathEscape(repo),
		appID:          appID,
		key:            key,
		now:            time.Now,
		refresh:        make(chan struct{}, 1),
		margin:         5 * time.Minute,
		raw:            &http.Client{Timeout: requestTimeout, CheckRedirect: noRedirect},
	}, nil
}

// Deliberate duplication: kindling/internal/github/app.go parses the same key
// formats. Revisit sharing with its JWT signer if a third App client appears.
func parsePrivateKey(raw []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(raw)
	if block != nil {
		switch block.Type {
		case "RSA PRIVATE KEY":
			if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
				return key, nil
			}
		case "PRIVATE KEY":
			parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
			if key, ok := parsed.(*rsa.PrivateKey); err == nil && ok {
				return key, nil
			}
		}
	}
	return nil, errors.New("GitHub App private key must be a PKCS#1 or PKCS#8 RSA PEM key")
}

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

type appTransport struct {
	baseURL, repo, repositoryPath, appID string
	key                                  *rsa.PrivateKey
	raw                                  *http.Client
	now                                  func() time.Time

	// permissions narrows each minted token below the installation's grant.
	// An empty map keeps the installation's permissions.
	permissions map[string]string
	// margin is how long before expiry a cached token is replaced.
	margin time.Duration

	refresh      chan struct{} // Serializes installation discovery and token minting.
	installation int64
	token        string
	expires      time.Time

	mu       sync.Mutex
	resumeAt time.Time
}

// Deliberate duplication: kindling/internal/github/app.go signs the same JWT.
// Revisit sharing the key parsing and signer if a third App client appears.
func (a *appTransport) jwt() (string, error) {
	now := a.now()
	claims, err := json.Marshal(struct {
		Issuer  string `json:"iss"`
		Issued  int64  `json:"iat"`
		Expires int64  `json:"exp"`
	}{a.appID, now.Add(-time.Minute).Unix(), now.Add(9 * time.Minute).Unix()})
	if err != nil {
		return "", err
	}
	encode := base64.RawURLEncoding.EncodeToString
	unsigned := encode([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + encode(claims)
	digest := sha256.Sum256([]byte(unsigned))
	signature, err := rsa.SignPKCS1v15(rand.Reader, a.key, crypto.SHA256, digest[:])
	if err != nil {
		return "", err
	}
	return unsigned + "." + encode(signature), nil
}

// installationToken returns a cached token while it has more than margin
// left, and its expiry.
func (a *appTransport) installationToken(ctx context.Context) (string, time.Time, error) {
	select {
	case a.refresh <- struct{}{}:
		defer func() { <-a.refresh }()
	case <-ctx.Done():
		return "", time.Time{}, ctx.Err()
	}
	if err := a.limited(); err != nil {
		return "", time.Time{}, err
	}
	if a.token != "" && a.now().Before(a.expires.Add(-a.margin)) {
		return a.token, a.expires, nil
	}
	jwt, err := a.jwt()
	if err != nil {
		return "", time.Time{}, err
	}
	if a.installation == 0 {
		var found struct{ ID int64 }
		if err := a.appRequest(ctx, http.MethodGet, "/repos/"+a.repositoryPath+"/installation", jwt, nil, &found); err != nil {
			return "", time.Time{}, err
		}
		if found.ID <= 0 {
			return "", time.Time{}, errors.New("GitHub returned no App installation ID")
		}
		a.installation = found.ID
	}
	body := map[string]any{"repositories": []string{a.repo}}
	if len(a.permissions) != 0 {
		body["permissions"] = a.permissions
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return "", time.Time{}, err
	}
	var mint struct {
		Token   string
		Expires time.Time `json:"expires_at"`
	}
	path := fmt.Sprintf("/app/installations/%d/access_tokens", a.installation)
	// A lost response can leave an unused token, which expires on its own.
	// Successful mints are detected by the cached token and its expiry.
	if err := a.appRequest(ctx, http.MethodPost, path, jwt, payload, &mint); err != nil {
		return "", time.Time{}, err
	}
	if mint.Token == "" || !a.now().Before(mint.Expires) {
		return "", time.Time{}, errors.New("GitHub returned an unusable installation token")
	}
	a.token, a.expires = mint.Token, mint.Expires
	return a.token, a.expires, nil
}

func (a *appTransport) appRequest(ctx context.Context, method, path, jwt string, payload []byte, result any) error {
	req, err := http.NewRequestWithContext(ctx, method, a.baseURL+path, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+jwt)
	req.Header.Set("Accept", "application/vnd.github+json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	response, err := a.raw.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()
	if err := a.responseError(response); err != nil {
		return fmt.Errorf("GitHub App %s %s: %w", method, path, err)
	}
	return json.NewDecoder(response.Body).Decode(result)
}

func (a *appTransport) readApp(ctx context.Context, result any) error {
	if err := a.limited(); err != nil {
		return err
	}
	jwt, err := a.jwt()
	if err != nil {
		return err
	}
	return a.appRequest(ctx, http.MethodGet, "/app", jwt, nil, result)
}

func (a *appTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	token, _, err := a.installationToken(req.Context())
	if err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	signed := req.Clone(req.Context())
	signed.Header.Set("Authorization", "Bearer "+token)
	return http.DefaultTransport.RoundTrip(signed)
}

type rateLimitError struct{ until time.Time }

func (e *rateLimitError) Error() string {
	return "GitHub rate limit reached until " + e.until.Format(time.RFC3339)
}

func (a *appTransport) limited() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.now().Before(a.resumeAt) {
		return &rateLimitError{until: a.resumeAt}
	}
	return nil
}

func (a *appTransport) limit(header http.Header) error {
	now := a.now()
	var until time.Time
	if seconds, err := strconv.ParseInt(header.Get("Retry-After"), 10, 32); err == nil {
		until = now.Add(time.Duration(seconds) * time.Second)
	} else if retry, err := http.ParseTime(header.Get("Retry-After")); err == nil {
		until = retry
	}
	if header.Get("X-RateLimit-Remaining") == "0" {
		if epoch, err := strconv.ParseInt(header.Get("X-RateLimit-Reset"), 10, 64); err == nil && time.Unix(epoch, 0).After(until) {
			until = time.Unix(epoch, 0)
		}
	}
	if !until.After(now) {
		until = now.Add(time.Minute)
	}
	a.mu.Lock()
	if until.After(a.resumeAt) {
		a.resumeAt = until
	}
	resumeAt := a.resumeAt
	a.mu.Unlock()
	return &rateLimitError{until: resumeAt}
}

// StatusError reports a GitHub HTTP refusal or failure.
type StatusError struct {
	Status  int
	Message string
}

func (e *StatusError) Error() string { return fmt.Sprintf("HTTP %d", e.Status) }

// WriteRefused reports a definitive HTTP refusal. Rate limits, conflicts and
// uncertain responses can instead be retried by observation.
func WriteRefused(err error) bool {
	var status *StatusError
	if !errors.As(err, &status) {
		return false
	}
	switch status.Status {
	case http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound, http.StatusGone, http.StatusUnprocessableEntity:
		return true
	default:
		return false
	}
}

func (a *appTransport) responseError(response *http.Response) error {
	if response.Header.Get("Retry-After") != "" {
		return a.limit(response.Header)
	}
	if response.StatusCode >= 200 && response.StatusCode < 300 {
		return nil
	}
	if (response.StatusCode == http.StatusForbidden || response.StatusCode == http.StatusTooManyRequests) &&
		response.Header.Get("X-RateLimit-Remaining") == "0" {
		return a.limit(response.Header)
	}
	status := &StatusError{Status: response.StatusCode}
	const errorBodyLimit = 64 << 10
	body, err := io.ReadAll(io.LimitReader(response.Body, errorBodyLimit))
	if err == nil {
		status.Message = errorMessage(body)
	}
	return status
}

func errorMessage(body []byte) string {
	var result struct {
		Message string
		Errors  json.RawMessage
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return ""
	}
	var messages []string
	if result.Message != "" {
		messages = append(messages, result.Message)
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(result.Errors, &entries); err == nil {
		for _, entry := range entries {
			var message string
			if err := json.Unmarshal(entry, &message); err != nil {
				var detail struct{ Message string }
				if err := json.Unmarshal(entry, &detail); err == nil {
					message = detail.Message
				}
			}
			if message != "" {
				messages = append(messages, message)
			}
		}
	}
	return strings.Join(messages, "\n")
}
