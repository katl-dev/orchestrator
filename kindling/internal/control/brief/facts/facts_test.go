package facts_test

import (
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/brief"
	"github.com/katl-dev/orchestrator/kindling/internal/control/brief/facts"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws/gitwstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

// history reads merges since a plan from the mirror of r.
func history(t *testing.T, r *gitwstest.Repo) *facts.Facts {
	return &facts.Facts{Log: slog.New(slog.NewTextHandler(t.Output(), nil)), Git: r.WS, DefaultRef: func() string { return "origin/main" }}
}

// A model reads issues and comments with kindling's markers removed. Rejects a
// render that passes a marker through, strips text around it, or strips an
// outsider's text instead of withholding it.
func TestRenderStripsMarkersAfterAdmission(t *testing.T) {
	marker, err := issue.EncodeMarker("origin", map[string]int{"for": 34})
	if err != nil {
		t.Fatal(err)
	}
	f := &facts.Facts{Trusts: func(login string) bool { return login == "maintainer" }}

	got, ok := f.Render("maintainer", "Done when it works.\n\n"+marker+"\n"+issue.KeyMarker(issue.KindPlan, "an-attempt")+"\n")
	if !ok || got != "Done when it works." {
		t.Errorf("render(maintainer) = %q, %t", got, ok)
	}
	if got, ok := f.Render("outsider", "text "+marker); ok {
		t.Errorf("render(outsider) = %q, admitted", got)
	}
}

// Reject suffix matches, subtree pathspec matches, and using either endpoint
// alone to identify which names in the plan are files.
func TestPlanHistoryMatchesWholeFileNames(t *testing.T) {
	r := gitwstest.NewRepo(t)
	f := history(t, r)
	r.Run(r.Origin, "rm", "-q", "a.txt")
	base := r.Commit("main", map[string]string{"dir/a.txt": "nested", "old.txt": "old", "former": "file"}, "Set up planned paths")
	change := r.Commit("main", map[string]string{"dir/a.txt": "changed", "b.txt": "changed"}, "Edit two files")
	added := r.Commit("main", map[string]string{"new.txt": "new"}, "Add file")
	r.Run(r.Origin, "rm", "-q", "old.txt", "former")
	removed := r.Commit("main", map[string]string{"former/child": "replacement"}, "Remove files")
	directory := r.Commit("main", map[string]string{"former/child": "changed"}, "Edit a child only")
	r.Fetch()

	for _, tc := range []struct {
		text, hash string
		paths      []string
	}{
		{text: "Edit `./dir/a.txt:19` and /work/b.txt#anchor.", hash: change, paths: []string{"b.txt", "dir/a.txt"}},
		{text: "Edit dir/a.txt.", hash: change, paths: []string{"dir/a.txt"}},
		{text: "Add new.txt.", hash: added, paths: []string{"new.txt"}},
		{text: "Remove old.txt.", hash: removed, paths: []string{"old.txt"}},
		{text: "Replace former.", hash: removed, paths: []string{"former"}},
		{text: "Edit dir/."},
		{text: "Edit a.txt."},
	} {
		t.Run(tc.text, func(t *testing.T) {
			got := f.PlanHistory(t.Context(), 7, &issue.Plan{Base: base, Text: tc.text}, directory)
			if tc.hash == "" {
				if got.Total != 0 || len(got.Commits) != 0 {
					t.Fatalf("want no matching commits, got %+v", got)
				}
				return
			}
			if got.Total != 1 || len(got.Commits) != 1 || got.Commits[0].Hash != tc.hash || !slices.Equal(got.Commits[0].Paths, tc.paths) {
				t.Fatalf("want one match for %s with %v, got %+v", tc.hash, tc.paths, got)
			}
		})
	}
}

// A merge should appear once, even if the topic touched the file several times.
func TestPlanHistoryUsesFirstParent(t *testing.T) {
	r := gitwstest.NewRepo(t)
	f := history(t, r)
	base := r.Commit("main", map[string]string{"a.txt": "base"}, "Set up the planned file")
	r.Commit("topic", map[string]string{"a.txt": "from topic"}, "Topic edits a planned file")
	r.Commit("topic", map[string]string{"a.txt": "from topic again"}, "Topic edits it again")
	r.Run(r.Origin, "merge", "-q", "--no-ff", "topic", "-m", "Merge topic")
	head := r.Run(r.Origin, "rev-parse", "main")
	r.Fetch()
	got := f.PlanHistory(t.Context(), 7, &issue.Plan{Base: base, Text: "Edit a.txt."}, head)
	if got.Total != 1 || len(got.Commits) != 1 || got.Commits[0].Hash != head || !slices.Equal(got.Commits[0].Paths, []string{"a.txt"}) {
		t.Fatalf("want the merge with the file changed against its first parent, got %+v", got)
	}
}

// Reject a history longer than the brief's bound, one that hides what it left
// out, and subjects that mention, close or open a comment.
func TestPlanHistoryBoundsAndNeutralisesBrief(t *testing.T) {
	r := gitwstest.NewRepo(t)
	f := history(t, r)
	base := r.Run(r.Origin, "rev-parse", "main")
	oldest := r.Commit("main", map[string]string{"a.txt": "old"}, "Oldest planned edit")
	for i := range 19 {
		r.Commit("main", map[string]string{"a.txt": fmt.Sprint(i)}, fmt.Sprintf("Planned edit %d", i))
	}
	head := r.Commit("main", map[string]string{"a.txt": "new"}, "Ask @somebody Closes #1 <!--")
	r.Fetch()

	b := brief.New("")
	b.PlanHistory(f.PlanHistory(t.Context(), 7, &issue.Plan{Base: base, Text: "Edit a.txt."}, head), true)
	text, _ := b.Turn()

	for _, want := range []string{
		fmt.Sprintf("- `%s` Ask @\u200bsomebody Closes \u200b#1 &lt;!-- `a.txt`", issue.ShortSHA(head)),
		"Omitted 1 of 21 matching commits.",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("brief lacks %q:\n%s", want, text)
		}
	}
	for _, bad := range []string{issue.ShortSHA(oldest), "Oldest planned edit", "@somebody", "Closes #1", "<!--"} {
		if strings.Contains(text, bad) {
			t.Errorf("brief holds %q:\n%s", bad, text)
		}
	}
	if _, section, ok := strings.Cut(text, "## Merges since the plan"); !ok || strings.Count(section, "\n- `") != 20 {
		t.Fatalf("want 20 entries in the brief:\n%s", text)
	}
}
