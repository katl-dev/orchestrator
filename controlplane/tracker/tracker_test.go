package tracker_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/tracker"
	"github.com/katl-dev/orchestrator/controlplane/workitem"
	"github.com/katl-dev/orchestrator/internal/apiserver"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/internal/apitransport/apitest"
	"github.com/katl-dev/orchestrator/measures"
)

const (
	baseHead      = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	briefHead     = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	movedHead     = "cccccccccccccccccccccccccccccccccccccccc"
	otherHead     = "dddddddddddddddddddddddddddddddddddddddd"
	refusedHead   = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	branch        = "private/work-branch"
	otherBranch   = "private/other-branch"
	refusedBranch = "private/refused-branch"
)

type fakeGitHub struct {
	t          *testing.T
	calls      atomic.Int32
	compares   atomic.Int32
	fileReads  atomic.Int32
	otherMoved atomic.Bool

	compare       func(head string) []github.ComparedFile
	object        func(ctx context.Context, head, name string) any
	dropActivity  bool
	untrustedHead string
	threads       *trackerThreads
}

func (f *fakeGitHub) reply(w http.ResponseWriter, body any) {
	f.t.Helper()
	if err := json.NewEncoder(w).Encode(body); err != nil {
		f.t.Errorf("fake GitHub response: %v", err)
	}
}

func (f *fakeGitHub) graphReply(w http.ResponseWriter, field string, value any) {
	f.reply(w, map[string]any{"data": map[string]any{"repository": map[string]any{field: value}}})
}

func (f *fakeGitHub) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	f.calls.Add(1)
	if req.Method == http.MethodPost {
		switch req.URL.Path {
		case "/app/installations/123/access_tokens":
			f.reply(w, map[string]any{"token": "test-installation", "expires_at": time.Now().Add(time.Hour)})
			return
		case "/graphql":
			f.graph(w, req)
			return
		}
	}
	if req.Method != http.MethodGet {
		f.t.Errorf("unexpected GitHub write: %s %s", req.Method, req.URL.Path)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	switch req.URL.Path {
	case "/repos/o/r/installation":
		f.reply(w, map[string]int{"id": 123})
	case "/app":
		f.reply(w, map[string]string{"slug": "test-app"})
	case "/users/test-app[bot]":
		f.reply(w, map[string]int{"id": 42})
	case "/repos/o/r/activity":
		if f.dropActivity {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				f.t.Errorf("drop activity connection: %v", err)
			} else {
				_ = conn.Close()
			}
			return
		}
		var entries []map[string]any
		for i, move := range []struct {
			branch, head string
			actor        int
		}{
			{branch, briefHead, 42},
			{branch, movedHead, 42},
			{otherBranch, baseHead, 42},
			{otherBranch, otherHead, 42},
			{refusedBranch, refusedHead, 99},
		} {
			ref := "refs/heads/" + move.branch
			if ref != req.URL.Query().Get("ref") {
				continue
			}
			if move.head == f.untrustedHead {
				move.actor = 99
			}
			entries = append(entries, map[string]any{
				"id":            i + 1,
				"after":         move.head,
				"ref":           ref,
				"activity_type": "push",
				"actor":         map[string]int{"id": move.actor},
			})
		}
		f.reply(w, entries)
	default:
		if head, ok := strings.CutPrefix(req.URL.Path, "/repos/o/r/compare/"+baseHead+"..."); ok && f.compare != nil {
			f.compares.Add(1)
			files := f.compare(head)
			if files == nil {
				f.t.Errorf("unexpected comparison head %q", head)
			}
			f.reply(w, map[string]any{"files": files})
			return
		}
		f.t.Errorf("unexpected GitHub request: %s %s", req.Method, req.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *fakeGitHub) graph(w http.ResponseWriter, req *http.Request) {
	var call struct {
		Query     string
		Variables graphVariables
	}
	if err := json.NewDecoder(req.Body).Decode(&call); err != nil {
		f.t.Errorf("decode GraphQL request: %v", err)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if f.threads != nil {
		operation, _, _ := strings.Cut(strings.TrimPrefix(call.Query, "query "), "(")
		if f.threads.graph(f, w, req, operation, call.Variables) {
			return
		}
	}
	switch {
	case strings.HasPrefix(call.Query, "query PR("):
		var head, ref string
		switch call.Variables.Number {
		case 7:
			head, ref = movedHead, branch
		case 8:
			head, ref = baseHead, otherBranch
			if f.otherMoved.Load() {
				head = otherHead
			}
		case 9:
			head, ref = refusedHead, refusedBranch
		default:
			f.graphReply(w, "pullRequest", nil)
			return
		}
		f.graphReply(w, "pullRequest", map[string]any{
			"number":      call.Variables.Number,
			"baseRefOID":  baseHead,
			"baseRefName": "private-base",
			"headRefOID":  head,
			"headRefName": ref,
			"title":       "private-title",
			"labels":      map[string]any{"nodes": []map[string]string{{"name": "private-label"}}},
		})
	case strings.HasPrefix(call.Query, "query FileAt(") && f.object != nil:
		f.fileReads.Add(1)
		head, name, ok := strings.Cut(call.Variables.Expression, ":")
		if !ok {
			f.t.Errorf("file expression is missing a commit: %q", call.Variables.Expression)
		}
		f.graphReply(w, "object", f.object(req.Context(), head, name))
	default:
		f.t.Errorf("unexpected GraphQL operation: %s", call.Query)
		w.WriteHeader(http.StatusBadRequest)
	}
}

type fixture struct {
	api    apiv1.APIClient
	store  *controlplane.Store
	cache  *github.Cache
	github *github.Client
	reader *tracker.Reader
	policy *trackerPolicy
	now    atomic.Int64
}

func setup(t *testing.T, fake *fakeGitHub, maintainers ...int64) *fixture {
	t.Helper()
	fake.t = t
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	client, err := github.NewClient(server.URL, "o/r", "42",
		pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	if err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(t.TempDir(), "store.db")
	if _, err := controlplane.Init(t.Context(), path, "o/r", false); err != nil {
		t.Fatal(err)
	}
	store, err := controlplane.Open(t.Context(), path, "o/r")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	f := &fixture{store: store, cache: github.NewCache(client, nil, nil), github: client}
	f.now.Store(time.Now().UnixNano())
	leases := controlplane.NewLeases(store, controlplane.LeaseConfig{Now: func() time.Time {
		return time.Unix(0, f.now.Load())
	}})
	f.policy = &trackerPolicy{Admitter: f.admitter(maintainers...)}
	f.policy.listed.Store(f.policy.Admitter)
	f.reader = tracker.New(client, f.cache, f.policy, store, workitem.NewTrackerRecords(store), nil)
	grpcServer, err := apiserver.NewServer("maintainer-token", map[string]string{
		"holder": "holder-token",
		"other":  "other-token",
	}, func() (*controlplane.Store, error) { return store, nil }, func() *controlplane.Leases { return leases },
		apiserver.WithTracker(func() *tracker.Reader { return f.reader }))
	if err != nil {
		t.Fatal(err)
	}
	f.api = apiv1.NewAPIClient(apitest.Connect(t, grpcServer))
	return f
}

func (f *fixture) grant(t *testing.T) controlplane.AttemptRecord {
	t.Helper()
	record, err := f.store.GrantAttempt(t.Context(), controlplane.Grant{
		Runner:      "holder",
		WorkItem:    "7",
		Role:        "triager",
		Grace:       time.Minute,
		BriefPR:     7,
		BriefPRHead: briefHead,
		StartHead:   baseHead,
	})
	if err != nil {
		t.Fatal(err)
	}
	return record
}

func request(record controlplane.AttemptRecord, number int32, content bool, paths ...string) *apiv1.ReadDiffRequest {
	return &apiv1.ReadDiffRequest{AttemptId: record.ID, Generation: record.Generation, Number: number, Paths: paths, Content: content}
}

func as(ctx context.Context, token string) context.Context {
	return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
}

func (f *fixture) read(t *testing.T, req *apiv1.ReadDiffRequest) *apiv1.ReadDiffResponse {
	t.Helper()
	reply, err := f.api.ReadDiff(as(t.Context(), "holder-token"), req)
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

func blob(text string) map[string]any {
	return map[string]any{"__typename": "Blob", "text": text}
}

func hasText(t *testing.T, got string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(got, part) {
			t.Errorf("response lacks %q (length %d)", part, len(got))
		}
	}
}

// Reject reading StartHead or a moved brief head, using the brief head for a
// different PR, and serving the cache's old head for that other PR.
func TestReadDiffHeadChoice(t *testing.T) {
	fake := &fakeGitHub{
		compare: func(head string) []github.ComparedFile {
			return []github.ComparedFile{
				{Filename: "first.go", Status: "modified", Patch: "+first " + head + strings.Repeat("a", 45_000)},
				{Filename: "second.go", PreviousFilename: "old.go", Status: "renamed", Patch: "+second " + head + strings.Repeat("b", 25_000)},
			}
		},
		object: func(_ context.Context, head, name string) any {
			return blob("contents of " + name + " at " + head)
		},
	}
	f := setup(t, fake)
	record := f.grant(t)
	if _, err := f.cache.PR(t.Context(), 8); err != nil {
		t.Fatal(err)
	}
	fake.otherMoved.Store(true)
	all := f.read(t, request(record, 7, false)).GetText()
	hasText(t, all, "+first "+briefHead, "second.go +0 -0 (from old.go) [patch omitted]", "Omitted patches (1)", "paths=[...]")
	if strings.Count(all, "second.go") != 1 || strings.Contains(all, "+second") {
		t.Error("whole diff repeated the omitted file's name or returned its patch")
	}
	selected := f.read(t, request(record, 7, false, "old.go")).GetText()
	hasText(t, selected, "2 changed files listed", "+second "+briefHead, "(from old.go)")
	if strings.Contains(selected, "not changed") || strings.Contains(selected, "first.go") {
		t.Error("selecting a rename's previous name reported it unchanged or included an unselected file")
	}
	hasText(t, f.read(t, request(record, 7, true, "second.go")).GetText(), "contents of second.go at "+briefHead)
	hasText(t, f.read(t, request(record, 8, false, "second.go")).GetText(), "+second "+otherHead)
	hasText(t, f.read(t, request(record, 8, true, "second.go")).GetText(), "contents of second.go at "+otherHead)
	for _, private := range []string{branch, "private-base", "private-title", "private-label"} {
		if strings.Contains(all, private) {
			t.Errorf("response exposed PR metadata %q", private)
		}
	}
}

// Reject passing pr.HeadOID to HeadReadable while serving the recorded head,
// or requiring either head or both heads to be admitted. Reject reading source
// before deciding admission, or checking admission in only one read mode.
func TestReadDiffAdmitsRecordedHead(t *testing.T) {
	for _, tc := range []struct {
		name          string
		untrustedHead string
		wantReads     int32
	}{
		{name: "recorded head refused", untrustedHead: briefHead, wantReads: 0},
		{name: "current head refused", untrustedHead: movedHead, wantReads: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeGitHub{
				untrustedHead: tc.untrustedHead,
				compare: func(head string) []github.ComparedFile {
					return []github.ComparedFile{{Filename: "first.go", Status: "modified", Patch: "+first " + head}}
				},
				object: func(_ context.Context, head, name string) any {
					return blob("contents of " + name + " at " + head)
				},
			}
			f := setup(t, fake)
			record := f.grant(t)
			for _, mode := range []struct {
				name     string
				content  bool
				wantText string
			}{
				{name: "diff", content: false, wantText: "+first " + briefHead},
				{name: "content", content: true, wantText: "contents of first.go at " + briefHead},
			} {
				t.Run(mode.name, func(t *testing.T) {
					got := f.read(t, request(record, 7, mode.content, "first.go")).GetText()
					if tc.wantReads == 0 {
						if want := fmt.Sprintf("Diff of #7 at head %s withheld.\n", briefHead); got != want {
							t.Errorf("withheld response = %q, want %q", got, want)
						}
						return
					}
					hasText(t, got, mode.wantText)
					if strings.Contains(got, movedHead) {
						t.Errorf("response includes current head: %q", got)
					}
				})
			}
			if compares, fileReads := fake.compares.Load(), fake.fileReads.Load(); compares != tc.wantReads || fileReads != tc.wantReads {
				t.Errorf("GitHub source reads = %d comparisons, %d file reads, want %d each", compares, fileReads, tc.wantReads)
			}
		})
	}
}

// Reject invoking head admission with a WorkItem, or reading source for a
// refused head in either diff or content mode.
func TestReadDiffDoesNotChangeHeadWait(t *testing.T) {
	fake := &fakeGitHub{compare: func(head string) []github.ComparedFile {
		if head != briefHead {
			t.Errorf("comparison reached unadmitted head %q", head)
		}
		return []github.ComparedFile{}
	}}
	f := setup(t, fake)
	record := f.grant(t)
	item := controlplane.IssueKey(7)
	if err := f.store.SetHeadWait(t.Context(), item, branch, "waiting-for-another-head"); err != nil {
		t.Fatal(err)
	}
	wait, since, present, err := f.store.HeadWait(t.Context(), item)
	if err != nil || !present {
		t.Fatalf("load initial wait: (%t, %v)", present, err)
	}
	f.read(t, request(record, 7, false))
	for _, content := range []bool{false, true} {
		got := f.read(t, request(record, 9, content, "secret.go")).GetText()
		if want := fmt.Sprintf("Diff of #9 at head %s withheld.\n", refusedHead); got != want {
			t.Errorf("withheld response = %q, want %q", got, want)
		}
	}
	head, at, present, err := f.store.HeadWait(t.Context(), item)
	if err != nil || !present || head != wait || !at.Equal(since) {
		t.Errorf("wait after reads = (%q, %v, %t, %v), want original wait", head, at, present, err)
	}
	if err := f.store.ClearHeadWait(t.Context(), item); err != nil {
		t.Fatal(err)
	}
	f.read(t, request(record, 9, false))
	for _, key := range []controlplane.Key{item, controlplane.IssueKey(9)} {
		if _, _, present, err := f.store.HeadWait(t.Context(), key); present || err != nil {
			t.Errorf("refused read left new wait on %v (%t, %v)", key, present, err)
		}
	}
	if fake.compares.Load() != 1 || fake.fileReads.Load() != 0 {
		t.Error("withheld read accessed source on GitHub")
	}
}

// Reject authorizing by attempt ID or state alone. An expired open lease
// remains open in the store until reconciliation, even after a refused read.
func TestReadDiffRequiresLiveHolder(t *testing.T) {
	fake := &fakeGitHub{}
	f := setup(t, fake)
	ended := f.grant(t)
	if _, _, err := f.store.EndAttempt(t.Context(), ended.ID, controlplane.AttemptResult{Outcome: measures.OutcomeFailed}); err != nil {
		t.Fatal(err)
	}
	open := f.grant(t)
	old := open
	old.Generation = ended.Generation
	unknown := open
	unknown.ID = "unrecorded"
	methods := []struct {
		name string
		call func(context.Context, controlplane.AttemptRecord) error
	}{
		{
			"ReadDiff",
			func(ctx context.Context, record controlplane.AttemptRecord) error {
				_, err := f.api.ReadDiff(ctx, request(record, 7, false))
				return err
			},
		},
		{
			"SearchIssues",
			func(ctx context.Context, record controlplane.AttemptRecord) error {
				_, err := f.api.SearchIssues(ctx, searchRequest(record, "tracker", "all"))
				return err
			},
		},
		{
			"ReadIssue",
			func(ctx context.Context, record controlplane.AttemptRecord) error {
				_, err := f.api.ReadIssue(ctx, issueRequest(record, 3, false, false))
				return err
			},
		},
	}
	for _, method := range methods {
		for _, test := range []struct {
			name, token string
			record      controlplane.AttemptRecord
			code        codes.Code
		}{
			{"other runner", "other-token", open, codes.PermissionDenied},
			{"maintainer", "maintainer-token", open, codes.PermissionDenied},
			{"old generation", "holder-token", old, codes.PermissionDenied},
			{"ended", "holder-token", ended, codes.FailedPrecondition},
			{"unknown", "holder-token", unknown, codes.NotFound},
		} {
			t.Run(method.name+"/"+test.name, func(t *testing.T) {
				err := method.call(as(t.Context(), test.token), test.record)
				if status.Code(err) != test.code {
					t.Errorf("%s = %v, want %v", method.name, err, test.code)
				}
			})
		}
	}
	f.now.Store(open.Granted.Add(open.Grace).UnixNano())
	for _, method := range methods {
		err := method.call(as(t.Context(), "holder-token"), open)
		if status.Code(err) != codes.FailedPrecondition {
			t.Errorf("%s overdue lease = %v, want FailedPrecondition", method.name, err)
		}
	}
	if record, err := f.store.Attempt(t.Context(), open.ID); err != nil || record.State != measures.StateOpen {
		t.Errorf("overdue lookup changed state: (%s, %v)", record.State, err)
	}
	if fake.calls.Load() != 0 {
		t.Error("refused caller reached GitHub")
	}
}

// Reject an unbounded index, a byte cut through UTF-8, and treating an
// incomplete file list as proof that an unlisted file was unchanged.
func TestReadDiffLimits(t *testing.T) {
	fake := &fakeGitHub{compare: func(head string) []github.ComparedFile {
		count := github.ComparisonFileLimit
		if head == baseHead {
			count--
		}
		files := make([]github.ComparedFile, count)
		files[0] = github.ComparedFile{Filename: "large.go", Status: "modified", Patch: "+start " + strings.Repeat("🐈", 70_000) + " end"}
		files[1] = github.ComparedFile{Filename: "missing-patch.go", Status: "modified"}
		files[2] = github.ComparedFile{Filename: "deleted.go", Status: "removed"}
		for i := 3; i < len(files); i++ {
			files[i] = github.ComparedFile{Filename: fmt.Sprintf("%03d%s", i, strings.Repeat("x", 4093)), Status: "modified"}
		}
		return files
	}}
	f := setup(t, fake)
	record := f.grant(t)
	reply := f.read(t, request(record, 7, false))
	hasText(t, reply.GetText(), "GitHub lists at most 300", "files omitted from the index",
		"modified missing-patch.go +0 -0 [no patch; use content=true to read at the head]",
		"removed deleted.go +0 -0 [no patch; file does not exist at the head]")
	if size := proto.Size(reply); size > apitransport.MaxMessageSize {
		t.Errorf("response size = %d, limit %d", size, apitransport.MaxMessageSize)
	}
	selected := f.read(t, request(record, 7, false, "large.go", "unlisted.go")).GetText()
	hasText(t, selected, "+start 🐈", "Patch cut to the output limit", "unlisted.go may have changed; read it with content=true")
	if !utf8.ValidString(selected) || strings.Contains(selected, " end") || strings.Contains(selected, "not changed") {
		t.Error("selected response had invalid UTF-8, an uncut patch or an incorrect path claim")
	}
	complete := f.read(t, request(record, 8, false, "unlisted.go")).GetText()
	hasText(t, complete, "299 changed files listed", "not changed: unlisted.go")
}

// Reject exposing the error from an activity request whose URL contains a branch name.
func TestReadDiffHidesActivityError(t *testing.T) {
	f := setup(t, &fakeGitHub{dropActivity: true})
	_, err := f.api.ReadDiff(as(t.Context(), "holder-token"), request(f.grant(t), 7, false))
	got := status.Convert(err)
	if got.Code() != codes.Unavailable || got.Message() != "tracker material is unavailable" {
		t.Errorf("ReadDiff status = %v, want a fixed Unavailable message", got)
	}
}

// Reject spending the response budget on unnamed errors or continuing to
// fetch files after an oversized first block spends the budget.
func TestReadDiffContentLimits(t *testing.T) {
	fake := &fakeGitHub{object: func(_ context.Context, _, name string) any {
		switch name {
		case "missing":
			return nil
		case "binary":
			return map[string]any{"__typename": "Blob", "isBinary": true}
		case "large-blob":
			return map[string]any{"__typename": "Blob", "isTruncated": true}
		case "directory":
			return map[string]any{"__typename": "Tree"}
		case "long-text":
			return blob("start of file " + strings.Repeat("é", 70_000) + " end of file")
		default:
			t.Errorf("unexpected FileAt for %q", name)
			return nil
		}
	}}
	f := setup(t, fake)
	record := f.grant(t)
	issues := f.read(t, request(record, 7, true, "missing", "binary", "large-blob", "directory")).GetText()
	hasText(t, issues, "missing: file does not exist at the head", "binary: file is binary",
		"large-blob: file is too large", "directory: path is not a file")
	text := f.read(t, request(record, 7, true, "long-text", "unread")).GetText()
	hasText(t, text, "start of file é", "File content cut to the output limit", "Omitted file contents (output limit reached):\nunread\n")
	if !utf8.ValidString(text) || strings.Contains(text, "end of file") || fake.fileReads.Load() != 5 {
		t.Errorf("oversized file was not cut cleanly or the reader fetched past its budget")
	}
}

// Reject discarding already read content when a later file would use the
// time reserved for the reply, and returning success before any file was read.
func TestReadDiffContentDeadline(t *testing.T) {
	fake := &fakeGitHub{object: func(ctx context.Context, _, name string) any {
		switch name {
		case "first":
			return blob("received file")
		case "slow":
			select {
			case <-ctx.Done():
			case <-time.After(3 * time.Second):
				t.Error("overdue file request was not canceled")
			}
		default:
			t.Errorf("unexpected FileAt for %q", name)
		}
		return nil
	}}
	f := setup(t, fake)
	record := f.grant(t)
	t.Run("no time for a file read", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(as(t.Context(), "holder-token"), 750*time.Millisecond)
		defer cancel()
		_, err := f.api.ReadDiff(ctx, request(record, 7, true, "slow"))
		if status.Code(err) != codes.DeadlineExceeded || fake.fileReads.Load() != 0 {
			t.Errorf("no time for a file read: got %v with %d reads", err, fake.fileReads.Load())
		}
	})
	t.Run("first file read", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(as(t.Context(), "holder-token"), 2*time.Second)
		defer cancel()
		reply, err := f.api.ReadDiff(ctx, request(record, 7, true, "first", "slow", "unread"))
		if err != nil {
			t.Fatal(err)
		}
		hasText(t, reply.GetText(), "received file", "Omitted file contents (deadline approaching):\nslow\nunread\n")
		if fake.fileReads.Load() != 2 {
			t.Errorf("file reads = %d, want 2", fake.fileReads.Load())
		}
	})
}

func TestReadDiffValidatesRequest(t *testing.T) {
	fake := &fakeGitHub{}
	f := setup(t, fake)
	record := f.grant(t)
	many := make([]string, 21)
	for i := range many {
		many[i] = fmt.Sprint(i)
	}
	for _, test := range []struct {
		name string
		req  *apiv1.ReadDiffRequest
	}{
		{"number", request(record, 0, false)},
		{"content without paths", request(record, 7, true)},
		{"too many paths", request(record, 7, false, many...)},
		{"empty path", request(record, 7, false, "")},
		{"absolute path", request(record, 7, false, "/file")},
		{"dot dot path", request(record, 7, false, "../file")},
		{"unclean path", request(record, 7, false, "dir//file")},
		{"backslash", request(record, 7, false, "dir\\file")},
		{"NUL", request(record, 7, false, "dir/\x00")},
		{"oversized path", request(record, 7, false, strings.Repeat("é", 2049))},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := f.api.ReadDiff(as(t.Context(), "holder-token"), test.req)
			if status.Code(err) != codes.InvalidArgument {
				t.Errorf("ReadDiff = %v, want InvalidArgument", err)
			}
		})
	}
	if fake.calls.Load() != 0 {
		t.Error("invalid request reached GitHub")
	}
	_, err := f.api.ReadDiff(as(t.Context(), "holder-token"), request(record, 999, false))
	if status.Code(err) != codes.NotFound {
		t.Errorf("unknown PR = %v, want NotFound", err)
	}
}
