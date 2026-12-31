package github

import (
	"bufio"
	"bytes"
	"context"
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

type fakeQuery struct {
	Query     string
	Variables struct {
		Owner, Repo   string
		After, Before *string
		States        []string
		Input         json.RawMessage
		Number        int
		Branch        string
		Path          string
		Expression    string
	}
}

type fakeAPI struct {
	*Client
	now                         time.Time
	calls, installations, mints int
	permissions                 map[string]string // From the latest mint.
	privateKey                  []byte
	issuer                      string
	ref                         func(http.ResponseWriter, *http.Request)
	rest                        func(http.ResponseWriter, *http.Request)
}

func fakeGitHub(t *testing.T, pkcs8 bool, graphql func(http.ResponseWriter, fakeQuery)) *fakeAPI {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	encoded := &pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}
	if pkcs8 {
		encoded.Type = "PRIVATE KEY"
		encoded.Bytes, err = x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			t.Fatal(err)
		}
	}
	fake := &fakeAPI{now: time.Date(2026, 7, 2, 12, 0, 0, 0, time.UTC), issuer: "42"}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r/installation":
			fake.installations++
			if r.Method != http.MethodGet {
				t.Errorf("installation method = %q", r.Method)
			}
			verifyJWT(t, r, &key.PublicKey, fake.now, fake.issuer)
			reply(t, w, map[string]int{"id": 123})
		case "/app/installations/123/access_tokens":
			fake.mints++
			if r.Method != http.MethodPost {
				t.Errorf("token mint method = %q", r.Method)
			}
			verifyJWT(t, r, &key.PublicKey, fake.now, fake.issuer)
			var payload struct {
				Repositories []string
				Permissions  map[string]string
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || !slices.Equal(payload.Repositories, []string{"r"}) {
				t.Errorf("mint repositories = %v, decode error = %v", payload.Repositories, err)
			}
			fake.permissions = payload.Permissions
			reply(t, w, map[string]any{"token": fmt.Sprintf("token-%d", fake.mints), "expires_at": fake.now.Add(time.Hour)})
		case "/repos/o/r/git/ref/heads/wi/1":
			if want := fmt.Sprintf("Bearer token-%d", fake.mints); r.Header.Get("Authorization") != want {
				t.Errorf("ref Authorization = %q, want %q", r.Header.Get("Authorization"), want)
			}
			fake.ref(w, r)
		case "/graphql":
			fake.calls++
			if want := fmt.Sprintf("Bearer token-%d", fake.mints); r.Header.Get("Authorization") != want {
				t.Errorf("GraphQL Authorization = %q, want %q", r.Header.Get("Authorization"), want)
			}
			var req fakeQuery
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode GraphQL request: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if req.Variables.Owner != "o" || req.Variables.Repo != "r" {
				t.Errorf("GraphQL repository = %s/%s", req.Variables.Owner, req.Variables.Repo)
			}
			graphql(w, req)
		default:
			if fake.rest != nil {
				fake.rest(w, r)
				return
			}
			t.Errorf("unexpected GitHub path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	fake.privateKey = pem.EncodeToMemory(encoded)
	fake.Client, err = NewClient(server.URL, "o/r", "42", fake.privateKey)
	if err != nil {
		t.Fatal(err)
	}
	fake.auth.now = func() time.Time { return fake.now }
	return fake
}

func verifyJWT(t *testing.T, request *http.Request, public *rsa.PublicKey, now time.Time, issuer string) {
	t.Helper()
	parts := strings.Split(strings.TrimPrefix(request.Header.Get("Authorization"), "Bearer "), ".")
	if len(parts) != 3 {
		t.Error("expected a signed App JWT")
		return
	}
	decode := base64.RawURLEncoding.DecodeString
	header, headerErr := decode(parts[0])
	payload, payloadErr := decode(parts[1])
	sig, signatureErr := decode(parts[2])
	if headerErr != nil || payloadErr != nil || signatureErr != nil {
		t.Error("JWT contains invalid base64url")
		return
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(public, crypto.SHA256, digest[:], sig); err != nil {
		t.Errorf("JWT verification: %v", err)
	}
	var algorithm struct{ Alg string }
	if err := json.Unmarshal(header, &algorithm); err != nil || algorithm.Alg != "RS256" {
		t.Errorf("JWT algorithm = %q, decode error = %v", algorithm.Alg, err)
	}
	var claims struct {
		Iss      string
		Iat, Exp int64
	}
	if err := json.Unmarshal(payload, &claims); err != nil || claims.Iss != issuer ||
		claims.Iat != now.Add(-time.Minute).Unix() || claims.Exp != now.Add(9*time.Minute).Unix() {
		t.Errorf("JWT claims = %+v, decode error = %v", claims, err)
	}
}

func reply(t *testing.T, w http.ResponseWriter, value any) {
	t.Helper()
	if err := json.NewEncoder(w).Encode(value); err != nil {
		t.Errorf("encode fake response: %v", err)
	}
}

func repositoryReply(t *testing.T, w http.ResponseWriter, field string, value any) {
	t.Helper()
	reply(t, w, map[string]any{"data": map[string]any{"repository": map[string]any{field: value}}})
}

func TestInstallationToken(t *testing.T) {
	// Detect a mint for every request and use of a token past its refresh time.
	for _, pkcs8 := range []bool{false, true} {
		t.Run(fmt.Sprintf("PKCS8=%t", pkcs8), func(t *testing.T) {
			fake := fakeGitHub(t, pkcs8, func(w http.ResponseWriter, _ fakeQuery) {
				repositoryReply(t, w, "pullRequest", map[string]any{"number": 1})
			})
			fetch := func() {
				t.Helper()
				if _, err := NewCache(fake.Client, nil, nil).PR(t.Context(), 1); err != nil {
					t.Fatal(err)
				}
			}
			fetch()
			fake.now = fake.now.Add(54 * time.Minute)
			fetch()
			if fake.mints != 1 || fake.installations != 1 {
				t.Fatalf("repeated read used %d mints and %d installation lookups", fake.mints, fake.installations)
			}
			fake.now = fake.now.Add(time.Minute)
			fetch()
			if fake.mints != 2 || fake.installations != 1 || fake.calls != 3 {
				t.Fatalf("refresh used %d mints, %d installation lookups and %d GraphQL queries",
					fake.mints, fake.installations, fake.calls)
			}
		})
	}
}

func TestResyncBudgetAndAttribution(t *testing.T) {
	// Reject one query per issue, first-event attribution, and conflating the
	// title editor, body editor and author.
	var overflow, removeIssue bool
	base := time.Date(2026, 7, 2, 9, 0, 0, 0, time.UTC)
	user := func(id int) map[string]any { return map[string]any{"__typename": "User", "databaseId": id} }
	labeled := func(label string, actor any, at time.Time) map[string]any {
		return map[string]any{"label": map[string]any{"name": label}, "actor": actor, "createdAt": at}
	}
	latest := base.Add(time.Hour)
	fake := fakeGitHub(t, false, func(w http.ResponseWriter, req fakeQuery) {
		if strings.HasPrefix(req.Query, "query History(") {
			if !overflow || req.Variables.Before == nil || *req.Variables.Before != "old" || req.Variables.Number != 1 {
				t.Errorf("unexpected history request: %+v", req.Variables)
			}
			repositoryReply(t, w, "issue", map[string]any{"timelineItems": map[string]any{
				"nodes":      []any{labeled("old", user(7), base)},
				"totalCount": 101,
			}})
			return
		}
		field, total := "issues", 120
		if strings.HasPrefix(req.Query, "query PRs(") {
			field, total = "pullRequests", 30
		} else if removeIssue {
			total--
		}
		if !strings.Contains(req.Query, "first: 50") || !strings.Contains(req.Query, "field: UPDATED_AT, direction: DESC") {
			t.Error("collection query does not use ordered pages of 50")
		}
		if !slices.Contains(req.Variables.States, "OPEN") {
			t.Error("query omits open items")
		}
		start := 0
		if req.Variables.After != nil {
			start, _ = strconv.Atoi(*req.Variables.After)
		}
		stop := min(start+50, total)
		nodes := make([]map[string]any, 0, stop-start)
		for i := start; i < stop; i++ {
			node := map[string]any{"number": i + 1, "state": "OPEN", "updatedAt": latest.Add(-time.Duration(i) * time.Second)}
			if field == "issues" {
				node["issueFieldValues"] = map[string]any{"nodes": []any{}}
			}
			if field == "issues" && i == 0 {
				node["author"], node["createdAt"] = user(1), base
				node["editor"], node["lastEditedAt"] = map[string]any{"__typename": "Bot", "databaseId": 3}, base.Add(2*time.Minute)
				title := map[string]any{"actor": user(2), "createdAt": base.Add(time.Minute)}
				node["titleHistory"] = map[string]any{"nodes": []any{title}}
				labels := []any{map[string]string{"name": "ready"}, map[string]string{"name": "deleted-actor"}}
				timeline := []any{
					labeled("ready", user(1), base),
					labeled("ready", user(4), latest),
					labeled("deleted-actor", nil, latest),
				}
				history := map[string]any{"totalCount": len(timeline), "nodes": timeline}
				if overflow {
					labels = append(labels, map[string]string{"name": "old"})
					for range 97 {
						timeline = append([]any{labeled("removed", user(9), base)}, timeline...)
					}
					history["totalCount"], history["nodes"] = 101, timeline
					history["pageInfo"] = map[string]any{"hasPreviousPage": true, "startCursor": "old"}
				}
				node["labels"] = map[string]any{"nodes": labels}
				node["timelineItems"] = history
			}
			nodes = append(nodes, node)
		}
		repositoryReply(t, w, field, map[string]any{
			"nodes":    nodes,
			"pageInfo": map[string]any{"hasNextPage": stop < total, "endCursor": strconv.Itoa(stop)},
		})
	})

	var requeues []int
	cache := NewCache(fake.Client, func(n int) { requeues = append(requeues, n) }, nil)
	resync := func(full bool, want int) {
		t.Helper()
		before := fake.calls
		if err := cache.resync(t.Context(), full); err != nil {
			t.Fatal(err)
		}
		if calls := fake.calls - before; calls != want {
			t.Fatalf("resync (full=%t) used %d queries, want %d", full, calls, want)
		}
	}
	resync(true, 4)
	if len(cache.OpenIssues()) != 120 || len(cache.OpenPRs()) != 30 || len(requeues) != 120 {
		t.Fatal("full resync did not populate both collections and requeue new issues")
	}
	resync(false, 2)
	if len(requeues) != 120 {
		t.Fatal("unchanged incremental pass requeued issues")
	}
	overflow = true
	resync(true, 5)
	if len(requeues) != 121 || requeues[120] != 1 {
		t.Fatal("resync did not requeue exactly the changed issue")
	}
	issue, err := cache.Issue(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if issue.Author.ID != 1 || !issue.CreatedAt.Equal(base) ||
		issue.TitleEdit.Actor.ID != 2 || !issue.TitleEdit.At.Equal(base.Add(time.Minute)) ||
		issue.BodyEdit.Actor != (Actor{ID: 3, Bot: true}) || !issue.BodyEdit.At.Equal(base.Add(2*time.Minute)) {
		t.Errorf("issue authorship: %+v", issue)
	}
	if ready := issue.Labels["ready"]; ready.Actor.ID != 4 || !ready.At.Equal(latest) {
		t.Errorf("current readiness label attribution = %+v", ready)
	}
	if deleted := issue.Labels["deleted-actor"]; deleted.Actor.ID != 0 || !deleted.At.Equal(latest) {
		t.Errorf("deleted actor attribution = %+v", deleted)
	}
	if old := issue.Labels["old"]; old.Actor.ID != 7 || !old.At.Equal(base) {
		t.Errorf("older label attribution = %+v", old)
	}
	removeIssue = true
	resync(true, 5)
	if len(cache.OpenIssues()) != 119 || !slices.Equal(requeues[121:], []int{120}) {
		t.Fatal("full resync did not drop and requeue the missing issue")
	}
}

const issueDelivery = `{"repository":{"full_name":"o/r"},"issue":{"number":42}}`

func webhookRequest(h http.Handler, event, guid, body, signature string) int {
	req := httptest.NewRequest(http.MethodPost, "/webhook", bytes.NewBufferString(body))
	req.Header.Set("X-GitHub-Event", event)
	req.Header.Set("X-GitHub-Delivery", guid)
	req.Header.Set("X-Hub-Signature-256", signature)
	legacy := hmac.New(sha1.New, []byte("secret"))
	_, _ = legacy.Write([]byte(body))
	req.Header.Set("X-Hub-Signature", "sha1="+hex.EncodeToString(legacy.Sum(nil)))
	recorder := httptest.NewRecorder()
	h.ServeHTTP(recorder, req)
	return recorder.Code
}

func webhookSignature(secret, body string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(body))
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func TestDuplicateWebhook(t *testing.T) {
	// Replay the GUID after refreshing the cache. This detects duplicate stale
	// marks even if controller queue deduplication hides a second enqueue.
	fake := fakeGitHub(t, false, func(w http.ResponseWriter, req fakeQuery) {
		repositoryReply(t, w, "issue", map[string]any{"number": req.Variables.Number, "state": "OPEN", "issueFieldValues": map[string]any{"nodes": []any{}}})
	})
	var queued []int
	cache := NewCache(fake.Client, func(n int) { queued = append(queued, n) }, nil)
	handler := NewWebhook(cache, "secret", WebhookCallbacks{})
	fetch := func(wantCalls int) {
		t.Helper()
		if _, err := cache.Issue(t.Context(), 42); err != nil {
			t.Fatal(err)
		}
		if fake.calls != wantCalls {
			t.Fatalf("GraphQL calls = %d, want %d", fake.calls, wantCalls)
		}
	}
	send := func(guid string) {
		t.Helper()
		if code := webhookRequest(handler, "issues", guid, issueDelivery, webhookSignature("secret", issueDelivery)); code != http.StatusOK {
			t.Fatalf("webhook = %d, want 200", code)
		}
	}
	fetch(1)
	send("G")
	fetch(2)
	send("G")
	fetch(2)
	if !slices.Equal(queued, []int{42}) {
		t.Fatalf("requeued %v, want [42]", queued)
	}
	// GitHub can send the same body with a fresh GUID.
	send("another")
	fetch(3)
	if !slices.Equal(queued, []int{42, 42}) {
		t.Fatalf("same body on a fresh delivery requeued %v", queued)
	}
}

func TestWebhookSignatures(t *testing.T) {
	// A forged delivery must neither trigger a requeue nor reserve the GUID.
	for name, signature := range map[string]string{
		"missing":               "",
		"sha1-in-sha256-header": "sha1=legacy",
		"wrong secret":          webhookSignature("other", issueDelivery),
	} {
		t.Run(name, func(t *testing.T) {
			var queued []int
			cache := NewCache(&Client{owner: "o", repo: "r"}, func(n int) { queued = append(queued, n) }, nil)
			handler := NewWebhook(cache, "secret", WebhookCallbacks{})
			if code := webhookRequest(handler, "issues", "G", issueDelivery, signature); code != http.StatusUnauthorized || len(queued) != 0 {
				t.Fatalf("forged webhook = %d, requeues = %v", code, queued)
			}
			if code := webhookRequest(handler, "issues", "G", issueDelivery, webhookSignature("secret", issueDelivery)); code != http.StatusOK ||
				!slices.Equal(queued, []int{42}) {
				t.Fatalf("genuine webhook = %d, requeues = %v", code, queued)
			}
		})
	}
}

func TestWebhookBodyLimits(t *testing.T) {
	// Reject deadlines that leave a body read blocked, admission that waits for
	// capacity, and slots that stay occupied after success or a read error.
	const deadline = 250 * time.Millisecond
	queued := make(chan int, 8)
	cache := NewCache(&Client{owner: "o", repo: "r"}, func(n int) { queued <- n }, nil)
	server := httptest.NewServer(newWebhook(cache, "secret", WebhookCallbacks{}, deadline, 2))
	t.Cleanup(server.Close)

	readStatus := func(reader *bufio.Reader, want int) {
		t.Helper()
		response, err := http.ReadResponse(reader, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = response.Body.Close() }()
		if response.StatusCode != want {
			t.Fatalf("webhook status = %d, want %d", response.StatusCode, want)
		}
	}
	openDelivery := func(guid, signature string, wait time.Duration, expectContinue bool) *bufio.Reader {
		t.Helper()
		addr := server.Listener.Addr().String()
		conn, err := net.DialTimeout("tcp", addr, wait)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		if err := conn.SetDeadline(time.Now().Add(wait)); err != nil {
			t.Fatal(err)
		}
		expect := ""
		if expectContinue {
			expect = "Expect: 100-continue\r\n"
		}
		if _, err := fmt.Fprintf(conn, "POST /webhook HTTP/1.1\r\nHost: %s\r\nContent-Length: %d\r\n"+
			"X-GitHub-Event: issues\r\nX-GitHub-Delivery: %s\r\nX-Hub-Signature-256: %s\r\n%s\r\n",
			addr, len(issueDelivery), guid, signature, expect); err != nil {
			t.Fatal(err)
		}
		reader := bufio.NewReader(conn)
		if expectContinue {
			// The interim response confirms the handler has started reading the body.
			readStatus(reader, http.StatusContinue)
		}
		return reader
	}
	checkClosed := func(reader *bufio.Reader) {
		t.Helper()
		if _, err := reader.ReadByte(); err != io.EOF {
			t.Fatalf("read after webhook rejection = %v, want EOF", err)
		}
	}
	checkRequeue := func() {
		t.Helper()
		select {
		case number := <-queued:
			if number != 42 {
				t.Fatalf("requeued %d, want 42", number)
			}
		default:
			t.Fatal("signed webhook did not requeue issue 42")
		}
	}

	unsigned := openDelivery("unsigned", "", deadline/2, false)
	readStatus(unsigned, http.StatusUnauthorized)
	checkClosed(unsigned)

	signature := webhookSignature("secret", issueDelivery)
	first := openDelivery("first", signature, 5*deadline, true)
	sendSignedIssue(t, server, "while-stalled", issueDelivery)
	checkRequeue()
	second := openDelivery("second", signature, 5*deadline, true)
	refused := openDelivery("over-limit", signature, deadline/2, false)
	readStatus(refused, http.StatusServiceUnavailable)
	checkClosed(refused)

	for _, reader := range []*bufio.Reader{first, second} {
		readStatus(reader, http.StatusBadRequest)
		checkClosed(reader)
	}
	stalled := openDelivery("without-expect", signature, 5*deadline, false)
	readStatus(stalled, http.StatusBadRequest)
	checkClosed(stalled)
	if len(queued) != 0 {
		t.Fatal("a rejected webhook requeued an issue")
	}
	sendSignedIssue(t, server, "after-timeout", issueDelivery)
	checkRequeue()
}

func TestWebhookAcceptsLargestPayload(t *testing.T) {
	// Reject a body size cap that excludes a full-size signed GitHub delivery.
	cache := NewCache(&Client{owner: "o", repo: "r"}, nil, nil)
	server := httptest.NewServer(NewWebhook(cache, "secret", WebhookCallbacks{}))
	t.Cleanup(server.Close)
	body := issueDelivery + strings.Repeat(" ", maxWebhookBytes-len(issueDelivery))
	sendSignedIssue(t, server, "largest", body)
}

func sendSignedIssue(t *testing.T, server *httptest.Server, guid, body string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/webhook", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("X-GitHub-Event", "issues")
	request.Header.Set("X-GitHub-Delivery", guid)
	request.Header.Set("X-Hub-Signature-256", webhookSignature("secret", body))
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("signed webhook status = %d, want 200", response.StatusCode)
	}
}

func TestWebhookRoutesRepositoryEvents(t *testing.T) {
	// Reject routing by the top-level issue number alone and requiring a PR
	// number on a merge-group delivery, which provides its synthetic ref.
	fake := fakeGitHub(t, false, func(w http.ResponseWriter, req fakeQuery) {
		repositoryReply(t, w, "pullRequest", map[string]any{"number": req.Variables.Number, "state": "OPEN"})
	})
	var issues []int
	var changes int
	cache := NewCache(fake.Client, func(n int) { issues = append(issues, n) }, nil)
	var branches []string
	handler := NewWebhook(cache, "secret", WebhookCallbacks{PRChanged: func() { changes++ }, BranchPushed: func(branch string) { branches = append(branches, branch) }})
	deliver := func(event, body string) {
		t.Helper()
		if code := webhookRequest(handler, event, event, body, webhookSignature("secret", body)); code != http.StatusOK {
			t.Fatalf("%s webhook = %d, want 200", event, code)
		}
	}
	readPR := func(wantCalls int) {
		t.Helper()
		if _, err := cache.PR(t.Context(), 24); err != nil || fake.calls != wantCalls {
			t.Fatalf("PR read after %d GitHub calls, want %d, error %v", fake.calls, wantCalls, err)
		}
	}
	deliver("ping", "{}")
	deliver("issues", `{"repository":{"full_name":"other/repo"},"issue":{"number":42}}`)
	deliver("sub_issues", `{"repository":{"full_name":"o/r"},"parent_issue":{"number":5},"sub_issue":{"number":6}}`)
	deliver("issue_dependencies", `{"repository":{"full_name":"o/r"},"blocked_issue":{"number":6},"blocking_issue":{"number":5}}`)
	if !slices.Equal(issues, []int{5, 6, 6, 5}) {
		t.Fatalf("issue requeues = %v", issues)
	}
	readPR(1)
	deliver("check_suite", `{"repository":{"full_name":"o/r"},"check_suite":{"pull_requests":[{"number":24}]}}`)
	readPR(2)
	deliver("merge_group", `{"repository":{"full_name":"o/r"},"merge_group":{"head_ref":"refs/heads/gh-readonly-queue/main/pr-24-abc"}}`)
	readPR(3)
	if changes != 2 {
		t.Fatalf("measures wakeups = %d, want 2", changes)
	}
	// A push to an attempt ref is no branch move. A push to a branch
	// invalidates open snapshots and wakes the controller.
	deliver("push", `{"repository":{"full_name":"o/r"},"ref":"refs/katl/attempts/1/abc"}`)
	readPR(3)
	branchPush := `{"repository":{"full_name":"o/r"},"ref":"refs/heads/work/1"}`
	if code := webhookRequest(handler, "push", "branch-push", branchPush, webhookSignature("secret", branchPush)); code != http.StatusOK {
		t.Fatalf("branch push webhook = %d, want 200", code)
	}
	readPR(4)
	if !slices.Equal(branches, []string{"work/1"}) {
		t.Fatalf("branch pushes = %v, want only work/1", branches)
	}
	if changes != 3 {
		t.Fatalf("measures wakeups = %d after pushes, want 3", changes)
	}
}

func TestRateLimitStopsResyncAndReads(t *testing.T) {
	// A 200 response carrying a GraphQL rate error must stop the pass before
	// it changes the cache. A controller read during the pause fails fast.
	for _, refusal := range []string{"primary", "secondary", "graphql"} {
		t.Run(refusal, func(t *testing.T) {
			base := time.Date(2026, 7, 2, 12, 0, 0, 0, time.UTC)
			resume := base.Add(12 * time.Minute)
			refuse := true
			fake := fakeGitHub(t, false, func(w http.ResponseWriter, req fakeQuery) {
				if !refuse {
					repositoryReply(t, w, "issue", map[string]any{"number": req.Variables.Number, "issueFieldValues": map[string]any{"nodes": []any{}}})
					return
				}
				if refusal == "secondary" {
					w.Header().Set("Retry-After", "720")
					w.WriteHeader(http.StatusTooManyRequests)
					return
				}
				w.Header().Set("X-RateLimit-Remaining", "0")
				w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(resume.Unix(), 10))
				if refusal == "primary" {
					w.WriteHeader(http.StatusForbidden)
				} else {
					reply(t, w, map[string]any{"errors": []any{map[string]string{"type": "RATE_LIMITED"}}})
				}
			})
			cache := NewCache(fake.Client, nil, nil)
			var limit *rateLimitError
			if err := cache.resync(t.Context(), true); !errors.As(err, &limit) || !limit.until.Equal(resume) {
				t.Fatalf("resync error = %v, want rate limit until %s", err, resume)
			}
			if _, err := cache.Issue(t.Context(), 42); !errors.As(err, &limit) || fake.calls != 1 {
				t.Fatalf("read while limited = %v after %d GraphQL requests", err, fake.calls)
			}
			fake.now, refuse = resume, false
			if _, err := cache.Issue(t.Context(), 42); err != nil || fake.calls != 2 {
				t.Fatalf("read after reset = %v after %d GraphQL requests", err, fake.calls)
			}
		})
	}
}

// The admission rule compares a pull request's author and text with the
// control plane's record, so the snapshot must carry them.
func TestPRSnapshotCarriesAuthorAndText(t *testing.T) {
	fake := fakeGitHub(t, false, func(w http.ResponseWriter, req fakeQuery) {
		for _, field := range []string{" title body", "author { __typename", "mergeCommit { oid }"} {
			if !strings.Contains(req.Query, field) {
				t.Errorf("PR query does not read %q", field)
			}
		}
		repositoryReply(t, w, "pullRequest", map[string]any{
			"number":      1,
			"title":       "Add it",
			"body":        "Closes #1",
			"author":      map[string]any{"__typename": "Bot", "databaseId": 99},
			"mergeCommit": map[string]any{"oid": "squash"},
		})
	})
	pr, err := NewCache(fake.Client, nil, nil).PR(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if pr.Title != "Add it" || pr.Body != "Closes #1" || pr.Author != (Actor{ID: 99, Bot: true}) || pr.MergeOID != "squash" {
		t.Errorf("snapshot = %+v", pr)
	}
}

// A decision that reads an issue now must not hide the change from resync,
// which requeues an issue whose snapshot differs from the one it holds. That
// is how a missed webhook is recovered.
func TestRefreshLeavesTheChangeForResync(t *testing.T) {
	body := "ready"
	node := func() map[string]any {
		return map[string]any{
			"number":           1,
			"state":            "OPEN",
			"body":             body,
			"updatedAt":        time.Date(2026, 7, 2, 9, 0, 0, 0, time.UTC),
			"issueFieldValues": map[string]any{"nodes": []any{}},
		}
	}
	fake := fakeGitHub(t, false, func(w http.ResponseWriter, req fakeQuery) {
		switch {
		case strings.HasPrefix(req.Query, "query Issue("):
			repositoryReply(t, w, "issue", node())
		case strings.HasPrefix(req.Query, "query Issues("):
			repositoryReply(t, w, "issues", map[string]any{"nodes": []any{node()}, "pageInfo": map[string]any{}})
		default:
			repositoryReply(t, w, "pullRequests", map[string]any{"nodes": []any{}, "pageInfo": map[string]any{}})
		}
	})
	var requeues []int
	cache := NewCache(fake.Client, func(n int) { requeues = append(requeues, n) }, nil)
	if err := cache.resync(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	body = "edited by an outsider"
	issue, err := cache.RefreshIssue(t.Context(), 1)
	if err != nil || issue.Body != body {
		t.Fatalf("RefreshIssue = %q, %v; want the current body", issue.Body, err)
	}
	if err := cache.resync(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	if len(requeues) != 2 {
		t.Fatalf("requeues = %v; resync did not see the change the refresh read", requeues)
	}
}

// Reject snapshots that lose the close reason or stop at the first page of
// blockers, which can hide an unfinished dependency from admission.
func TestIssueSnapshotKeepsCloseReasonAndAllBlockers(t *testing.T) {
	blocker := func(n int) map[string]any {
		return map[string]any{"number": n, "repository": map[string]string{"nameWithOwner": "o/r"}}
	}
	fake := fakeGitHub(t, false, func(w http.ResponseWriter, req fakeQuery) {
		switch {
		case strings.HasPrefix(req.Query, "query Issue("):
			if !strings.Contains(req.Query, " stateReason ") {
				t.Error("issue query omits stateReason")
			}
			repositoryReply(t, w, "issue", map[string]any{
				"number":           1,
				"state":            "CLOSED",
				"stateReason":      "NOT_PLANNED",
				"issueFieldValues": map[string]any{"nodes": []any{}},
				"blockedBy": map[string]any{
					"nodes":    []any{blocker(2)},
					"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "next"},
				},
			})
		case strings.HasPrefix(req.Query, "query Blockers("):
			if req.Variables.Number != 1 || req.Variables.After == nil || *req.Variables.After != "next" {
				t.Errorf("unexpected blockers request: %+v", req.Variables)
			}
			repositoryReply(t, w, "issue", map[string]any{"blockedBy": map[string]any{"nodes": []any{blocker(3)}}})
		default:
			t.Errorf("unexpected GraphQL query: %s", req.Query)
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	issue, err := NewCache(fake.Client, nil, nil).Issue(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if want := []IssueRef{{Number: 2, Repository: "o/r"}, {Number: 3, Repository: "o/r"}}; issue.StateReason != "NOT_PLANNED" || !slices.Equal(issue.BlockedBy, want) {
		t.Fatalf("issue state reason = %q, blockers = %v, want NOT_PLANNED and %v", issue.StateReason, issue.BlockedBy, want)
	}
}
