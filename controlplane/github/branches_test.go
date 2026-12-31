package github

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"
)

func TestRunnerTokenIsNarrowedAndRefreshedEarly(t *testing.T) {
	fake := fakeGitHub(t, false, func(http.ResponseWriter, fakeQuery) {})
	tokens, err := NewRunnerTokens(fake.baseURL, "o/r", "42", fake.privateKey)
	if err != nil {
		t.Fatal(err)
	}
	tokens.auth.now = func() time.Time { return fake.now }

	first, expires, err := tokens.Token(t.Context())
	if err != nil || first != "token-1" || !expires.Equal(fake.now.Add(time.Hour)) {
		t.Fatalf("token = (%q, %v, %v), want token-1 expiring in an hour", first, expires, err)
	}
	// The mint handler also asserts repositories == ["r"]. A token that is not
	// narrowed to contents write would let a runner write more than refs.
	if len(fake.permissions) != 1 || fake.permissions["contents"] != "write" {
		t.Fatalf("mint permissions = %v, want only contents:write", fake.permissions)
	}

	fake.now = fake.now.Add(44 * time.Minute)
	if again, _, err := tokens.Token(t.Context()); err != nil || again != first || fake.mints != 1 {
		t.Fatalf("token with 16 minutes left = (%q, %v) after %d mints, want the cached one", again, err, fake.mints)
	}
	fake.now = fake.now.Add(time.Minute + time.Second)
	if next, _, err := tokens.Token(t.Context()); err != nil || next != "token-2" {
		t.Fatalf("token with under 15 minutes left = (%q, %v), want a new one", next, err)
	}
}

func TestBranchHead(t *testing.T) {
	var status int
	fake := fakeGitHub(t, false, func(http.ResponseWriter, fakeQuery) {})
	fake.ref = func(w http.ResponseWriter, r *http.Request) {
		if status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		reply(t, w, map[string]any{"ref": "refs/heads/wi/1", "object": map[string]string{"sha": "abc123"}})
	}
	status = http.StatusOK
	if head, err := fake.BranchHead(t.Context(), "wi/1"); err != nil || head != "abc123" {
		t.Fatalf("head = (%q, %v), want abc123", head, err)
	}
	if fake.permissions != nil {
		t.Fatalf("the orchestrator App token asked for permissions %v, want the installation's own", fake.permissions)
	}
	status = http.StatusNotFound
	if head, err := fake.BranchHead(t.Context(), "wi/1"); err != nil || head != "" {
		t.Fatalf("absent branch = (%q, %v), want an empty head", head, err)
	}
	// A refusal is not an absent branch: reading it as one would let a
	// move be retried against a branch that exists.
	status = http.StatusInternalServerError
	if head, err := fake.BranchHead(t.Context(), "wi/1"); err == nil {
		t.Fatalf("server error read as head %q", head)
	}
}

func TestMatchingRefs(t *testing.T) {
	fake := fakeGitHub(t, false, func(http.ResponseWriter, fakeQuery) {})
	fake.rest = func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.EscapedPath() {
		case "/repos/o/r/git/matching-refs/heads/rel%23line/":
			reply(t, w, []map[string]string{{"ref": "refs/heads/rel#line/2026.12.1"}})
		case "/repos/o/r/git/matching-refs/tags/v2026.12.":
			reply(t, w, []map[string]string{})
		case "/repos/o/r/git/matching-refs/heads/missing/":
			w.WriteHeader(http.StatusNotFound)
		default:
			t.Errorf("unexpected ref list path %q", r.URL.EscapedPath())
			w.WriteHeader(http.StatusBadRequest)
		}
	}
	got, err := fake.MatchingRefs(t.Context(), "heads/rel#line/")
	if want := []string{"refs/heads/rel#line/2026.12.1"}; err != nil || !slices.Equal(got, want) {
		t.Fatalf("escaped ref list = %q, %v, want %q", got, err, want)
	}
	if got, err := fake.MatchingRefs(t.Context(), "tags/v2026.12."); err != nil || len(got) != 0 {
		t.Fatalf("empty ref list = %q, %v", got, err)
	}
	var status *StatusError
	if _, err := fake.MatchingRefs(t.Context(), "heads/missing/"); !errors.As(err, &status) || status.Status != http.StatusNotFound {
		t.Fatalf("missing list error = %v, want HTTP 404", err)
	}
}

func TestUpdateBranchSendsOneUpdateRefs(t *testing.T) {
	var updates []map[string]any
	lookups := 0
	fake := fakeGitHub(t, false, func(w http.ResponseWriter, req fakeQuery) {
		switch req.Query[:5] {
		case "query":
			lookups++
			repositoryReply(t, w, "id", "R_node")
		default:
			var input struct {
				RepositoryID string
				RefUpdates   []map[string]any
			}
			if err := json.Unmarshal(req.Variables.Input, &input); err != nil || input.RepositoryID != "R_node" {
				t.Errorf("updateRefs input = %s (error %v)", req.Variables.Input, err)
			}
			updates = append(updates, input.RefUpdates...)
			reply(t, w, map[string]any{"data": map[string]any{"updateRefs": map[string]any{"clientMutationId": nil}}})
		}
	})
	zero := "0000000000000000000000000000000000000000"
	for _, before := range []string{"old", ""} {
		if err := fake.UpdateBranch(t.Context(), "wi/1", before, "new"); err != nil {
			t.Fatal(err)
		}
	}
	if err := fake.DeleteBranchAtHead(t.Context(), "wi/1", "new"); err != nil {
		t.Fatal(err)
	}
	if lookups != 1 || len(updates) != 3 {
		t.Fatalf("%d repository lookups and %d updates, want 1 and 3", lookups, len(updates))
	}
	for i, pair := range [][2]string{{"old", "new"}, {zero, "new"}, {"new", zero}} {
		want := map[string]any{"name": "refs/heads/wi/1", "beforeOid": pair[0], "afterOid": pair[1], "force": true}
		if got := updates[i]; len(got) != len(want) || got["name"] != want["name"] || got["beforeOid"] != pair[0] ||
			got["afterOid"] != pair[1] || got["force"] != true {
			t.Errorf("update %d = %v, want %v", i, got, want)
		}
	}
}

func TestBranchWritesRejectMissingCommitBeforeRequest(t *testing.T) {
	fake := fakeGitHub(t, false, func(w http.ResponseWriter, _ fakeQuery) {
		w.WriteHeader(http.StatusBadRequest)
	})
	for _, absent := range []string{"", "0000000000000000000000000000000000000000"} {
		if err := fake.UpdateBranch(t.Context(), "wi/1", "old", absent); err == nil {
			t.Errorf("UpdateBranch accepted after = %q", absent)
		}
		if err := fake.DeleteBranchAtHead(t.Context(), "wi/1", absent); err == nil {
			t.Errorf("DeleteBranchAtHead accepted head = %q", absent)
		}
	}
	if fake.installations != 0 || fake.mints != 0 || fake.calls != 0 {
		t.Fatalf("invalid branch writes sent %d installation, %d token and %d GraphQL requests", fake.installations, fake.mints, fake.calls)
	}
}

func TestUpdateBranchReportsGraphQLError(t *testing.T) {
	fake := fakeGitHub(t, false, func(w http.ResponseWriter, req fakeQuery) {
		if req.Query[:5] == "query" {
			repositoryReply(t, w, "id", "R_node")
			return
		}
		reply(t, w, map[string]any{"errors": []map[string]string{{"message": "Something went wrong"}}})
	})
	if err := fake.UpdateBranch(t.Context(), "wi/1", "a", "b"); err == nil {
		t.Fatal("a GraphQL error was not reported")
	}
}
