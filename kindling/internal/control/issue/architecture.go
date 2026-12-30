package issue

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/roles"
)

// What an architectural judgment decides about an instance.
const (
	DecisionLeave       = "leave"
	DecisionConsolidate = "consolidate"
	DecisionIssue       = "issue"
)

// RenderArchitecture is the comment that shows a judgment on a pull request.
func RenderArchitecture(a Attempt) string {
	if a.archRefused() || len(a.SpreadCandidates) > 0 && !a.ArchJudgment() && a.Outcome != OutcomeMore {
		next := "The head goes to the correctness review without it."
		if a.mixedArchReview() {
			next = "The spread candidates remain unjudged. The scout's duplicate candidates retain their normal review policy."
		}
		return Neutralise(fmt.Sprintf("Architectural review on %s did not complete: %s %s. %s\n", ShortSHA(a.Head), a.Role, a.Detail, next))
	}
	var b strings.Builder
	fmt.Fprintf(&b, "### Architectural review on %s\n\n", ShortSHA(a.Head))
	if a.Outcome == OutcomeMore {
		fmt.Fprintf(&b, "Wider search requested: %s\n", a.Detail)
	} else {
		fmt.Fprintln(&b, a.Detail)
		WriteInstances(&b, a.Instances)
		WriteSpreadAnswers(&b, a)
		WriteDiscardedSites(&b, a.SpreadDiscarded)
	}
	return Neutralise(b.String())
}

// WriteInstances lists a judgment's instances.
func WriteInstances(b *strings.Builder, instances []Instance) {
	for _, in := range instances {
		fmt.Fprintf(b, "\n- **%s** — %s at %s and %s (%s, %s risk). %s\n  Divergence: %s\n  Cost: %s\n",
			in.Decision, in.What, Located(in.Added), Locations(in.Existing), in.Relation, in.Risk, in.Reason, in.Divergence, in.Cost)
		if in.Revisit != "" {
			fmt.Fprintf(b, "  Revisit: %s\n", in.Revisit)
		}
	}
}

// WriteSpreadAnswers adds a judgment's answers about repeated edits.
func WriteSpreadAnswers(b *strings.Builder, a Attempt) {
	if len(a.SpreadAnswers) == 0 {
		return
	}
	fmt.Fprintf(b, "\nRepeated-edit answers on %s:\n", ShortSHA(a.Head))
	if slices.ContainsFunc(a.SpreadCandidates, func(c spread.Candidate) bool { return c.Kind == spread.AuthorDecision }) {
		b.WriteString("Includes checked author decisions.\n")
	}
	for _, c := range a.SpreadCandidates {
		fmt.Fprintf(b, "\n- %s, %d paths, %s\n", c.ID, c.FileCount, SpreadDescription(c, 256))
		for i, site := range c.Sites {
			fmt.Fprintf(b, "  - Evidence %d: %s:%d\n", i+1, site.Path, site.NewLine)
		}
	}
	for _, answer := range a.SpreadAnswers {
		data, _ := json.MarshalIndent(answer, "", "  ")
		fmt.Fprintf(b, "\nAnswer %s:\n%s\n", SpreadKey(answer, a.PR), data)
	}
}

// WriteDiscardedSites lists the author sites that were dropped.
func WriteDiscardedSites(b *strings.Builder, sites []roles.DecisionSite) {
	for _, site := range sites {
		fmt.Fprintf(b, "\nDiscarded author site %s:%d (no verified remaining addition).\n", QuoteSpread(TruncateBytes(site.Path, 128)), site.Line)
	}
}

// SpreadDescription names a candidate in one line, clipping its edit to limit.
func SpreadDescription(c spread.Candidate, limit int) string {
	if c.Kind == spread.AuthorDecision {
		return "Author decision " + QuoteSpread(c.Decision)
	}
	return fmt.Sprintf("Edit %s -> %s", QuoteSpread(TruncateBytes(c.Edit.Before, limit)), QuoteSpread(TruncateBytes(c.Edit.After, limit)))
}

// QuoteSpread quotes text taken from a repeated edit.
func QuoteSpread(s string) string {
	encoded, _ := json.Marshal(s)
	return string(encoded)
}

// SpreadKey identifies the answer of a review of a pull request.
func SpreadKey(a roles.SpreadAnswer, pr int) string {
	return SpreadReviewKey(a, strconv.Itoa(pr))
}

// SpreadReviewKey identifies an answer by its candidates and what was reviewed.
func SpreadReviewKey(a roles.SpreadAnswer, identity string) string {
	var keys []string
	for _, c := range a.Candidates {
		keys = append(keys, c.Candidate)
	}
	slices.Sort(keys)
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s:%s", identity, strings.Join(keys, ","))))
	return fmt.Sprintf("spread-%x", sum[:12])
}

// AddArchitectures shows judgments on the pull request. A repeat finds each by
// its attempt's start-time marker.
func (d *Document) AddArchitectures(pr int, attempts ...Attempt) {
	d.EditPR(pr, func(p *PullRequestRecords) {
		for _, a := range attempts {
			AddRecord(&p.Architectures, a.Started, pr, KeyMarker(KindArchitecture, TimeKey(a.Started)), RenderArchitecture(a))
		}
	})
}

// SpreadMerge pins checked author sites and correction cohorts to the squash
// so a window can join them to its first-parent observations.
type SpreadMerge struct {
	Revision  string                           `json:"revision"`
	Decisions []spread.CheckedDecision         `json:"decisions,omitempty"`
	Cohorts   map[string][]spread.HeadIdentity `json:"cohorts,omitempty"`
}

func (a Attempt) archRefused() bool {
	return a.Refused && (a.Role == config.RoleScout || a.Role == config.RoleArchitecture)
}

// mixedArchReview reports whether the attempt carries both repeated edits and
// scout duplicate candidates. Unlike a spread-only failure, a mixed failure
// leaves the duplicate candidates under their normal review and harness-failure policy.
func (a Attempt) mixedArchReview() bool {
	return len(a.SpreadCandidates) > 0 && a.Candidates > 0
}

// archRefusals counts refused architectural judge attempts for the kept change
// since the last successful architectural judge step in this plan.
func archRefusals(l Ledger, head string, scope time.Time) (n int, last *Attempt) {
	for i := range l.Attempts {
		a := &l.Attempts[i]
		if !a.PlanStarted.Equal(scope) {
			continue
		}
		switch {
		case a.Role == config.RoleScout && a.Outcome == OutcomeDone && a.Class().Is(KindJudge),
			a.Role == config.RoleArchitecture && (a.Outcome == OutcomeMore || a.ArchJudgment()) && a.Class().Is(KindJudge):
			n, last = 0, nil
		case a.archRefused() && a.Class().Active(KindJudge) && l.KeptChange(head, a.Head):
			n++
			last = a
		}
	}
	return n, last
}

func (l Ledger) IncompleteArchitecture(head string, scope time.Time) *Attempt {
	if n, last := archRefusals(l, head, scope); n >= MaxHarnessFailures {
		return last
	}
	return nil
}

func (a Attempt) ArchJudgment() bool {
	return a.Role == config.RoleArchitecture && (a.Outcome == OutcomeStructured || a.Outcome == OutcomeRestructure)
}
