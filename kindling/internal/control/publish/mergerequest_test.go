package publish_test

import (
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/publish"
	"github.com/katl-dev/orchestrator/kindling/internal/control/store"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// Rejects a request that is posted without being recorded, so a repeat posts it
// again, or whose record does not carry the request's key.
func TestMergeRequestIsRecordedAndPostedOnce(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "state.json")
	(&githubtest.State{Comments: map[int][]github.Comment{}}).Save(file)
	docs := store.New(dir)
	if _, _, err := docs.Create("o/r"); err != nil {
		t.Fatal(err)
	}
	if _, err := docs.Open("o/r"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = docs.Close() })
	log := slog.New(slog.DiscardHandler)
	gh, err := github.New("o/r", githubtest.App(t), githubtest.GitHub{File: file}, log)
	if err != nil {
		t.Fatal(err)
	}
	p := &publish.Publisher{
		Store:  docs,
		GitHub: gh,
		Log:    log,
		Trusts: func(string) bool { return true },
		Repo:   func() string { return "o/r" },
	}

	request := issue.Ready{Change: "c1"}
	for range 2 {
		if err := p.MergeRequest(t.Context(), 7, 70, request, "h/m/low", []string{"kindling/x.go"}); err != nil {
			t.Fatal(err)
		}
	}

	comments := githubtest.LoadState(file).Comments[70]
	if len(comments) != 1 {
		t.Fatalf("comments on the pull request = %+v, want one", comments)
	}
	for _, want := range []string{issue.KeyMarker(issue.KindReady, request.Key()), "approved by `h/m/low`", "`kindling/x.go`", "gh pr merge 70 --repo o/r --squash", "closes #7"} {
		if !strings.Contains(comments[0].Body, want) {
			t.Errorf("request lacks %q: %s", want, comments[0].Body)
		}
	}
}
