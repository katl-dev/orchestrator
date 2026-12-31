package review

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/brief"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/jobstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/judges"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
	"github.com/katl-dev/orchestrator/roles"
)

// changedLine5 is a zero-context diff in which a.go gains only line 5.
const changedLine5 = "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -5 +5 @@\n-line 5\n+line five\n"

type asked struct {
	role string
	turn jobs.Turn
}

// reviewRun is everything one run of the job is lent: a head whose files have a
// hundred lines, agents that answer in order, and the little the job takes from
// the issue and from filing.
//
// Deliberate duplication: jobstest.Replies and jobstest.ReviewResultJSON lend
// the job the same and write the same results. This one also keeps each turn's
// role and fails on a turn past the script.
type reviewRun struct {
	*jobstest.Context
	jobstest.Head

	cfg     *config.Config
	replies []string
	asked   []asked

	changes    string // since the earlier review
	dependants []github.Issue
	archDrafts []issue.Draft
	draftLimit int               // 0 for none
	refuses    map[string]string // why filing refuses a draft, by title
}

func newRun(t *testing.T, replies ...string) *reviewRun {
	t.Helper()
	r := &reviewRun{
		replies: replies,
		Context: &jobstest.Context{},
		cfg: &config.Config{
			Models: map[string]config.Model{
				"one/a": {Family: "x"},
				"one/b": {Family: "y"},
				"two/c": {Family: "x"},
				"two/d": {Family: "y"},
			},
			Roles: map[string]config.RoleSpec{
				config.RoleReviewer:      {Profiles: []string{"two/c/low"}},
				config.RoleRiskyReviewer: {Profiles: []string{"two/c/low"}},
				config.RoleChecker:       {Profiles: []string{"two/c/low"}},
			},
			Templates: map[string]*roles.Template{
				config.RoleReviewer:      loadTemplate(t, "reviewer"),
				config.RoleRiskyReviewer: loadTemplate(t, "reviewer"),
				config.RoleChecker:       loadTemplate(t, "checker"),
			},
		},
	}
	r.Answer = func(rec *ledger.Attempt, t jobs.Turn) (jobs.Reply, error) {
		r.asked = append(r.asked, asked{rec.Role, t})
		if len(r.asked) > len(r.replies) {
			return jobs.Reply{}, fmt.Errorf("turn %d is not scripted", len(r.asked))
		}
		return jobs.Reply{Result: []byte(r.replies[len(r.asked)-1]), Session: "s1"}, nil
	}
	return r
}

func (r *reviewRun) ChangesSince(context.Context, string, string) (string, error) {
	return r.changes, nil
}

// ChangeAdded treats every line of the changes as the pull request's own, so a
// fake review caps only what the diff since the earlier head decides.
func (r *reviewRun) ChangeAdded(context.Context, string, string) (map[string]map[int]bool, error) {
	return gitws.AddedLines(r.changes), nil
}

func (*reviewRun) IssueText(context.Context, issue.Snapshot) (string, error) { return "", nil }

func (*reviewRun) PlanHistory(context.Context, int, *issue.Plan, string) issue.PlanHistory {
	return issue.PlanHistory{}
}

func (r *reviewRun) OpenDependants(context.Context, int) ([]github.Issue, error) {
	return r.dependants, nil
}

func (*reviewRun) Render(_, text string) (string, bool) { return text, true }

func (*reviewRun) WriteOpenBlockerChains(*brief.Brief, []issue.Draft) {}

func (r *reviewRun) PreviewArchitectureDrafts(context.Context, *issue.Snapshot) ([]issue.Draft, error) {
	return r.archDrafts, nil
}

func (r *reviewRun) CheckDraft(_ context.Context, _ int, d issue.Draft) (string, error) {
	return r.refuses[d.Title], nil
}

func (r *reviewRun) CheckDraftCount(count int) error {
	if r.draftLimit > 0 && count > r.draftLimit {
		return fmt.Errorf("%d drafts; the limit is %d", count, r.draftLimit)
	}
	return nil
}

// run reviews o and returns what the job's update stores: the review, nil when
// there is none, and the attempts.
func (r *reviewRun) run(t *testing.T, o issue.Snapshot) (*issue.Review, []ledger.Attempt) {
	t.Helper()
	return r.runWithTree(t, o, r)
}

func (r *reviewRun) runWithTree(t *testing.T, o issue.Snapshot, git tree) (*issue.Review, []ledger.Attempt) {
	t.Helper()
	get := func() *config.Config { return r.cfg }
	job := New(get, func() string { return "main" }, slog.New(slog.DiscardHandler), judges.New(get), git, r, r, r, r)
	update, err := job.Run(t.Context(), r.Context, o)
	if err != nil {
		t.Fatal(err)
	}
	var doc issue.Document
	if err := update.Apply(o.Issue.Number, &doc); err != nil {
		t.Fatal(err)
	}
	pr := doc.PullRequests[o.PR.Number]
	return pr.LatestReview(), doc.Ledger.Attempts
}

func snapshot(attempts ...ledger.Attempt) issue.Snapshot {
	pr := &github.PR{Number: 70, State: "open", Draft: true}
	pr.Head.SHA = "head"
	return issue.Snapshot{
		Issue:  github.Issue{Number: 7, State: "open"},
		PR:     pr,
		Ledger: ledger.Ledger{Attempts: attempts},
	}
}

// laterRound is a head that changes only a.go line 5 since a review that
// recorded the findings.
func laterRound(t *testing.T, earlier []issue.Finding, replies ...string) (*reviewRun, issue.Snapshot) {
	t.Helper()
	r := newRun(t, replies...)
	r.changes = changedLine5
	o := snapshot()
	o.Review = &issue.Review{Head: "earlier", Verdict: ledger.OutcomeChanges, Findings: earlier}
	return r, o
}

func finding(line int) templateFinding {
	return templateFinding{
		At:          ledger.Location{Path: "a.go", Line: line},
		Question:    reviewpolicy.Defect,
		Origin:      reviewpolicy.Change,
		Trigger:     reviewpolicy.Ordinary,
		Consequence: reviewpolicy.WrongResult,
		Effect:      fmt.Sprintf("Case %d fails.", line),
		OnMain:      "The prior behaviour holds.",
		Elsewhere:   []ledger.Location{},
		Evidence:    "The cited line shows it.",
		Title:       "Address the finding",
		DoneWhen:    "The cited case works.",
	}
}

func carrying(line, number int) templateFinding {
	f := finding(line)
	n := strconv.Itoa(number)
	f.Carries = &n
	return f
}

// coinciding is a finding that files a follow-up instead of blocking.
func coinciding(line int) templateFinding {
	f := finding(line)
	f.Trigger = reviewpolicy.Coinciding
	return f
}

func nit(line int) templateFinding {
	f := finding(line)
	f.Consequence = reviewpolicy.Cosmetic
	text := "line"
	f.Edit = []issue.TemplateLineEdit{{At: f.At, Text: &text, Replace: []string{"Line"}}}
	return f
}

func encode(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func reported(t *testing.T, findings ...templateFinding) string {
	t.Helper()
	return encode(t, templateReview{Summary: "s", Findings: append([]templateFinding{}, findings...)})
}

// confirming gives each finding a check that confirms its reported facts.
func confirming(findings ...templateFinding) []templateCheck {
	var checks []templateCheck
	for i, f := range findings {
		checks = append(checks, templateCheck{
			Finding:     strconv.Itoa(i + 1),
			Holds:       "yes",
			Reason:      "The code shows the behaviour.",
			Origin:      f.Origin,
			Trigger:     f.Trigger,
			Consequence: f.Consequence,
			Confirmed:   f.Elsewhere,
		})
	}
	return checks
}

func checked(t *testing.T, checks ...templateCheck) string {
	t.Helper()
	return encode(t, map[string][]templateCheck{"checks": checks})
}

const refutation = `{"checks":[{"finding":"1","holds":"no","reason":"The branch is unreachable.","origin":null,"trigger":null,"consequence":null,"confirmed":null,"duplicate":null,"group":null}]}`

func recorded(line int, severity string) issue.Finding {
	return issue.Finding{Location: ledger.Location{Path: "a.go", Line: line}, Severity: severity, Body: "earlier"}
}

func contains(t *testing.T, text string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in:\n%s", want, text)
		}
	}
}

// A first review has no earlier review, so its blocking findings stay wherever
// they are. It rejects applying the later-round rule with no earlier review.
func TestFirstRoundBlockingFindingIsNotCapped(t *testing.T) {
	f := finding(9)
	r := newRun(t, reported(t, f), checked(t, confirming(f)...))

	got, _ := r.run(t, snapshot())

	if got.Verdict != ledger.OutcomeChanges || got.Findings[0].Severity != issue.SeverityBlocking || got.Findings[0].Capped {
		t.Errorf("review = %+v, want the blocking finding kept", got)
	}
}

// In a later round a blocking finding stands only if it carries an earlier
// block or lies on a line the head added. It rejects capping by file, counting
// an unchanged line as changed and approving while a blocking finding remains.
func TestLaterRoundBlockingFindings(t *testing.T) {
	earlier := []issue.Finding{recorded(1, issue.SeverityNit), recorded(2, issue.SeverityBlocking)}
	for _, tc := range []struct {
		name     string
		findings []templateFinding
		outcome  string
		capped   []bool
	}{
		{"unchanged line without an earlier finding", []templateFinding{finding(9)}, ledger.OutcomeApprove, []bool{true}},
		{"changed line", []templateFinding{finding(5)}, ledger.OutcomeChanges, []bool{false}},
		{"unchanged line carrying an earlier block", []templateFinding{carrying(9, 2)}, ledger.OutcomeChanges, []bool{false}},
		{"one capped, one kept", []templateFinding{finding(9), finding(5)}, ledger.OutcomeChanges, []bool{true, false}},
		{"line next to the change", []templateFinding{finding(4)}, ledger.OutcomeApprove, []bool{true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, o := laterRound(t, earlier, reported(t, tc.findings...), checked(t, confirming(tc.findings...)...))

			got, attempts := r.run(t, o)

			if got.Head != "head" || got.Verdict != tc.outcome || attempts[0].Outcome != tc.outcome {
				t.Errorf("review of %s is %s, attempt %s, want %s", got.Head, got.Verdict, attempts[0].Outcome, tc.outcome)
			}
			var capped []bool
			for _, fd := range got.Findings {
				capped = append(capped, fd.Capped)
				if fd.Capped != (fd.Severity == issue.SeverityFollowUp) {
					t.Errorf("finding %+v: capped and follow-up disagree", fd)
				}
			}
			if !slices.Equal(capped, tc.capped) {
				t.Errorf("capped = %v, want %v", capped, tc.capped)
			}
			if body := issue.RenderReview(*got); slices.Contains(tc.capped, true) != strings.Contains(body, "capped because") {
				t.Errorf("review does not say what it capped:\n%s", body)
			}
		})
	}
}

// Reject capping an unchanged finding carrying a recorded block.
func TestLaterRoundCarriesRecordedBlock(t *testing.T) {
	prior := recorded(9, issue.SeverityFollowUp)
	prior.Disposition = reviewpolicy.Block
	f := carrying(9, 1)
	r, o := laterRound(t, []issue.Finding{prior}, reported(t, f), checked(t, confirming(f)...))

	got, _ := r.run(t, o)

	if got.Verdict != ledger.OutcomeChanges || got.Findings[0].Disposition != reviewpolicy.Block || got.Findings[0].Capped {
		t.Errorf("review = %+v, want an uncapped block", got)
	}
}

// Reject promoting a capped follow-up when a later round reports it again.
func TestLaterRoundCarriesCappedFollowUp(t *testing.T) {
	prior := recorded(9, issue.SeverityFollowUp)
	prior.Disposition, prior.Capped = reviewpolicy.FollowUp, true
	f := carrying(9, 1)
	r, o := laterRound(t, []issue.Finding{prior}, reported(t, f), checked(t, confirming(f)...))

	got, _ := r.run(t, o)

	fd := got.Findings[0]
	if got.Verdict != ledger.OutcomeApprove || fd.Carries != 1 || fd.Disposition != reviewpolicy.FollowUp || !fd.Capped || fd.Draft == nil {
		t.Errorf("review = %+v, want the capped follow-up and a draft", got)
	}
}

// Reject numbers past the complete earlier findings list and accept the
// blocker's number in that list, including the nit before it.
func TestCarriedFindingUsesItsNumberAmongAllFindings(t *testing.T) {
	earlier := []issue.Finding{recorded(1, issue.SeverityNit), recorded(2, issue.SeverityBlocking)}
	f := carrying(2, 2)
	r, o := laterRound(t, earlier, reported(t, carrying(2, 3)), reported(t, f), checked(t, confirming(f)...))

	got, _ := r.run(t, o)

	if len(r.asked) != 3 || r.asked[1].turn.Session != "s1" {
		t.Fatalf("turns = %+v, want a repair turn", r.asked)
	}
	contains(t, r.asked[1].turn.Text, "findings[0].carries")
	contains(t, r.asked[0].turn.Text, "[1] nit", "[2] blocking")
	if got.Verdict != ledger.OutcomeChanges || len(got.Findings) != 1 || got.Findings[0].Carries != 2 {
		t.Errorf("review = %+v, want it to carry finding 2", got)
	}
}

// A later finder and checker see the same numbered earlier findings, including
// follow-ups, so the finder can carry them into the review that will be filed.
func TestLaterRoundCarriesEarlierFollowUp(t *testing.T) {
	prior := recorded(3, issue.SeverityFollowUp)
	prior.Disposition = reviewpolicy.FollowUp
	prior.Draft = &issue.Draft{Key: "lease-parser", Title: "Parse the lease file"}
	prior.Verified = &issue.VerifiedFinding{Trigger: reviewpolicy.Coinciding, Title: "Parse the lease file", DoneWhen: "Handle coinciding events."}
	earlier := []issue.Finding{prior, recorded(1, issue.SeverityNit), recorded(2, issue.SeverityBlocking)}
	followUp := coinciding(3)
	followUp.Carries = carrying(3, 1).Carries
	findings := []templateFinding{carrying(2, 3), followUp}
	// The earlier review's [1] is a follow-up, while current finding 1 blocks.
	// A duplicate citing 1 cannot suppress current finding 2.
	checks := confirming(findings...)
	duplicate := "1"
	checks[1].Duplicate = &duplicate
	r, o := laterRound(t, earlier, reported(t, findings...), checked(t, checks...))

	got, _ := r.run(t, o)

	for _, a := range r.asked {
		contains(t, a.turn.Text, "[1] follow-up", "[3] blocking", "Parse the lease file", "Handle coinciding events.")
	}
	contains(t, r.asked[1].turn.Text, "Use these numbers only to interpret `carries`", "Use the numbers below for `finding` and for numeric `duplicate`")
	if got.Verdict != ledger.OutcomeChanges || len(got.Findings) != 2 ||
		got.Findings[0].Carries != 3 || got.Findings[1].Carries != 1 || got.Findings[1].Draft == nil {
		t.Errorf("review = %+v, want a blocker carrying finding 3 and a follow-up carrying finding 1", got)
	}
}

// Deciding before verification would block on the finder's ordinary trigger,
// including on a line the fix added. Keeping a refuted finding would also block.
func TestReviewUsesVerifiedFindings(t *testing.T) {
	f := finding(5)
	corrected := confirming(f)
	corrected[0].Trigger = reviewpolicy.Coinciding
	for _, tc := range []struct {
		name, checks   string
		later, refuted bool
	}{
		{name: "corrected trigger", checks: checked(t, corrected...)},
		{name: "corrected trigger on a fix line", checks: checked(t, corrected...), later: true},
		{name: "refuted", checks: refutation, refuted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, o := newRun(t, reported(t, f), tc.checks), snapshot()
			if tc.later {
				r, o = laterRound(t, nil, reported(t, f), tc.checks)
			}

			got, _ := r.run(t, o)

			if len(r.asked) != 2 || r.asked[1].role != config.RoleChecker || r.asked[1].turn.Schema != nil {
				t.Fatalf("turns = %+v, want the checker under its role's schema after the finder", r.asked)
			}
			contains(t, r.asked[1].turn.Text, "Finding 1", "a.go")
			if tc.later && r.asked[1].turn.Files["changes.patch"] != changedLine5 {
				t.Errorf("checker did not get the fix's diff: %q", r.asked[1].turn.Files)
			}
			comment := issue.RenderReview(*got)
			if got.Verdict != ledger.OutcomeApprove {
				t.Fatalf("review = %+v, want an approval", got)
			}
			if tc.refuted {
				if len(got.Findings) != 0 || len(got.Refuted) != 1 || got.Refuted[0].Path != "a.go" {
					t.Fatalf("review kept a refuted finding: %+v", got)
				}
				contains(t, comment, "did not hold", "The branch is unreachable.")
				return
			}
			fd := got.Findings[0]
			if len(followUpDrafts(got.Findings)) != 1 || fd.Disposition != reviewpolicy.FollowUp || fd.Capped ||
				fd.Verified == nil || fd.Verified.Trigger != reviewpolicy.Coinciding {
				t.Errorf("finding = %+v, want a follow-up on verified coinciding events", fd)
			}
			contains(t, comment, "**follow-up**")
		})
	}
}

// Rejects accepting an invalid finding, a repair in a fresh session, and
// storing a result that is still invalid.
func TestInvalidFindingIsRefusedAfterOneRepair(t *testing.T) {
	invalid := strings.Replace(reported(t, finding(3)), `"trigger":"ordinary"`, `"trigger":null`, 1)
	r := newRun(t, invalid, invalid)

	got, attempts := r.run(t, snapshot())

	if len(r.asked) != 2 || r.asked[1].turn.Session != "s1" {
		t.Fatalf("turns = %+v, want exactly one repair turn in s1", r.asked)
	}
	contains(t, r.asked[1].turn.Text, "findings[0].trigger")
	if got != nil || len(attempts) != 1 || attempts[0].Outcome != ledger.OutcomeFailed || !attempts[0].Refused ||
		!strings.Contains(attempts[0].Detail, "findings[0].trigger") {
		t.Errorf("review = %+v, attempts = %+v, want one refused attempt naming the problem", got, attempts)
	}
}

// A partial or unknown check cannot decide any finding. The checker gets one
// turn in its own session to repair it, and a second refusal leaves no review.
func TestCheckerRefusalGetsOneRepair(t *testing.T) {
	findings := []templateFinding{finding(1), finding(2)}
	raw := reported(t, findings...)
	good := checked(t, confirming(findings...)...)
	for _, tc := range []struct {
		name, bad, problem string
	}{
		{name: "missing", bad: checked(t, confirming(findings...)[0]), problem: "missing check for finding 2"},
		{name: "unknown", bad: strings.Replace(good, `"finding":"2"`, `"finding":"9"`, 1), problem: "checks[1].finding"},
	} {
		for _, repair := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/repaired=%t", tc.name, repair), func(t *testing.T) {
				corrected := tc.bad
				if repair {
					corrected = good
				}
				r := newRun(t, raw, tc.bad, corrected)

				got, attempts := r.run(t, snapshot())

				if len(r.asked) != 3 || r.asked[1].turn.Session != "" || r.asked[2].turn.Session != "s1" {
					t.Fatalf("turns = %+v, want one same-session checker repair", r.asked)
				}
				contains(t, r.asked[2].turn.Text, tc.problem)
				if len(attempts) != 2 || attempts[0].Role != config.RoleReviewer || attempts[1].Role != config.RoleChecker {
					t.Fatalf("attempts = %+v, want finder then checker", attempts)
				}
				if repair {
					if got == nil || got.Verdict != ledger.OutcomeChanges || attempts[1].Outcome != ledger.OutcomeVerified {
						t.Errorf("repaired checks gave review %+v and attempts %+v", got, attempts)
					}
				} else if got != nil || attempts[0].Outcome != ledger.OutcomeFailed || attempts[0].Detail != "checker failed" ||
					attempts[1].Outcome != ledger.OutcomeFailed || !attempts[1].Refused || !strings.Contains(attempts[1].Detail, tc.problem) {
					t.Errorf("a second refusal gave review %+v and attempts %+v", got, attempts)
				}
			})
		}
	}
}

// An overlong line must trigger a field-specific repair, and only the corrected
// result may reach the next step. The role's template says how to shorten it.
func TestOverlongFieldsAreRepaired(t *testing.T) {
	const limit = "one line of at most 120 characters"
	long := strings.Repeat("a", 121)
	f := finding(1)
	overlong := f
	overlong.DoneWhen = long

	t.Run("finder's done_when", func(t *testing.T) {
		r := newRun(t, reported(t, overlong), reported(t, f), checked(t, confirming(f)...))

		got, attempts := r.run(t, snapshot())

		if len(r.asked) != 3 || r.asked[1].turn.Session != "s1" || r.asked[2].turn.Session != "" {
			t.Fatalf("turns = %+v, want finder, repair and checker", r.asked)
		}
		contains(t, r.asked[1].turn.Text, "findings[0].done_when", "120")
		contains(t, r.asked[2].turn.Text, f.DoneWhen)
		if strings.Contains(r.asked[2].turn.Text, long) || got == nil || attempts[1].Outcome != ledger.OutcomeVerified {
			t.Errorf("review = %+v, checker brief = %s, want only the corrected criterion", got, r.asked[2].turn.Text)
		}
		tmpl := r.cfg.Templates[config.RoleReviewer]
		contains(t, tmpl.CommonBody+tmpl.Body, limit, "rewrite that field well under the limit")
	})

	t.Run("checker's reason", func(t *testing.T) {
		checks := confirming(f)
		checks[0].Reason = long
		bad := checked(t, checks...)
		r := newRun(t, reported(t, f), bad, checked(t, confirming(f)...))

		got, attempts := r.run(t, snapshot())

		if len(r.asked) != 3 || r.asked[2].turn.Session != "s1" {
			t.Fatalf("turns = %+v, want finder, checker and repair", r.asked)
		}
		contains(t, r.asked[2].turn.Text, "checks[0].reason", "120")
		if got == nil || got.Verdict != ledger.OutcomeChanges || attempts[1].Outcome != ledger.OutcomeVerified {
			t.Errorf("review = %+v, attempts = %+v, want a verified checker", got, attempts)
		}
		tmpl := r.cfg.Templates[config.RoleChecker]
		contains(t, tmpl.CommonBody+tmpl.Body, limit, "rewrite that reason as a shorter causal clause")
	})
}

// Per-finding checks run before verification, even on a finding that would
// block. An unfileable draft gets the finder a repair turn.
func TestFindingDraftRefusalGetsFinderRepair(t *testing.T) {
	f := finding(1)
	noTitle, noCriterion := f, f
	noTitle.Title, noCriterion.DoneWhen = " ", " "
	unfileable := f
	unfileable.Title = "A title filing refuses"
	for _, tc := range []struct {
		name    string
		invalid templateFinding
		problem string
	}{
		{"title", noTitle, "title"},
		{"done when", noCriterion, "done_when"},
		{"filing", unfileable, "draft cannot be filed: taken"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRun(t, reported(t, tc.invalid), reported(t, f), checked(t, confirming(f)...))
			r.refuses = map[string]string{unfileable.Title: "taken"}

			got, _ := r.run(t, snapshot())

			if len(r.asked) != 3 || r.asked[1].turn.Session != "s1" || r.asked[1].role != config.RoleReviewer || got == nil {
				t.Fatalf("turns = %+v, review = %+v, want one finder repair before a recorded review", r.asked, got)
			}
			contains(t, r.asked[1].turn.Text, tc.problem, "findings[0]")
		})
	}
}

// A spike review can verify a follow-up finding without creating a draft, and
// judges the report against the investigation and what waits on it now.
func TestSpikeReviewDoesNotDraftFollowUpFindings(t *testing.T) {
	f := coinciding(2)
	r := newRun(t, reported(t, f), checked(t, confirming(f)...))
	r.dependants = []github.Issue{{Number: 10, Title: "Release image"}, {Number: 11, Title: "Publish cache metrics"}}
	o := snapshot(ledger.Attempt{
		Role:       config.RoleInvestigator,
		Head:       "head",
		Outcome:    ledger.OutcomeDone,
		Answer:     "The experiment established the limit.",
		Dependants: []int{10},
		Followups: []ledger.Followup{
			{Key: "measure-cache", Kind: issue.DraftTask, Title: "Measure eviction", Body: "Count evictions.", Blocks: []int{10}},
			{Key: "state-retention", Kind: issue.DraftDesign, Title: "Define retention", Body: "State how long.", After: []int{1}},
		},
	})
	o.Author = config.RoleInvestigator

	got, _ := r.run(t, o)

	if len(r.asked) != 2 {
		t.Fatalf("turns = %+v, want a finder and checker", r.asked)
	}
	contains(t, r.asked[1].turn.Text,
		"The experiment established the limit.", "Count evictions.", "State how long.",
		"Blocks: [10]. After: [].", "Blocks: []. After: [1].",
		"#11 Publish cache metrics (linked after the report was briefed)",
	)
	if len(got.Findings) != 1 || got.Findings[0].Disposition != reviewpolicy.FollowUp || len(followUpDrafts(got.Findings)) != 0 {
		t.Errorf("review = %+v, want one follow-up finding without a draft", got)
	}
}

// An unchanged plan's draft cannot suppress a finding, and a collision with
// the writer's key is resolved by Kindling without a finder repair.
func TestReviewDuplicateAndGeneratedKeyUseTheDraftsInForce(t *testing.T) {
	f := coinciding(1)
	checks := confirming(f)
	planOnly := "plan-only"
	checks[0].Duplicate = &planOnly
	r := newRun(t, reported(t, f), checked(t, checks...), checked(t, confirming(f)...))
	o := snapshot()
	o.HeadFollowUps = []issue.Draft{{Key: "review-finding-1", Title: "Parse the lease file"}}

	got, _ := r.run(t, o)

	if len(r.asked) != 3 || r.asked[2].role != config.RoleChecker || r.asked[2].turn.Session != "s1" {
		t.Fatalf("turns = %+v, want only the checker to repair the citation", r.asked)
	}
	contains(t, r.asked[1].turn.Text, "review-finding-1")
	contains(t, r.asked[2].turn.Text, "checks[0].duplicate")
	if drafts := followUpDrafts(got.Findings); len(drafts) != 1 || drafts[0].Key != "review-finding-1-2" {
		t.Errorf("drafts = %+v, want a distinct generated key", drafts)
	}
}

// These checks reject a batch cap, drafting each finding separately, drafting a
// duplicate, omitting a confirmed site or copying an unconfirmed site.
func TestReviewGroupsFollowUps(t *testing.T) {
	var findings []templateFinding
	for i := 1; i <= 6; i++ {
		f := finding(i)
		f.Title = fmt.Sprintf("Correct review case %d", i)
		findings = append(findings, f)
	}
	site := ledger.Location{Path: "kindling/confirmed.go", Line: 7}
	findings[0].Elsewhere = []ledger.Location{site, {Path: "unconfirmed.go", Line: 8}}
	checks := confirming(findings...)
	group, duplicate := "wider failure", "1"
	for i := range checks {
		checks[i].Trigger, checks[i].Confirmed = reviewpolicy.Coinciding, []ledger.Location{}
	}
	checks[0].Confirmed, checks[0].Group, checks[1].Group = []ledger.Location{site}, &group, &group
	checks[2].Duplicate = &duplicate
	slices.Reverse(checks) // The first member and its key follow finder order.
	r := newRun(t, reported(t, findings...), checked(t, checks...))
	r.draftLimit = 4

	got, _ := r.run(t, snapshot())

	drafts := followUpDrafts(got.Findings)
	if got.Verdict != ledger.OutcomeApprove || len(got.Findings) != 6 || got.FilingWarning != "" ||
		got.Findings[0].Disposition != reviewpolicy.ArchitectureFollowUp || len(drafts) != 4 {
		t.Fatalf("review = %+v, want six verified findings in four drafts", got)
	}
	contains(t, issue.RenderReview(*got), "Covered by finding 1 at a.go:1 in this review.")
	grouped := drafts[0]
	contains(t, grouped.Body, "a.go:1", "a.go:2", "kindling/confirmed.go:7", "Case 1 fails.", "Case 2 fails.", "The cited line shows it.")
	if grouped.Key != "review-finding-1" || strings.Contains(grouped.Body, "unconfirmed.go") || strings.Count(grouped.Body, issue.DoneWhenHeading) != 1 {
		t.Errorf("grouped draft has the wrong key, sites or Done-when: %+v", grouped)
	}
}

// A duplicate must never drop work when its target lacks a draft.
func TestReviewKeepsDuplicatesWithoutDraftTargets(t *testing.T) {
	findings := []templateFinding{nit(1), coinciding(2)}
	for _, refute := range []bool{false, true} {
		t.Run(fmt.Sprintf("refute=%t", refute), func(t *testing.T) {
			checks := confirming(findings...)
			var first any = checks[0]
			if refute {
				first = json.RawMessage(`{"finding":"1","holds":"no","reason":"The suggested name is already used.","origin":null,"trigger":null,"consequence":null,"confirmed":null,"duplicate":null,"group":null}`)
			}
			duplicate := "1"
			checks[1].Duplicate = &duplicate
			r := newRun(t, reported(t, findings...), encode(t, map[string][]any{"checks": {first, checks[1]}}))

			got, _ := r.run(t, snapshot())

			if got.Verdict != ledger.OutcomeApprove || len(followUpDrafts(got.Findings)) != 1 {
				t.Errorf("review = %+v, want an approval with one draft", got)
			}
		})
	}
}

// Filing excludes a draft that stands for more than its own finding, which it
// can only do if the draft names every site it covers.
func TestDraftNamesTheSitesItCovers(t *testing.T) {
	confirmed := ledger.Location{Path: "lease_test.go", Line: 3}
	for _, mode := range []string{"ordinary", "capped", "architectural", "transitive"} {
		t.Run(mode, func(t *testing.T) {
			first, second := "1", "2"
			findings := []templateFinding{coinciding(1), coinciding(2)}
			want := []ledger.Location{findings[1].At}
			if mode == "architectural" {
				findings[1].Elsewhere = []ledger.Location{confirmed}
				want = append(want, confirmed)
			}
			if mode == "transitive" {
				findings = append(findings, coinciding(3))
				want = append(want, findings[2].At)
			}
			checks := confirming(findings...)
			checks[1].Duplicate = &first
			if mode == "transitive" {
				checks[2].Duplicate = &second
			}
			r, o := newRun(t), snapshot()
			if mode == "capped" {
				checks[1].Trigger = reviewpolicy.Ordinary
				r, o = laterRound(t, nil)
			}
			r.replies = []string{reported(t, findings...), checked(t, checks...)}

			got, _ := r.run(t, o)

			drafts := followUpDrafts(got.Findings)
			if got.Verdict != ledger.OutcomeApprove || len(drafts) != 1 || !slices.Equal(got.Findings[0].DraftEvidence.CoveredSites, want) {
				t.Errorf("review = %+v, want one draft covering %v", got, want)
			}
		})
	}
}

// A review discloses the combined filing limit while keeping its approval and
// every draft. Rejects counting only the review's own drafts.
func TestReviewWarnsWhenCombinedDraftsExceedLimit(t *testing.T) {
	f := coinciding(1)
	r := newRun(t, reported(t, f), checked(t, confirming(f)...))
	r.draftLimit = 2
	r.archDrafts = []issue.Draft{{Key: "arch"}}
	o := snapshot()
	o.HeadFollowUps = []issue.Draft{{Key: "lease-parser"}}

	got, _ := r.run(t, o)

	if got.Verdict != ledger.OutcomeApprove || len(followUpDrafts(got.Findings)) != 1 || got.FilingWarning != "3 drafts; the limit is 2" {
		t.Errorf("review = %+v, want an approval warning of three drafts", got)
	}
}

// A null low_risk sends the findings to the checker. Applying the finder's
// facts directly would request changes even though the checker refutes them.
func TestRiskyReviewerCanKeepTheChange(t *testing.T) {
	raw := strings.Replace(reported(t, finding(1)), `{"summary"`, `{"low_risk":null,"summary"`, 1)
	r := newRun(t, raw, refutation)
	o := snapshot()
	o.Risk.Judged = &ledger.Attempt{Outcome: ledger.OutcomeRisky, Detail: "It could skip a review."}

	got, _ := r.run(t, o)

	if !got.Risky || got.Verdict != ledger.OutcomeApprove || len(got.Refuted) != 1 {
		t.Errorf("review = %+v, want a risky approval with a refuted finding", got)
	}
	if len(r.asked) != 2 || !strings.Contains(string(r.asked[0].turn.Schema), `"low_risk"`) || r.asked[1].turn.Schema != nil {
		t.Errorf("turns = %+v, want low_risk offered to the finder alone", r.asked)
	}
}

// The hand-back is not a review. Rejects reading its empty findings as an
// approval, and a repair turn that loses the field.
func TestLowRiskHandsBackWithoutAReview(t *testing.T) {
	handBack := func(raw string) string {
		return strings.Replace(raw, `{"summary"`, `{"low_risk":"Only wording changes.","summary"`, 1)
	}
	r := newRun(t, handBack(reported(t, finding(1))), handBack(reported(t)))
	o := snapshot()
	o.Risk.Judged = &ledger.Attempt{Outcome: ledger.OutcomeRisky, Detail: "Ask @maintainer."}

	got, attempts := r.run(t, o)

	if got != nil || len(attempts) != 1 || attempts[0].Outcome != ledger.OutcomeLowRisk || attempts[0].Detail != "Only wording changes." {
		t.Fatalf("review = %+v, attempts = %+v, want only a low_risk attempt", got, attempts)
	}
	contains(t, r.asked[0].turn.Text, "Ask @\u200bmaintainer.", "set `low_risk`")
	if len(r.asked) != 2 || !strings.Contains(string(r.asked[1].turn.Schema), `"low_risk"`) {
		t.Errorf("turns = %+v, want the repair to keep the field", r.asked)
	}
}

// Rejects hiding that a judge shares the writer's family, and reporting it when
// it does not.
func TestReviewDisclosesModelFamily(t *testing.T) {
	for _, tc := range []struct {
		name, writer, checker, note string
		oneFamily, checkerSame      bool
	}{
		{name: "same family", writer: "two/c/low", checker: "two/d/low", note: "**Same model family.**", oneFamily: true},
		{name: "other family", writer: "two/c/low", checker: "two/d/low"},
		{name: "only checker shares family", writer: "two/c/low", checker: "two/c/low", checkerSame: true},
		{name: "one configured family differs from writer", writer: "two/d/low", checker: "two/c/low", oneFamily: true},
		{name: "unknown family", writer: "gone/e/low", checker: "two/c/low", note: "**Model family unknown.**"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := nit(1)
			r := newRun(t, reported(t, f), checked(t, confirming(f)...))
			reviewers := []string{"one/a/low", "one/b/low"}
			if tc.oneFamily {
				reviewers = []string{"one/a/low", "two/c/low"}
			}
			checkers := []string{"two/c/low", "two/d/low"}
			if tc.checkerSame {
				checkers = []string{tc.checker}
			}
			r.cfg.Roles[config.RoleReviewer] = config.RoleSpec{Profiles: reviewers}
			r.cfg.Roles[config.RoleChecker] = config.RoleSpec{Profiles: checkers}

			got, attempts := r.run(t, snapshot(ledger.Attempt{
				Role:    config.RoleImplementer,
				Profile: tc.writer,
				Head:    "head",
				Outcome: ledger.OutcomeDone,
			}))

			// The snapshot's ledger is not the document's, so these are the
			// review's own attempts.
			if checker := attempts[len(attempts)-1]; checker.Role != config.RoleChecker || checker.Profile != tc.checker {
				t.Errorf("checker = %+v, want %s", checker, tc.checker)
			}
			body := issue.RenderReview(*got)
			if strings.Contains(body, "**Checker used the author's model family.**") != tc.checkerSame {
				t.Errorf("unexpected checker family disclosure:\n%s", body)
			}
			for _, note := range []string{"**Same model family.**", "**Model family unknown.**"} {
				if strings.Contains(body, note) != (note == tc.note) {
					t.Errorf("unexpected %s disclosure:\n%s", note, body)
				}
			}
		})
	}
}

// Rejects clipping or re-encoding a valid replacement line on its way to the
// checker, and repairing it.
func TestNitFinderPreservesEditLines(t *testing.T) {
	f := nit(1)
	f.Edit[0].Replace = []string{"\tLine 1", "Line 2 " + strings.Repeat("word ", 30) + "end"}
	r := newRun(t, reported(t, f), checked(t, confirming(f)...))

	got, _ := r.run(t, snapshot())

	if len(r.asked) != 2 || !slices.Equal(got.Findings[0].Edits[0].Replace, f.Edit[0].Replace) {
		t.Fatalf("turns = %+v, review = %+v, want the lines kept without a repair", r.asked, got)
	}
	for _, line := range f.Edit[0].Replace {
		contains(t, r.asked[1].turn.Text, encode(t, line))
	}
}

// Reject silently clearing a bad edit, dropping the finding, or adding
// cosmetic recovery guidance for a different field.
func TestNitFinderRepairsOptionalEdit(t *testing.T) {
	f := nit(1)
	raw := reported(t, f)
	edit := `"edit":` + encode(t, f.Edit)
	editless := strings.Replace(raw, edit, `"edit":null`, 1)
	for _, tc := range []struct {
		name, bad, repaired string
		problems            []string
	}{
		{
			name:     "invalid replacement lines",
			bad:      strings.Replace(raw, `["Line"]`, encode(t, []string{strings.Repeat("x", 4001), "Line\n1"}), 1),
			repaired: editless,
			problems: []string{
				"findings[0].edit[0].replace[0]: expected at most 4000 characters",
				"findings[0].edit[0].replace[1]: control character U+000A is not allowed",
			},
		},
		{
			name:     "misquoted head line",
			bad:      strings.Replace(raw, `"text":"line"`, `"text":"misquoted"`, 1),
			repaired: editless,
			problems: []string{"findings[0].edit[0].text: must be the text of line 1 of a.go on the reviewed head"},
		},
		{
			name:     "malformed edit",
			bad:      strings.Replace(raw, edit, `"edit":{}`, 1),
			repaired: editless,
			problems: []string{"findings[0].edit: expected an array"},
		},
		{
			name:     "unrelated field",
			bad:      strings.Replace(raw, `"carries":null`, `"carries":"1"`, 1),
			repaired: raw,
			problems: []string{"findings[0].carries: must be null in a first review"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRun(t, tc.bad, tc.repaired, checked(t, confirming(f)...))

			got, _ := r.run(t, snapshot())

			if len(r.asked) != 3 || r.asked[1].turn.Session != "s1" {
				t.Fatalf("turns = %+v, want finder, one same-session repair and checker", r.asked)
			}
			repair, checker := r.asked[1].turn.Text, r.asked[2].turn.Text
			contains(t, repair, tc.problems...)
			withoutEdit := tc.repaired == editless
			wantHints := 0
			if withoutEdit {
				wantHints = 1
			}
			if strings.Count(repair, "edit: null") != wantHints || strings.Contains(repair, "keep the finding and its cosmetic consequence") != withoutEdit {
				t.Errorf("want %d hints to keep the finding with a null edit, got repair: %s", wantHints, repair)
			}
			contains(t, checker, f.Effect, `"consequence": "cosmetic"`)
			if strings.Contains(checker, `"edit": null`) != withoutEdit {
				t.Errorf("checker did not receive the repaired finding: %s", checker)
			}
			if got.Verdict != ledger.OutcomeApprove || len(got.Findings) != 1 || got.Findings[0].Disposition != reviewpolicy.Nit ||
				(len(got.Findings[0].Edits) == 0) != withoutEdit || got.Nits.Status != issue.NitPending || len(followUpDrafts(got.Findings)) != 0 {
				t.Errorf("review = %+v, want a pending nit with edit absence %t", got, withoutEdit)
			}
		})
	}
}
