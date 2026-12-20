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
	"maps"
	"net/http"
	"net/url"
	"os"
	"sync"
	"time"
)

const (
	apiHost        = "api.github.com"
	requestTimeout = 30 * time.Second
	refreshWindow  = 10 * time.Minute
)

type App struct {
	ID  int64
	Key []byte
}

type Account struct {
	Login string `json:"login"`
	ID    int64  `json:"id"`
}

func (a Account) Name() string { return a.Login }

func (a Account) Email() string {
	return fmt.Sprintf("%d+%s@users.noreply.github.com", a.ID, a.Login)
}

// Self reads the App slug with a JWT and resolves its bot account with an
// installation token.
func (c *Client) Self(ctx context.Context) (Account, error) {
	var app struct{ Slug string }
	if err := c.auth.appRequest(ctx, http.MethodGet, "/app", nil, &app); err != nil {
		return Account{}, err
	}
	if app.Slug == "" {
		return Account{}, errors.New("GitHub returned no App slug")
	}
	login := app.Slug + "[bot]"
	out, err := c.api(ctx, http.MethodGet, "users/"+url.PathEscape(login), nil)
	if err != nil {
		return Account{}, err
	}
	var account Account
	if err := json.Unmarshal(out, &account); err != nil {
		return Account{}, err
	}
	if account.Login != login || account.ID <= 0 {
		return Account{}, fmt.Errorf("GitHub returned no account for %s", login)
	}
	return account, nil
}

// ReadKey checks permissions on the opened key file before reading it.
func ReadKey(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("GitHub App key %s must grant no permissions to group or others", path)
	}
	return io.ReadAll(f)
}

// Deliberate duplication: controlplane/github/app.go parses the same key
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

type appTransport struct {
	appID, repo, repositoryPath string
	key                         *rsa.PrivateKey
	now                         func() time.Time
	next                        http.RoundTripper
	raw                         *http.Client

	mu           sync.Mutex
	installation int64
	token        string
	expires      time.Time
	permissions  map[string]string
}

// Deliberate duplication: controlplane/github/app.go signs the same JWT.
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

// Token supplies the current repository-scoped token to workspace git.
func (c *Client) Token(ctx context.Context) (string, error) {
	return c.auth.installationToken(ctx, false)
}

// Permissions returns the current installation token's granted permissions.
func (c *Client) Permissions(ctx context.Context) (map[string]string, error) {
	if _, err := c.Token(ctx); err != nil {
		return nil, err
	}
	c.auth.mu.Lock()
	defer c.auth.mu.Unlock()
	return maps.Clone(c.auth.permissions), nil
}

func (a *appTransport) installationToken(ctx context.Context, force bool) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if force {
		a.token = ""
	}
	if a.token != "" && a.expires.Sub(a.now()) >= refreshWindow {
		return a.token, nil
	}
	if a.installation == 0 {
		var found struct{ ID int64 }
		if err := a.appRequest(ctx, http.MethodGet, "/repos/"+a.repositoryPath+"/installation", nil, &found); err != nil {
			return "", err
		}
		if found.ID <= 0 {
			return "", errors.New("GitHub returned no App installation ID")
		}
		a.installation = found.ID
	}
	payload, err := json.Marshal(map[string][]string{"repositories": {a.repo}})
	if err != nil {
		return "", err
	}
	var mint struct {
		Token       string
		Expires     time.Time         `json:"expires_at"`
		Permissions map[string]string `json:"permissions"`
	}
	path := fmt.Sprintf("/app/installations/%d/access_tokens", a.installation)
	// The cached token and expiry record a successful mint. If the response
	// was lost, an unused token expires on its own.
	if err := a.appRequest(ctx, http.MethodPost, path, payload, &mint); err != nil {
		return "", err
	}
	if mint.Token == "" || !mint.Expires.After(a.now()) {
		return "", errors.New("GitHub returned an unusable installation token")
	}
	a.token, a.expires, a.permissions = mint.Token, mint.Expires, mint.Permissions
	return a.token, nil
}

func (a *appTransport) appRequest(ctx context.Context, method, path string, payload []byte, result any) error {
	jwt, err := a.jwt()
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, "https://"+apiHost+path, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+jwt)
	req.Header.Set("Accept", "application/vnd.github+json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.raw.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("GitHub App %s %s: HTTP %d", method, path, resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(result)
}

func (a *appTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	signed := req.Clone(req.Context())
	// Actions log downloads can redirect to a signed URL on another host.
	if req.URL.Scheme != "https" || req.URL.Host != apiHost {
		signed.Header.Del("Authorization")
		return a.next.RoundTrip(signed)
	}
	token, err := a.installationToken(req.Context(), false)
	if err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	signed.Header.Set("Authorization", "Bearer "+token)
	resp, err := a.next.RoundTrip(signed)
	if err != nil || resp.StatusCode != http.StatusUnauthorized || (req.Body != nil && req.GetBody == nil) {
		return resp, err
	}
	_ = resp.Body.Close()

	// A 401 means GitHub refused the first request before applying it.
	token, err = a.installationToken(req.Context(), true)
	if err != nil {
		return nil, err
	}
	retry := req.Clone(req.Context())
	if req.GetBody != nil {
		retry.Body, err = req.GetBody()
		if err != nil {
			return nil, err
		}
	}
	retry.Header.Set("Authorization", "Bearer "+token)
	return a.next.RoundTrip(retry)
}
