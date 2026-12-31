package github

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// maxCached bounds the conditional-request cache. Kindling reads a few
// endpoints per open issue, far fewer than this.
const maxCached = 4096

// transport sits under go-gh's own, so it sees each request with its
// Authorization header. It answers repeated GETs conditionally and holds back
// requests against a rate limit GitHub has said is spent.
//
// A 304 to an authorized conditional request does not count against the
// primary rate limit, so an unchanged resource costs nothing to read again.
type transport struct {
	next http.RoundTripper
	log  *slog.Logger
	now  func() time.Time

	mu     sync.Mutex
	cache  map[string]cached
	spent  map[string]time.Time // rate-limit resource to its reset
	logged map[string]time.Time // the reset each resource's spent limit was logged for
}

type cached struct {
	etag   string
	header http.Header
	body   []byte
}

// ErrRateLimited reports a request held back because its rate limit is spent.
type ErrRateLimited struct {
	Resource string
	Reset    time.Time
}

func (e *ErrRateLimited) Error() string {
	return fmt.Sprintf("GitHub %s rate limit spent until %s", e.Resource, e.Reset.UTC().Format(time.TimeOnly))
}

func newTransport(next http.RoundTripper, log *slog.Logger) *transport {
	if next == nil {
		next = http.DefaultTransport
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &transport{next: next, log: log, now: time.Now, cache: map[string]cached{}, spent: map[string]time.Time{}, logged: map[string]time.Time{}}
}

// resource names the rate limit a request counts against, as GitHub's
// X-RateLimit-Resource header names it.
func resource(r *http.Request) string {
	if strings.HasSuffix(r.URL.Path, "/graphql") {
		return "graphql"
	}
	if strings.Contains(r.URL.Path, "/search/") {
		return "search"
	}
	return "core"
}

func (t *transport) RoundTrip(r *http.Request) (*http.Response, error) {
	if err := r.Context().Err(); err != nil {
		if r.Body != nil {
			_ = r.Body.Close()
		}
		return nil, err
	}
	res := resource(r)
	t.mu.Lock()
	reset, spent := t.spent[res]
	if spent && !t.now().Before(reset) {
		delete(t.spent, res)
		spent = false
	}
	key := r.Header.Get("Accept") + " " + r.URL.String()
	entry, hit := t.cache[key]
	t.mu.Unlock()
	if spent {
		return nil, &ErrRateLimited{Resource: res, Reset: reset}
	}

	cacheable := r.Method == http.MethodGet
	if cacheable && hit {
		r = r.Clone(r.Context())
		r.Header.Set("If-None-Match", entry.etag)
	}
	resp, err := t.next.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	t.observeLimit(res, resp)

	switch {
	case cacheable && hit && resp.StatusCode == http.StatusNotModified:
		_ = resp.Body.Close()
		resp.StatusCode, resp.Status = http.StatusOK, "200 OK"
		resp.Header = entry.header.Clone()
		resp.Body = io.NopCloser(bytes.NewReader(entry.body))
		resp.ContentLength = int64(len(entry.body))
	case cacheable && resp.StatusCode == http.StatusOK && resp.Header.Get("ETag") != "":
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			return nil, err
		}
		resp.Body = io.NopCloser(bytes.NewReader(body))
		t.store(key, cached{etag: resp.Header.Get("ETag"), header: resp.Header.Clone(), body: body})
	}
	return resp, nil
}

func (t *transport) store(key string, c cached) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, ok := t.cache[key]; !ok && len(t.cache) >= maxCached {
		for k := range t.cache { // any entry; a dropped one is read again in full
			delete(t.cache, k)
			break
		}
	}
	t.cache[key] = c
}

// rateLimitHeader identifies the header that tells us when a spent limit
// resets. A response can indicate a limit even if its reset cannot be parsed.
func rateLimitHeader(status int, h http.Header) string {
	switch {
	case h.Get("X-RateLimit-Remaining") == "0":
		return "X-RateLimit-Reset"
	case (status == http.StatusForbidden || status == http.StatusTooManyRequests) && h.Get("Retry-After") != "":
		return "Retry-After"
	default:
		return ""
	}
}

// observeLimit records a limit the response says is spent.
func (t *transport) observeLimit(res string, resp *http.Response) {
	h := resp.Header
	if name := h.Get("X-RateLimit-Resource"); name != "" {
		res = name
	}
	var reset time.Time
	switch rateLimitHeader(resp.StatusCode, h) {
	case "X-RateLimit-Reset":
		s, err := strconv.ParseInt(h.Get("X-RateLimit-Reset"), 10, 64)
		if err != nil {
			return
		}
		reset = time.Unix(s, 0)
	case "Retry-After":
		s, err := strconv.Atoi(h.Get("Retry-After"))
		if err != nil {
			return
		}
		reset = t.now().Add(time.Duration(s) * time.Second)
	default:
		return
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	if reset.After(t.spent[res]) {
		t.spent[res] = reset
	}
	if !t.logged[res].Equal(t.spent[res]) {
		t.logged[res] = t.spent[res]
		t.log.Warn("GitHub rate limit spent; holding requests against it", "resource", res, "until", t.spent[res].UTC().Format(time.TimeOnly))
	}
}
