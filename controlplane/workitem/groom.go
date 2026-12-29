package workitem

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/filing"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/target"
)

const groomCommentKind = "groom"

type groomRecord struct {
	Cause   string             `json:"cause"`
	Attempt string             `json:"attempt"`
	Issues  []int              `json:"issues,omitempty"`
	Links   []groomLink        `json:"links,omitempty"`
	Comment github.KeyedCreate `json:"comment"`
	Held    string             `json:"held,omitempty"`
	What    string             `json:"what,omitempty"`
}

type groomLink struct {
	Waiting int `json:"waiting"`
	Blocker int `json:"blocker"`
}

type mergedReport struct {
	attempt controlplane.AttemptRecord
	pending bool
	problem string
	result  investigationResult
}

type investigationResult struct {
	Status, Answer, Report, Summary string
	Followups                       []struct {
		Key, Kind, Title, Body string
		Blocks                 []int
		After                  []string
	}
}

func groomCause(pr *PRFact) string {
	return fmt.Sprintf("%d-%s", pr.Number, pr.Head)
}

// mergedInvestigation follows only writers of the merged head, tracing a
// mechanical rebase to its input. A later investigation cannot supply drafts
// for an earlier head.
func (r reconciler) mergedInvestigation(ctx context.Context, f Facts) (*mergedReport, error) {
	head := f.PR.Head
	for i := len(f.Attempts) - 1; i >= 0 && head != ""; i-- {
		attempt := f.Attempts[i]
		if !attempt.WritesBranch {
			continue
		}
		pushes, err := r.store.Pushes(ctx, attempt.ID)
		if err != nil {
			return nil, err
		}
		written, pending := deliveryPushHead(pushes)
		if pending && slices.ContainsFunc(pushes, func(push controlplane.PushRecord) bool {
			return push.Commit == head && push.Kind == controlplane.PushPassing &&
				(push.Outcome == controlplane.PushMoved || push.Outcome == controlplane.PushPending)
		}) {
			return &mergedReport{attempt: attempt, pending: true}, nil
		}
		if written != head {
			continue
		}
		report := &mergedReport{attempt: attempt}
		if busy(attempt) || pending {
			report.pending = true
			return report, nil
		}
		if attempt.State != measures.StateSettled || attempt.Settlement != measures.SettlementApplied || attempt.Outcome != measures.OutcomeDone {
			report.problem = "The merged head has no successfully settled investigation."
			return report, nil
		}
		if attempt.Kind() == controlplane.KindRebase {
			head = attempt.StartHead
			continue
		}
		if attempt.Role != investigator {
			report.problem = "The merged head was not delivered by an investigation."
			return report, nil
		}
		template, err := roles.Load(investigator)
		if err != nil {
			return nil, err
		}
		// Settlement validated the required section at the time of delivery.
		// Intake checks it under the current target configuration when filing.
		if template.Validate(attempt.Result, resultContext(attempt.Grant, "")) != nil ||
			json.Unmarshal(attempt.Result, &report.result) != nil || report.result.Status != "done" ||
			report.result.Report == "" || report.result.Summary == "" {
			report.problem = "The merged head has no consistent stored investigation result."
		}
		return report, nil
	}
	return &mergedReport{problem: "No stored investigation delivered the merged head."}, nil
}

func (f Facts) supersededReport() bool {
	if f.investigation == nil || f.PR.MergedAt.IsZero() {
		return false
	}
	// Only a grant made after the merge supersedes the report. A release
	// during review or queueing can precede the merge of this same report.
	return slices.ContainsFunc(f.Attempts, func(attempt controlplane.AttemptRecord) bool {
		return attempt.Role == investigator && attempt.Generation > f.investigation.attempt.Generation &&
			attempt.Granted.After(f.PR.MergedAt)
	})
}

func (r reconciler) groom(ctx context.Context, key controlplane.Key, row controlplane.Resource, item itemRecord, f Facts, cfg target.Config) (time.Duration, error) {
	if f.IssueClosed || f.PR == nil || !f.PR.Merged || f.otherHold {
		return 0, nil
	}
	snapshot, err := r.issues.RefreshIssue(ctx, item.Issue)
	if err != nil || snapshot.State == "CLOSED" {
		return 0, err
	}
	if f.StaleReport || f.ReopenedAfterMerge {
		// Another hold can be released while grooming is itself held. Observe
		// the release of our own hold without resuming the obsolete report's
		// filing batch or linking any of its follow-ups.
		var after time.Duration
		for _, hold := range f.groomHolds {
			_, next, err := r.decisions.PollHold(ctx, item.Issue, hold.Category, hold.Cause)
			if err != nil {
				return 0, err
			}
			after = controlplane.Sooner(after, next)
		}
		return after, nil
	}
	report := f.investigation
	if report == nil || report.pending {
		return interval, nil
	}
	cause := groomCause(f.PR)
	if item.Groom == nil || item.Groom.Cause != cause {
		item.Groom = &groomRecord{Cause: cause, Attempt: report.attempt.ID}
		if err := r.saveItemProgress(ctx, key, &row, item); err != nil {
			return 0, err
		}
	}
	groom := item.Groom
	save := func(ctx context.Context) error { return r.saveItemProgress(ctx, key, &row, item) }
	reportURL := fmt.Sprintf("https://github.com/%s/pull/%d", r.store.Identity().Repository, f.PR.Number)
	if report.result.Report != "" {
		reportURL = fmt.Sprintf("https://github.com/%s/blob/%s/%s", r.store.Identity().Repository, f.PR.Head, (&url.URL{Path: report.result.Report}).EscapedPath())
	}
	hold := func(what string) (time.Duration, error) {
		if groom.Held != "grooming" {
			groom.Held, groom.What = "grooming", what+" Report: "+reportURL
			if err := save(ctx); err != nil {
				return 0, err
			}
		}
		if r.decisions == nil {
			return 0, errors.New("spike grooming holds are unavailable")
		}
		_, after, err := r.decisions.Hold(ctx, decisions.HoldRequest{
			Number: item.Issue, Category: decisions.HoldGrooming, Cause: cause, What: groom.What,
		})
		return after, err
	}
	if groom.Held == "grooming" {
		return hold(groom.What)
	}
	if groom.Attempt != report.attempt.ID {
		return hold("The stored grooming checkpoint names a different investigation of the merged head.")
	}
	if report.problem != "" {
		return hold(report.problem)
	}
	result := report.result
	if result.Answer == "inconclusive" && len(result.Followups) == 0 {
		return hold("The question remains open with no follow-ups. " + field.Neutralise(result.Summary))
	}

	batch := filing.Batch{Source: item.Issue, Home: item.Issue, Investigation: report.attempt.ID}
	areas := cfg.Labels.Read(slices.Sorted(maps.Keys(snapshot.Labels)), snapshot.Type).Areas
	for _, followup := range result.Followups {
		title, err := field.NewLine(followup.Title, field.LineCap)
		if err != nil {
			return hold("The stored follow-up title is invalid.")
		}
		body, err := field.NewProse(followup.Body, field.ProseCap)
		if err != nil {
			return hold("The stored follow-up body is invalid.")
		}
		batch.Drafts = append(batch.Drafts, filing.Draft{Key: followup.Key, Kind: followup.Kind, Title: title, Body: body, Areas: areas})
	}
	if len(batch.Drafts) > 0 {
		if r.filer == nil {
			return 0, errors.New("spike grooming filing is unavailable")
		}
		filed, after, err := r.filer.File(ctx, batch)
		if err != nil {
			return 0, err
		}
		switch filed.State {
		case filing.Held:
			if groom.Held != "filing" {
				groom.Held = "filing"
				return after, save(ctx)
			}
			return after, nil
		case filing.Refused:
			return hold("Intake refused the investigation's follow-ups.")
		case filing.Filed:
			if len(filed.Issues) != len(batch.Drafts) || slices.ContainsFunc(filed.Issues, func(n int) bool { return n <= 0 }) {
				return hold("Intake returned incomplete standing issue numbers.")
			}
			if groom.Held != "" || !slices.Equal(groom.Issues, filed.Issues) {
				groom.Held, groom.Issues = "", filed.Issues
				if err := save(ctx); err != nil {
					return 0, err
				}
			}
		default:
			return controlplane.Sooner(after, interval), nil
		}
	}

	// Order first, then read the current dependants. The original spike edges
	// remain in GitHub throughout, even on a refused or unconfirmed write.
	var links []groomLink
	link := func(waiting, blocker int) (bool, string, error) {
		pair := groomLink{Waiting: waiting, Blocker: blocker}
		if waiting == blocker || slices.Contains(links, pair) {
			return true, "", nil
		}
		for _, n := range []int{waiting, blocker} {
			issue, err := r.issues.RefreshIssue(ctx, n)
			if errors.Is(err, github.ErrNotFound) {
				return false, fmt.Sprintf("Cannot read dependency endpoint #%d.", n), nil
			}
			if err != nil {
				return false, "", err
			}
			if issue.State == "CLOSED" {
				return true, "", nil
			}
		}
		linked, why, err := r.ensureBlockedBy(ctx, waiting, blocker, fmt.Sprintf("spike follow-up #%d for #%d", blocker, waiting))
		if linked {
			links = append(links, pair)
		}
		return linked, why, err
	}
	for i, followup := range result.Followups {
		for _, position := range followup.After {
			n, err := strconv.Atoi(position)
			if err != nil || n <= 0 || n > i {
				return hold("The stored follow-up ordering is invalid.")
			}
			linked, why, err := link(groom.Issues[i], groom.Issues[n-1])
			if why != "" {
				return hold(why)
			}
			if err != nil || !linked {
				return interval, err
			}
		}
	}
	dependants, err := r.repo.OpenDependants(ctx, item.Issue)
	if err != nil {
		return 0, err
	}
	slices.SortFunc(dependants, func(a, b github.IssueRef) int { return a.Number - b.Number })
	for _, dependant := range dependants {
		if !strings.EqualFold(dependant.Repository, r.store.Identity().Repository) {
			return hold("Cannot link the open dependant in " + field.Neutralise(dependant.Repository) + fmt.Sprintf(" issue #%d outside this repository.", dependant.Number))
		}
		known := slices.ContainsFunc(report.attempt.SpikeDependants, func(d controlplane.SpikeDependant) bool { return d.Number == dependant.Number })
		for i, followup := range result.Followups {
			if known && !slices.Contains(followup.Blocks, dependant.Number) {
				continue
			}
			linked, why, err := link(dependant.Number, groom.Issues[i])
			if why != "" {
				return hold(why)
			}
			if err != nil || !linked {
				return interval, err
			}
		}
	}
	if !slices.Equal(groom.Links, links) {
		groom.Links = links
		if err := save(ctx); err != nil {
			return 0, err
		}
	}

	details := fmt.Sprintf("Spike groomed. Follow-ups: %v. Dependencies (waiting, blocker): %v.", groom.Issues, groom.Links)
	if _, err := r.store.RecordEventOnce(ctx, key, "groomed:"+groom.Attempt, details); err != nil {
		return 0, err
	}
	markerKey := attemptKey(item.Issue, groom.Attempt)
	post := groom.Comment
	progress, err := post.Step(ctx, r.now(), groomCommentKind, markerKey, github.Scope{
		Lookup: func(ctx context.Context) ([]github.Keyed, error) {
			return github.MarkedComments(ctx, r.repo, item.Issue, issues.ToolPrefix, groomCommentKind)
		},
		Create: func(ctx context.Context) (int64, error) {
			// The durable intent lets the next pass find the closing comment by marker.
			return r.repo.CreateComment(ctx, item.Issue, renderGroomComment(result, groom, reportURL, markerKey))
		},
		Delete: r.repo.DeleteComment,
		Repeat: true,
		Save: func(ctx context.Context) error {
			groom.Comment = post
			return save(ctx)
		},
	})
	if github.WriteRefused(err) || progress.Unconfirmed {
		return hold("GitHub refused or could not confirm the closing comment.")
	}
	if err != nil || !progress.Done {
		return controlplane.Sooner(progress.After, interval), err
	}
	// Closing a closed issue is harmless. A restart observes closure before
	// taking any new grooming step, and a lost response is resolved by read-back.
	snapshot, err = r.issues.RefreshIssue(ctx, item.Issue)
	if err != nil {
		return 0, err
	}
	if snapshot.State != "CLOSED" {
		for label := range snapshot.Labels {
			if isActionNeeded(label) {
				return interval, nil
			}
		}
		if err := r.repo.CloseIssue(ctx, item.Issue); err != nil {
			if github.WriteRefused(err) {
				return hold("GitHub refused to close the spike.")
			}
			return 0, err
		}
		snapshot, err = r.issues.RefreshIssue(ctx, item.Issue)
		if err != nil {
			return 0, err
		}
	}
	if snapshot.State != "CLOSED" {
		return interval, nil
	}
	_, err = r.recordIssueClosed(ctx, key, f.PR.Number)
	return 0, err
}

func renderGroomComment(result investigationResult, groom *groomRecord, reportURL, markerKey string) string {
	answer := "The investigation answered the question."
	if result.Answer == "inconclusive" {
		answer = "The investigation left the question open."
	}
	var body strings.Builder
	fmt.Fprintf(&body, "**%s**\n\n%s\n\n[Report](%s)\n\n", answer, field.Neutralise(result.Summary), reportURL)
	for i, issue := range groom.Issues {
		fmt.Fprintf(&body, "- Follow-up %d: #%d\n", i+1, issue)
	}
	for _, link := range groom.Links {
		fmt.Fprintf(&body, "- #%d waits on #%d\n", link.Waiting, link.Blocker)
	}
	body.WriteString("\n" + issues.Marker(issues.ToolPrefix, groomCommentKind, markerKey))
	return body.String()
}
