package github

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

var appTestKey = sync.OnceValues(func() (*rsa.PrivateKey, error) {
	return rsa.GenerateKey(rand.Reader, 2048)
})

func newAppTestClient(t *testing.T, rt roundTrip) *Client {
	t.Helper()
	key, err := appTestKey()
	if err != nil {
		t.Fatal(err)
	}
	raw := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	c, err := New("o/r", App{ID: 12, Key: raw}, rt, nil)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func installationResponse(t *testing.T, token string, expires time.Time) *http.Response {
	t.Helper()
	body, err := json.Marshal(map[string]any{"token": token, "expires_at": expires})
	if err != nil {
		t.Fatal(err)
	}
	return jsonResponse(http.StatusCreated, string(body), nil)
}

func checkJWT(t *testing.T, r *http.Request, now time.Time) {
	t.Helper()
	jwt, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	parts := strings.Split(jwt, ".")
	if !ok || len(parts) != 3 {
		t.Fatalf("%s did not receive a JWT", r.URL.Path)
	}
	decode := base64.RawURLEncoding.DecodeString
	body, err := decode(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var claims struct {
		Issuer  string `json:"iss"`
		Issued  int64  `json:"iat"`
		Expires int64  `json:"exp"`
	}
	if err := json.Unmarshal(body, &claims); err != nil {
		t.Fatal(err)
	}
	if claims.Issuer != "12" || claims.Issued != now.Add(-time.Minute).Unix() ||
		claims.Expires != now.Add(9*time.Minute).Unix() {
		t.Errorf("unexpected JWT claims: %+v", claims)
	}
	key, err := appTestKey()
	if err != nil {
		t.Fatal(err)
	}
	sig, err := decode(parts[2])
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, digest[:], sig); err != nil {
		t.Errorf("JWT signature: %v", err)
	}
}

// Reject waiting until expiry, using the control plane's five-minute window,
// and minting a token for the entire installation.
func TestAppRefreshWindow(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	var events []string
	mints := 0
	c := newAppTestClient(t, func(r *http.Request) *http.Response {
		switch r.Method + " " + r.URL.Path {
		case "GET /repos/o/r/installation":
			events = append(events, "lookup")
			checkJWT(t, r, now)
			return jsonResponse(200, `{"id":34}`, nil)
		case "POST /app/installations/34/access_tokens":
			events = append(events, "mint")
			checkJWT(t, r, now)
			var body map[string][]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(body, map[string][]string{"repositories": {"r"}}) {
				t.Fatalf("mint scope = %#v, want repository r only", body)
			}
			mints++
			return installationResponse(t, fmt.Sprint(mints), now.Add(time.Hour))
		case "GET /repos/o/r":
			events = append(events, r.Header.Get("Authorization"))
			return jsonResponse(200, `{"default_branch":"main"}`, nil)
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL)
			return nil
		}
	})
	c.auth.now = func() time.Time { return now }

	// Git uses the same token as the API.
	if token, err := c.Token(ctx); err != nil || token != "1" {
		t.Fatalf("initial token = %q, %v", token, err)
	}
	now = now.Add(49*time.Minute + 59*time.Second)
	if _, err := c.DefaultBranch(ctx); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Second)
	if _, err := c.DefaultBranch(ctx); err != nil {
		t.Fatal(err)
	}
	if want := []string{"lookup", "mint", "Bearer 1", "mint", "Bearer 2"}; !reflect.DeepEqual(events, want) {
		t.Errorf("requests = %v, want %v", events, want)
	}
}

// Reject retry without a fresh mint, a lost POST body, and unbounded retries.
func TestAppRetriesUnauthorizedOnce(t *testing.T) {
	for _, second := range []int{http.StatusOK, http.StatusUnauthorized} {
		t.Run(http.StatusText(second), func(t *testing.T) {
			var events, bodies []string
			mints := 0
			c := newAppTestClient(t, func(r *http.Request) *http.Response {
				switch r.URL.Path {
				case "/repos/o/r/installation":
					return jsonResponse(200, `{"id":34}`, nil)
				case "/app/installations/34/access_tokens":
					events = append(events, "mint")
					mints++
					return installationResponse(t, fmt.Sprint(mints), time.Now().Add(time.Hour))
				case "/graphql":
					events = append(events, r.Header.Get("Authorization"))
					if r.Method != http.MethodPost {
						t.Fatalf("GraphQL method = %s, want POST", r.Method)
					}
					body, err := io.ReadAll(r.Body)
					if err != nil {
						t.Fatal(err)
					}
					bodies = append(bodies, string(body))
					if len(bodies) == 1 || second == http.StatusUnauthorized {
						return jsonResponse(http.StatusUnauthorized, `{"message":"Bad credentials"}`, nil)
					}
					return jsonResponse(http.StatusOK, `{"data":{"viewer":{"login":"kindling[bot]"}}}`, nil)
				default:
					t.Fatalf("unexpected request %s", r.URL)
					return nil
				}
			})
			ctx := context.Background()
			if _, err := c.Token(ctx); err != nil {
				t.Fatal(err)
			}
			events = nil
			var result struct{ Viewer User }
			err := c.graphQL.DoWithContext(ctx, "query { viewer { login } }", nil, &result)
			if (err != nil) != (second == http.StatusUnauthorized) {
				t.Fatalf("GraphQL error = %v, second status = %d", err, second)
			}
			if want := []string{"Bearer 1", "mint", "Bearer 2"}; !reflect.DeepEqual(events, want) {
				t.Errorf("requests = %v, want %v", events, want)
			}
			if len(bodies) != 2 || bodies[0] == "" || bodies[0] != bodies[1] {
				t.Errorf("expected the same non-empty body in both POSTs, got %q", bodies)
			}
		})
	}
}

// Reject retrying a streaming request whose original body cannot be rebuilt.
func TestAppReturnsUnauthorizedForNonReplayableBody(t *testing.T) {
	sends := 0
	c := newAppTestClient(t, func(r *http.Request) *http.Response {
		switch r.URL.Path {
		case "/repos/o/r/installation":
			return jsonResponse(200, `{"id":34}`, nil)
		case "/app/installations/34/access_tokens", "/graphql":
			sends++
			if r.URL.Path == "/graphql" {
				return jsonResponse(http.StatusUnauthorized, `{"message":"Bad credentials"}`, nil)
			}
			return installationResponse(t, "token", time.Now().Add(time.Hour))
		default:
			t.Fatalf("unexpected request %s", r.URL)
			return nil
		}
	})
	req, err := http.NewRequest(http.MethodPost, "https://api.github.com/graphql", io.NopCloser(strings.NewReader("stream")))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.auth.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusUnauthorized || sends != 2 {
		t.Errorf("status = %d, counted %d sends, want 401 after one mint and one send", resp.StatusCode, sends)
	}
}

// Reject looking up the authenticated user or sending the JWT to /users.
func TestAppSelf(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	c := newAppTestClient(t, func(r *http.Request) *http.Response {
		switch r.URL.EscapedPath() {
		case "/app":
			checkJWT(t, r, now)
			return jsonResponse(200, `{"slug":"kindling"}`, nil)
		case "/repos/o/r/installation":
			return jsonResponse(200, `{"id":34}`, nil)
		case "/app/installations/34/access_tokens":
			return installationResponse(t, "installation-token", now.Add(time.Hour))
		case "/users/kindling%5Bbot%5D":
			if got := r.Header.Get("Authorization"); got != "Bearer installation-token" {
				t.Error("bot lookup did not receive the installation token")
			}
			return jsonResponse(200, `{"login":"kindling[bot]","id":56}`, nil)
		default:
			t.Fatalf("unexpected request %s", r.URL)
			return nil
		}
	})
	c.auth.now = func() time.Time { return now }
	got, err := c.Self(context.Background())
	if want := (Account{Login: "kindling[bot]", ID: 56}); err != nil || got != want {
		t.Fatalf("Self = %+v, %v, want %+v", got, err, want)
	}
}

// Reject attaching the installation token to an Actions log redirect.
func TestAppCredentialStaysOnAPIHost(t *testing.T) {
	c := newTestClient(t, func(r *http.Request) *http.Response {
		switch r.URL.Host {
		case "api.github.com":
			if got := r.Header.Get("Authorization"); got != "Bearer test" {
				t.Error("API request did not receive the installation token")
			}
			return jsonResponse(http.StatusFound, "", http.Header{"Location": {"https://logs.example/log"}})
		case "logs.example":
			if r.Header.Get("Authorization") != "" {
				t.Error("redirect received an Authorization header")
			}
			return jsonResponse(200, "log output", nil)
		default:
			t.Fatalf("unexpected request %s", r.URL)
			return nil
		}
	})
	if got, err := c.JobLog(context.Background(), 7); err != nil || got != "log output" {
		t.Fatalf("JobLog = %q, %v", got, err)
	}
}

// Reject checking only other-user permissions and ignoring the group.
func TestReadAppKeyPermissions(t *testing.T) {
	for _, mode := range []os.FileMode{0o600, 0o640, 0o604} {
		t.Run(fmt.Sprintf("%04o", mode), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "app.pem")
			if err := os.WriteFile(path, []byte("key data"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, mode); err != nil {
				t.Fatal(err)
			}
			got, err := ReadKey(path)
			if mode == 0o600 {
				if err != nil || string(got) != "key data" {
					t.Errorf("ReadKey = %q, %v", got, err)
				}
			} else if err == nil || got != nil {
				t.Error("ReadKey accepted a key accessible to group or others")
			}
		})
	}
}
