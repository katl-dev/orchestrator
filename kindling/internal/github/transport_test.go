package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"testing"
	"time"
)

// A repeated read must be sent conditionally and a 304 answered from the cache
// with the headers it was stored with, or pagination would stop at the first
// page. A changed resource must replace what is cached.
func TestRepeatedReadsAreConditional(t *testing.T) {
	version := map[string]int{"/repos/o/r/issues/1/comments": 1, "/page2": 1}
	var sent []string
	c := newTestClient(t, func(r *http.Request) *http.Response {
		etag := fmt.Sprintf(`"%s-%d"`, r.URL.Path, version[r.URL.Path])
		sent = append(sent, r.URL.Path+" "+r.Header.Get("If-None-Match"))
		if r.Header.Get("If-None-Match") == etag {
			return jsonResponse(http.StatusNotModified, "", http.Header{"Etag": {etag}})
		}
		h := http.Header{"Etag": {etag}}
		if r.URL.Path == "/page2" {
			return jsonResponse(200, fmt.Sprintf(`[{"id":2,"body":"two v%d"}]`, version["/page2"]), h)
		}
		h.Set("Link", `<https://api.github.com/page2>; rel="next"`)
		return jsonResponse(200, `[{"id":1,"body":"one"}]`, h)
	})
	read := func() string {
		t.Helper()
		comments, err := c.Comments(context.Background(), 1)
		if err != nil {
			t.Fatal(err)
		}
		var bodies []string
		for _, cm := range comments {
			bodies = append(bodies, cm.Body)
		}
		return fmt.Sprint(bodies)
	}

	first := read()
	second := read()
	version["/page2"] = 2
	third := read()

	if first != "[one two v1]" || second != first {
		t.Errorf("reads = %s then %s, want both [one two v1]", first, second)
	}
	if third != "[one two v2]" {
		t.Errorf("after a change read %s, want [one two v2]", third)
	}
	want := `[/repos/o/r/issues/1/comments  /page2  ` +
		`/repos/o/r/issues/1/comments "/repos/o/r/issues/1/comments-1" /page2 "/page2-1" ` +
		`/repos/o/r/issues/1/comments "/repos/o/r/issues/1/comments-1" /page2 "/page2-1"]`
	if fmt.Sprint(sent) != want {
		t.Errorf("sent %s\nwant %s", sent, want)
	}
}

// A request against a spent limit must not reach GitHub before the reset,
// while requests against other limits still go, and it goes again after.
func TestSpentLimitHoldsRequestsUntilReset(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	reset := now.Add(10 * time.Minute)
	var sent []string
	tr := newTransport(roundTrip(func(r *http.Request) *http.Response {
		sent = append(sent, r.URL.Path)
		h := http.Header{"X-Ratelimit-Remaining": {"4000"}}
		if r.URL.Path == "/graphql" && len(sent) == 1 {
			h = http.Header{"X-Ratelimit-Remaining": {"0"}, "X-Ratelimit-Reset": {strconv.FormatInt(reset.Unix(), 10)}, "X-Ratelimit-Resource": {"graphql"}}
		}
		return jsonResponse(200, `{}`, h)
	}), nil)
	tr.now = func() time.Time { return now }
	send := func(method, path string) error {
		r, _ := http.NewRequest(method, "https://api.github.com"+path, nil)
		resp, err := tr.RoundTrip(r)
		if err == nil {
			_ = resp.Body.Close()
		}
		return err
	}

	if err := send("POST", "/graphql"); err != nil {
		t.Fatal(err)
	}
	held := send("POST", "/graphql")
	other := send("GET", "/repos/o/r/issues/1")
	now = reset
	after := send("POST", "/graphql")

	var limited *ErrRateLimited
	if !errors.As(held, &limited) || limited.Resource != "graphql" || !limited.Reset.Equal(reset) {
		t.Errorf("request against the spent limit returned %v, want ErrRateLimited until the reset", held)
	}
	if other != nil || after != nil {
		t.Errorf("core request returned %v and the request after the reset %v, want both sent", other, after)
	}
	if fmt.Sprint(sent) != "[/graphql /repos/o/r/issues/1 /graphql]" {
		t.Errorf("sent %v, want the held request never sent", sent)
	}
}
