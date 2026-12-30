package publish_test

import (
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/publish"
	"github.com/katl-dev/orchestrator/kindling/internal/control/store"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// A publisher that creates again whenever the address is absent duplicates the
// landed POST, and one that adopts any comment with the marker takes an
// untrusted author's.
func TestPendingRecoversLostPost(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "state.json")
	const marker = "<!-- kindling:blocked key:test -->"
	st := &githubtest.State{Comments: map[int][]github.Comment{}}
	st.AddComment(7, "stranger", marker)
	st.FailOn, st.Lost = "POST issues/7/comments", true
	st.Save(file)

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
	p := &publish.Publisher{Store: docs, GitHub: gh, Log: log, Trusts: func(login string) bool { return login == "me" }}

	err = p.Record(t.Context(), 7, func(d *issue.Document) { issue.SetDisplay(&d.Blocked, 7, marker, "Blocked.") })
	if err == nil {
		t.Fatal("lost POST response was not reported")
	}
	if d, err := docs.Load(7); err != nil || !d.Blocked.Pending || d.Blocked.ID != 0 {
		t.Fatalf("display after lost response = %+v, err = %v", d.Blocked, err)
	}
	if err := p.Pending(t.Context(), 7); err != nil {
		t.Fatal(err)
	}

	comments := githubtest.LoadState(file).Comments[7]
	if len(comments) != 2 {
		t.Fatalf("comments = %+v, want the stranger's and one of kindling's", comments)
	}
	d, err := docs.Load(7)
	if err != nil {
		t.Fatal(err)
	}
	if d.Blocked.Pending || d.Blocked.ID != comments[1].ID || d.Blocked.URL != comments[1].HTMLURL {
		t.Fatalf("display = %+v, want the address of %+v", d.Blocked, comments[1])
	}
}
