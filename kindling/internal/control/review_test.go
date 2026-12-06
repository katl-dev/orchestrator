package control

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
)

// scriptedReviewer returns the next scripted result on each run and reports a
// session it can resume. The session's usage is cumulative, 3 tokens after the
// first run and 5 after the second.
type scriptedReviewer struct {
	results []string

	mu    sync.Mutex
	specs []agent.Spec
}

func (*scriptedReviewer) Name() string                     { return "two" }
func (*scriptedReviewer) Capabilities() agent.Capabilities { return agent.Capabilities{Resume: true} }

func (h *scriptedReviewer) Prepare(spec agent.Spec) (agent.Launch, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.specs = append(h.specs, spec)
	if len(h.specs) > len(h.results) {
		return agent.Launch{}, fmt.Errorf("run %d is not scripted", len(h.specs))
	}
	return agent.Launch{Argv: []string{"printf", "%d", fmt.Sprint(len(h.specs) - 1)}}, nil
}

func (h *scriptedReviewer) Decode(stream io.Reader, emit func(agent.Event) error) error {
	out, err := io.ReadAll(stream)
	if err != nil {
		return err
	}
	var run int
	if _, err := fmt.Sscan(string(out), &run); err != nil {
		return fmt.Errorf("fake run did not report its number: %q", out)
	}
	for _, e := range []agent.Event{
		{Kind: agent.EventSession, Session: "s1"},
		{Kind: agent.EventUsage, Usage: agent.Usage{Input: int64(3 + 2*run)}},
		{Kind: agent.EventResult, Result: []byte(h.results[run])},
		{Kind: agent.EventEnd},
	} {
		if err := emit(e); err != nil {
			return err
		}
	}
	return nil
}

// reviewResultJSON renders a reviewer result with the given findings.
func reviewResultJSON(verdict string, findings ...Finding) string {
	return mustJSON(reviewerResult{Verdict: verdict, Summary: "s", Findings: findings})
}

func blockingAt(path string, line int, ground string, carries int) Finding {
	return Finding{Path: path, Line: line, Severity: severityBlocking, Ground: ground, Carries: carries, Body: fmt.Sprintf("defect at %s:%d", path, line)}
}

// reviewFixture prepares a pull request on branch kindling/issue-7 whose head
// is returned, with the scripted reviewer configured. With earlier set, the head
// changes only line 5 of a.go, and the pull request holds a review of the
// commit before it with one blocking finding at a.go:2.
func reviewFixture(t *testing.T, h *scriptedReviewer, earlier bool, earlierProfile string) (*fixture, string) {
	t.Helper()
	f := newFixture(t)
	f.s.cfg.Models = map[string]config.Model{"two/c": {ID: "m", Family: "x", Price: agent.Price{Input: 1e6}}}
	f.fakeDelivery(h)

	r := f.repo
	r.commit("main", map[string]string{"kindling/main.go": "package main\n"}, "kindling")
	lines := func(five string) string {
		var b strings.Builder
		for i := 1; i <= 10; i++ {
			text := fmt.Sprintf("line %d", i)
			if i == 5 {
				text = five
			}
			b.WriteString(text + "\n")
		}
		return b.String()
	}
	reviewed := r.commit("kindling/issue-7", map[string]string{"a.go": lines("line 5")}, "first")
	head := reviewed
	if earlier {
		head = r.commit("kindling/issue-7", map[string]string{"a.go": lines("line five")}, "second")
	}
	f.edit(func(st *ghState) {
		pr := openPR(head, true)
		pr.Head.Ref = "kindling/issue-7"
		st.PR = pr
		st.Message = "Change it\n\nRefs #7\n"
	})
	if earlier {
		body, err := renderReview(Review{
			Head: reviewed, Verdict: outcomeChanges, Profile: earlierProfile,
			Findings: []Finding{blockingAt("a.go", 2, groundRule, 0)},
		})
		if err != nil {
			t.Fatal(err)
		}
		f.edit(func(st *ghState) { st.comment(70, "me", body) })
	}
	return f, head
}

func (f *fixture) runReview() error {
	f.t.Helper()
	ctx := context.Background()
	o, err := f.s.observe(ctx, 7)
	if err != nil {
		f.t.Fatal(err)
	}
	return f.s.reviewJob(ctx, o, "two/c/low")
}

// postedReviews returns the reviews on the pull request, oldest first.
func (f *fixture) postedReviews() []Review {
	f.t.Helper()
	reviews, err := findMarkers[Review](f.state().Comments[70], "me", kindReview)
	if err != nil {
		f.t.Fatal(err)
	}
	return reviews
}

func (f *fixture) reviewerAttempts() []Attempt {
	var found []Attempt
	for _, a := range f.ledger() {
		if a.Role == config.RoleReviewer {
			found = append(found, a)
		}
	}
	return found
}

// A blocking finding without a ground is refused and the reviewer repairs it in
// the same session. It rejects accepting the finding, a repair that starts a
// fresh session, a repair priced as if it were a full run, and posting a result
// that is still invalid.
func TestUngroundedBlockingFindingGetsTheRepairTurn(t *testing.T) {
	ungrounded := reviewResultJSON(outcomeChanges, blockingAt("a.go", 3, "none", 0))
	repaired := reviewResultJSON(outcomeChanges, blockingAt("a.go", 3, groundRegression, 0))

	t.Run("repaired", func(t *testing.T) {
		h := &scriptedReviewer{results: []string{ungrounded, repaired}}
		f, _ := reviewFixture(t, h, false, "")
		if err := f.runReview(); err != nil {
			t.Fatal(err)
		}

		if len(h.specs) != 2 || h.specs[0].Resume != "" || h.specs[1].Resume != "s1" {
			t.Fatalf("runs = %d, resumes %q then %q, want a fresh run and then s1", len(h.specs), h.specs[0].Resume, h.specs[len(h.specs)-1].Resume)
		}
		if !strings.Contains(h.specs[1].Brief, "findings[0].ground") {
			t.Errorf("repair brief does not name findings[0].ground:\n%s", h.specs[1].Brief)
		}
		reviews := f.postedReviews()
		if len(reviews) != 1 || len(reviews[0].Findings) != 1 || reviews[0].Findings[0].Ground != groundRegression {
			t.Fatalf("posted reviews %+v, want one with the repaired finding", reviews)
		}
		attempts := f.reviewerAttempts()
		if len(attempts) != 1 || attempts[0].Outcome != outcomeChanges {
			t.Fatalf("reviewer ledger entries %+v, want one changes", attempts)
		}
		// 3 tokens for the first run and 2 more for the resumed one, at $1 a token.
		if math.Abs(attempts[0].Cost-5) > 1e-9 {
			t.Errorf("cost = %v, want 5", attempts[0].Cost)
		}
	})

	t.Run("still invalid", func(t *testing.T) {
		h := &scriptedReviewer{results: []string{ungrounded, ungrounded}}
		f, _ := reviewFixture(t, h, false, "")
		if err := f.runReview(); err != nil {
			t.Fatal(err)
		}

		if len(h.specs) != 2 {
			t.Errorf("runs = %d, want exactly one repair turn", len(h.specs))
		}
		if reviews := f.postedReviews(); len(reviews) != 0 {
			t.Errorf("posted %+v, want no review", reviews)
		}
		attempts := f.reviewerAttempts()
		if len(attempts) != 1 || attempts[0].Outcome != outcomeFailed || !strings.Contains(attempts[0].Detail, "findings[0].ground") {
			t.Fatalf("reviewer ledger entries %+v, want one failed naming the problem", attempts)
		}
	})
}

// A first review has no earlier review, so its blocking findings stay wherever
// they are. It rejects applying the later-round rule with no earlier review.
func TestFirstRoundBlockingFindingIsNotDemoted(t *testing.T) {
	h := &scriptedReviewer{results: []string{reviewResultJSON(outcomeChanges, blockingAt("a.go", 9, groundDoneWhen, 0))}}
	f, _ := reviewFixture(t, h, false, "")
	if err := f.runReview(); err != nil {
		t.Fatal(err)
	}

	reviews := f.postedReviews()
	if len(reviews) != 1 || reviews[0].Verdict != outcomeChanges || reviews[0].Findings[0].Severity != severityBlocking || reviews[0].Findings[0].Demoted {
		t.Fatalf("posted %+v, want the blocking finding kept", reviews)
	}
}

// In a later round a blocking finding stands only if it carries an earlier
// blocking finding or lies on a line the head added. The earlier review is of
// the commit before the head, which changes only a.go line 5. It rejects
// demoting by file, counting a context or deleted line as changed, approving
// while a blocking finding remains, and any dependence on the profile.
func TestLaterRoundBlockingFindings(t *testing.T) {
	for _, tc := range []struct {
		name     string
		findings []Finding
		outcome  string
		demoted  []bool
	}{
		{"unchanged line without an earlier finding", []Finding{blockingAt("a.go", 9, groundRule, 0)}, outcomeApprove, []bool{true}},
		{"changed line", []Finding{blockingAt("a.go", 5, groundRule, 0)}, outcomeChanges, []bool{false}},
		{"unchanged line carrying an earlier finding", []Finding{blockingAt("a.go", 9, groundRule, 1)}, outcomeChanges, []bool{false}},
		{"one demoted, one kept", []Finding{blockingAt("a.go", 9, groundRule, 0), blockingAt("a.go", 5, groundRule, 0)}, outcomeChanges, []bool{true, false}},
		{"line next to the change", []Finding{blockingAt("a.go", 4, groundRule, 0)}, outcomeApprove, []bool{true}},
	} {
		for _, profile := range []string{"two/c/low", "one/a/high"} {
			t.Run(tc.name+" earlier by "+profile, func(t *testing.T) {
				h := &scriptedReviewer{results: []string{reviewResultJSON(outcomeChanges, tc.findings...)}}
				f, head := reviewFixture(t, h, true, profile)
				if err := f.runReview(); err != nil {
					t.Fatal(err)
				}

				reviews := f.postedReviews()
				if len(reviews) != 2 {
					t.Fatalf("%d reviews posted, want the earlier one and this one", len(reviews))
				}
				got := reviews[1]
				if got.Head != head || got.Verdict != tc.outcome {
					t.Errorf("review of %s is %s, want %s of %s", got.Head, got.Verdict, tc.outcome, head)
				}
				var demoted []bool
				for _, fd := range got.Findings {
					demoted = append(demoted, fd.Demoted)
					if fd.Demoted != (fd.Severity == severityNit) {
						t.Errorf("finding %+v: demoted and nit disagree", fd)
					}
				}
				if !slices.Equal(demoted, tc.demoted) {
					t.Errorf("demoted = %v, want %v", demoted, tc.demoted)
				}
				body := f.state().Comments[70][1].Body
				if slices.Contains(tc.demoted, true) != strings.Contains(body, "as nits") {
					t.Errorf("comment does not say what it demoted:\n%s", body)
				}
				if attempts := f.reviewerAttempts(); len(attempts) != 1 || attempts[0].Outcome != tc.outcome {
					t.Errorf("ledger %+v, want one reviewer entry %s", attempts, tc.outcome)
				}
			})
		}
	}
}

// A carry that names nothing blocking in the earlier review is refused, as is
// one with no earlier review at all.
func TestRefusalsOfCarries(t *testing.T) {
	earlier := &Review{Findings: []Finding{blockingAt("a.go", 1, groundRule, 0), {Path: "a.go", Line: 2, Severity: severityNit, Body: "n"}}}
	for _, tc := range []struct {
		name    string
		earlier *Review
		finding Finding
		want    string
	}{
		{"no ground", nil, blockingAt("a.go", 1, "none", 0), "findings[0].ground"},
		{"carry without an earlier review", nil, blockingAt("a.go", 1, groundRule, 1), "findings[0].carries"},
		{"carry out of range", earlier, blockingAt("a.go", 1, groundRule, 3), "findings[0].carries"},
		{"carry of a nit", earlier, blockingAt("a.go", 1, groundRule, 2), "findings[0].carries"},
		{"valid carry", earlier, blockingAt("a.go", 1, groundRule, 1), ""},
		{"nit is never refused", earlier, Finding{Severity: severityNit, Ground: "none", Carries: 9}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := refusals([]Finding{tc.finding}, tc.earlier)
			if (tc.want == "") != (len(got) == 0) || (tc.want != "" && !strings.HasPrefix(got[0], tc.want)) {
				t.Errorf("refusals = %q, want %q", got, tc.want)
			}
		})
	}
}

// settle demotes nothing when the diff could not be read, which keeps the
// reviewer's verdict.
func TestSettleWithoutADiffDemotesNothing(t *testing.T) {
	earlier := &Review{Findings: []Finding{blockingAt("a.go", 1, groundRule, 0)}}
	got := settle(reviewerResult{Verdict: outcomeChanges, Findings: []Finding{blockingAt("a.go", 9, groundRule, 0)}}, earlier, nil)
	if got.Verdict != outcomeChanges || got.Findings[0].Demoted {
		t.Errorf("settled %+v, want it unchanged", got)
	}
}

// The added lines are the new side of each hunk: an omitted count is one line,
// a count of 0 is none, and a renamed file is read under its new name. It
// rejects off-by-one ranges and reading the old side.
func TestAddedLines(t *testing.T) {
	diff := strings.Join([]string{
		"diff --git a/a.go b/a.go",
		"index 1..2 100644",
		"--- a/a.go",
		"+++ b/a.go",
		"@@ -3 +3 @@ func f() {",
		"-old",
		"+new",
		"@@ -7,2 +7,3 @@",
		"-x",
		"-y",
		"+++ b/not-a-file",
		"+q",
		"+r",
		"@@ -20,2 +22,0 @@",
		"-gone",
		"-gone",
		"diff --git a/old.go b/new.go",
		"similarity index 90%",
		"rename from old.go",
		"rename to new.go",
		"--- a/old.go",
		"+++ b/new.go",
		"@@ -1,5 +40,3 @@",
		"-a",
		"+b",
	}, "\n")

	want := map[string]map[int]bool{
		"a.go":   {3: true, 7: true, 8: true, 9: true},
		"new.go": {40: true, 41: true, 42: true},
	}
	got := addedLines(diff)
	if !maps.EqualFunc(got, want, maps.Equal) {
		t.Errorf("added = %v, want %v", got, want)
	}
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}
