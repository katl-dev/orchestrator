package control

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	shared "github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
)

// nitJob makes one cosmetic edit attempt on the green head the approval holds
// for. The pushed commit and its approval settle together.
func (s *Kindling) nitJob(ctx context.Context, o observed) error {
	n, from := o.issue.Number, o.pr.Head.SHA
	if slices.ContainsFunc(o.ledger.Attempts, func(a Attempt) bool {
		return a.Nit && a.Role == config.RoleFixer && a.From == from && a.Outcome == outcomeAbandoned
	}) {
		return s.dropNits(ctx, o, "The fixer was interrupted before the edit could be checked and delivered.")
	}
	if err := s.ws.sync(ctx); err != nil {
		return err
	}
	work, err := s.ws.checkout(ctx, n, from)
	if err != nil {
		return err
	}
	env, report, err := s.prepare(ctx, n, work)
	if err != nil {
		return err
	}
	if report != "" {
		return s.dropNits(ctx, o, "The development shell did not load: "+oneLine(report, 400))
	}
	list, edits, err := nitList(o.review.Findings)
	if err != nil {
		return err
	}
	brief := "Make the listed nits on the approved head. Return no drafts.\n\n" + list
	fixer, _, err := s.mechanical(ctx, o, config.RoleFixer, from, env, work, brief, true, nil, func() (bool, string, error) {
		return s.checkReloaded(ctx, n, &env, work, nil)
	})
	if err != nil || fixer.Outcome != outcomeDone {
		return s.dropNits(ctx, o, nitFailure(fixer), fixer)
	}
	fixer.Head, err = s.ws.amend(ctx, work)
	if err != nil {
		return s.dropNits(ctx, o, err.Error(), fixer)
	}
	if fixer.Head == from {
		return s.dropNits(ctx, o, "The fixer did not change the approved head.", fixer)
	}
	diff, err := s.ws.lineDiff(ctx, from, fixer.Head, nil)
	if err == nil {
		err = reviewpolicy.CheckNitDiff(diff, edits)
	}
	if err != nil {
		return s.dropNits(ctx, o, "The final interdiff did not pass the nit line check: "+err.Error(), fixer)
	}

	// Keep the completed fixer's spend while the re-checker judges its edit.
	if err := s.store.saveRunning(n, fixer); err != nil {
		return s.dropNits(ctx, o, err.Error(), fixer)
	}
	profiles := s.config().Roles[config.RoleRechecker].Profiles
	profile, err := shared.SelectIndependent(profiles, &fixer.Profile, "", s.family)
	if err != nil {
		return s.dropNits(ctx, o, err.Error(), fixer)
	}
	checker := Attempt{
		Role: config.RoleRechecker, Profile: profile, Head: fixer.Head, EnvID: env.ID, Started: time.Now(),
		PlanStarted: o.planScope(), Nit: true,
	}
	brief = "Judge the nit edit in /launch/interdiff.patch. Does it make exactly the listed edits and preserve behaviour?\n\n" + list
	err = s.runRechecker(ctx, n, &checker, env, work, brief, map[string]string{"interdiff.patch": diff})
	if err != nil || checker.Outcome != outcomeHolds {
		return s.dropNits(ctx, o, nitFailure(checker), fixer, checker)
	}
	source := *o.review
	source.Nits = reviewNits{Status: nitMade}
	source.Family, source.Author = s.familyRelation(&fixer.Profile, checker.Profile)
	note := fmt.Sprintf("`%s` confirmed that the fixer's edit makes only the listed nits. %s", profile, checker.Detail)
	carry := &pushReview{PR: o.pr.Number, Source: source, Note: note}
	// Keep the re-checker after the rewrite so keptChange can find its verdict.
	return s.pushDelivery(ctx, n, work, from, []Attempt{fixer, checker}, 0, nil, carry)
}

func nitFailure(a Attempt) string {
	return fmt.Sprintf("The %s ended with %s. %s", a.Role, a.Outcome, a.Detail)
}

// nitList renders the same quotes for the fixer and the re-checker, and
// supplies those lines to the mechanical guard.
func nitList(findings []Finding) (string, []reviewpolicy.LineEdit, error) {
	var b strings.Builder
	b.WriteString("## Listed nits\n\nLine numbers refer to the reviewed head.\n")
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	var edits []reviewpolicy.LineEdit
	for _, finding := range findings {
		if len(finding.Edits) == 0 {
			continue
		}
		fmt.Fprintf(&b, "\n### %s:%d\n\n%s\n\n", finding.Path, finding.Line, finding.Body)
		if err := enc.Encode(finding.Edits); err != nil {
			return "", nil, err
		}
		for _, e := range finding.Edits {
			edits = append(edits, reviewpolicy.LineEdit{Path: e.At.Path, Text: e.Text, Replace: e.Replace})
		}
	}
	return b.String(), edits, nil
}

// dropNits settles the original review and its attempts before publishing.
// Publication recovers by the review's existing comment key.
func (s *Kindling) dropNits(ctx context.Context, o observed, reason string, attempts ...Attempt) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	n := o.issue.Number
	return s.recordDisplay(ctx, n, func(d *issueDocument) {
		for _, a := range attempts {
			d.removeRunning(a.Started)
			if a.Role == config.RoleFixer {
				a.Head = ""
			}
			d.Ledger.Attempts = append(d.Ledger.Attempts, a)
		}
		d.dropNits(o.pr.Number, *o.review, oneLine(reason, 1000))
		if len(attempts) > 0 {
			d.showLedger(n)
		}
	})
}

// restoreNits rolls back only the nit commit. The leased push and its carried
// review recover together through pendingPush if the result is interrupted.
func (s *Kindling) restoreNits(ctx context.Context, o observed) error {
	n, head := o.issue.Number, o.pr.Head.SHA
	nit := o.ledger.nitDelivery(head)
	if err := s.ws.sync(ctx); err != nil {
		return err
	}
	doc, err := s.store.load(n)
	if err != nil {
		return err
	}
	records := doc.PullRequests[o.pr.Number]
	for _, record := range slices.Backward(records.Reviews) {
		source := record.Value
		if source.Head != head || !source.PlanStarted.Equal(nit.PlanStarted) || source.Nits.Status != nitMade {
			continue
		}
		start := source
		start.Head = nit.From
		if original := records.findReview(start); original != nil {
			source.Family, source.Author = original.Value.Family, original.Value.Author
		}
		var jobs []string
		for _, job := range o.ciFailed {
			jobs = append(jobs, job.Name)
		}
		reason := "Required CI failed on the nit edit."
		if len(jobs) > 0 {
			reason = "Required CI failed on the nit edit in " + strings.Join(jobs, ", ") + "."
		}
		source.Nits = reviewNits{Status: nitDropped, Reason: reason}
		rec := Attempt{Role: roleKindling, From: head, Head: nit.From, Outcome: outcomeRestored, Started: time.Now()}
		carry := &pushReview{PR: o.pr.Number, Source: source, Note: "Kindling restored the approved head after its nit edit failed CI."}
		return s.pushDelivery(ctx, n, s.ws.mirror(), head, []Attempt{rec}, 0, nil, carry)
	}
	return fmt.Errorf("no carried nit review recorded for %s", shortSHA(head))
}
