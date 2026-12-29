package workitem

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/architecturereview"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/gitdiff"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/internal/spreadread"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/target"
)

// Allow for dispatch and the runner's bounded mirror read. Advisory evidence
// must not strand a checked head when no compatible runner can take the read.
const spreadReadWait = 5 * time.Minute

const spreadReadUntaken = "Spread measurement did not receive a runner result."

type headArchitecture struct {
	PR     int
	Rounds []architectureRound
	Merge  *spreadMerge
}

type architectureRound struct {
	Read         spreadread.Request
	Started      time.Time
	Head         *spread.Head
	Active       map[string]architectureCitation // Current identity to its original judgment.
	Generation   int64
	Done         bool
	DecodeFailed bool `json:",omitempty"`
	Failure      string
	Reviewer     string
	Post         github.ReviewRecord
	Context      *roles.ArchitectureContext
	Section      string
	Judgment     headJudgment
}

type architectureCitation struct {
	Round     int // One based, so a missing reference has a distinct zero value.
	Candidate string
}

type headJudgment struct {
	Summary   string
	Instances []architectureInstance
	Answers   []roles.SpreadAnswer `json:"spread_answers"`
}

type architectureInstance struct {
	What, Relation, Risk, Divergence, Cost, Decision, Reason, Revisit string
	Added                                                             roles.Location
	Existing                                                          []roles.Location
}

func architecturePrefix(key controlplane.Key) string { return "architecture/" + key.ID + "/" }

func architectureKey(key controlplane.Key, pr int) controlplane.Key {
	return controlplane.Key{Kind: controlplane.Review, ID: fmt.Sprintf("%s%d", architecturePrefix(key), pr)}
}

func architectureScoutKey(item controlplane.Key, pr int, head string) controlplane.Key {
	return controlplane.Key{Kind: controlplane.Review, ID: fmt.Sprintf("scout/%s/%d/%s", item.ID, pr, head)}
}

// RecordArchitectureScout supplies excerpts that passed scout validation for
// this exact head. The scout owns collection, validation and any refresh.
func RecordArchitectureScout(ctx context.Context, store *controlplane.Store, issue, pr int, head, excerpts string) error {
	item := controlplane.IssueKey(issue)
	data, err := json.Marshal(excerpts)
	if err != nil {
		return err
	}
	// A scout report for this head is immutable once admitted.
	written, err := store.Write(ctx, architectureScoutKey(item, pr, head), controlplane.Change{
		Step: "record", Phase: "admitted", Data: data, Cause: "record scout evidence",
	})
	if written {
		store.Requeue(item)
	}
	return err
}

func (r reviewController) scoutEvidence(ctx context.Context, item controlplane.Key, pr PRFact) (string, error) {
	record, err := r.store.Get(ctx, architectureScoutKey(item, pr.Number, pr.Head))
	var excerpts string
	if err == nil && record.Revision != 0 {
		err = json.Unmarshal(record.Data, &excerpts)
	}
	return excerpts, err
}

func (r reviewController) stepHeadArchitecture(ctx context.Context, key controlplane.Key, item itemRecord, f Facts, cfg target.Config, configCommit string) (ready, wanted bool, err error) {
	pr := *f.PR
	if f.Spike || f.designReport || f.NitHead || !gitdiff.IsObjectID(pr.Head) {
		return true, false, nil
	}
	scout, err := r.scoutEvidence(ctx, key, pr)
	if err != nil {
		return false, false, err
	}
	paths := cfg.SpreadPaths()
	measure := len(paths.Code)+len(paths.Tests) != 0
	if !measure && scout == "" {
		return true, false, nil
	}
	var record headArchitecture
	var row gateCheckRow
	if err := row.load(ctx, r.store, architectureKey(key, pr.Number), &record); err != nil {
		return false, false, err
	}
	record.PR = pr.Number
	round := record.latest()
	if round == nil || round.Read.End != pr.Head || round.Read.Base != pr.BaseOID || round.Read.ConfigCommit != configCommit {
		if round != nil && !round.Done {
			r.leases.WithdrawReview(round.Read.ID())
			r.leases.WithdrawReview(key.ID)
		}
		previous := record.latestMeasured()
		read := spreadread.Request{
			Mode: spreadread.Head, Base: pr.BaseOID, End: pr.Head,
			ConfigCommit: configCommit, Settings: cfg.Spread, Paths: paths,
		}
		if previous != nil {
			read.Prior = previous.Head.Revision
		}
		record.Rounds = append(record.Rounds, architectureRound{Read: read, Started: r.now()})
		round = record.latest()
		if err := row.write(ctx, r.store, "review", &record); err != nil {
			return false, false, err
		}
	}
	if round.Done {
		return true, false, nil
	}
	if round.Generation != 0 {
		for _, a := range f.Attempts {
			if a.Role == roles.ArchitectureRole && round.matchesAttempt(a) {
				// Ended attempts are applied before this step.
				if busy(a) {
					return false, false, nil
				}
				round.finish(a.ID, "The architecture judgment did not complete.")
				return true, false, row.write(ctx, r.store, "review", &record)
			}
		}
	}

	if round.Head == nil && round.Failure == "" && measure {
		head, problem, err := r.readSpreadHead(ctx, &round.Read, &round.Started)
		if err != nil {
			return false, false, err
		}
		if head == nil && problem == "" {
			return false, false, row.write(ctx, r.store, "review", &record)
		}
		round.Failure = problem
		if head != nil {
			previous := record.latestMeasured()
			round.Active = carryArchitecture(previous, head)
			round.Head = &head.Head
			round.Started = r.now()
		}
		if err := row.write(ctx, r.store, "review", &record); err != nil {
			return false, false, err
		}
	}

	pending := spread.Head{Revision: pr.Head}
	if round.Head != nil {
		pending = *round.Head
		pending.Candidates = slices.DeleteFunc(slices.Clone(pending.Candidates), func(c spread.Candidate) bool {
			return round.Active[c.ID].Round != 0
		})
	}
	if len(pending.Candidates) == 0 && scout == "" {
		var reviewer string
		if round.Failure != "" {
			reviewer = round.Read.ID()
		}
		round.finish(reviewer, "")
		return true, false, row.write(ctx, r.store, "review", &record)
	}
	if round.Generation != 0 && !r.now().Before(round.Started.Add(spreadReadWait)) {
		round.finish(round.Read.ID(), "The architecture judgment was not taken by a runner.")
		return true, false, row.write(ctx, r.store, "review", &record)
	}

	generation := nextGeneration(f.Attempts)
	job, ok, err := r.architectureJob(ctx, key, item, f, cfg, generation, pending, scout, record)
	if err != nil && r.now().Before(round.Started.Add(spreadReadWait)) {
		return false, false, err
	}
	if !ok {
		round.finish(round.Read.ID(), "The architecture judgment could not be started.")
		return true, false, row.write(ctx, r.store, "review", &record)
	}
	round.Generation = generation
	if err := row.write(ctx, r.store, "review", &record); err != nil {
		return false, false, err
	}
	err = r.leases.Want(job)
	return false, err == nil, err
}

func (r reviewController) readSpreadHead(ctx context.Context, read *spreadread.Request, started *time.Time) (*spreadread.HeadResult, string, error) {
	var result spreadread.HeadResult
	done, problem, err := r.readSpread(ctx, read, started, read.Merged, &result, func() bool {
		return result.Head.Revision == read.End
	})
	if !done {
		return nil, problem, err
	}
	return &result, "", nil
}

// readSpread wants the pages of a pinned read until result holds all of them.
// A read that must not be abandoned retries, reporting its problem meanwhile.
func (r reconciler) readSpread(ctx context.Context, read *spreadread.Request, started *time.Time, retry bool, result any, valid func() bool) (bool, string, error) {
	// Page attempts checkpoint their result under the content-addressed read key.
	// Reassemble from page zero so a restart needs no in-memory cursor.
	var pages []spreadread.Report
	for page := 0; ; page++ {
		request := *read
		request.Page = page
		if _, err := request.Encode(); err != nil {
			return false, "Spread measurement could not prepare its pinned comparison.", nil
		}
		attempts, err := r.store.WorkItemAttempts(ctx, request.ID())
		if err != nil {
			return false, "", err
		}
		var last controlplane.AttemptRecord
		if len(attempts) != 0 {
			last = attempts[len(attempts)-1]
		}
		problem := ""
		if p := last.SpreadResult; p != nil && p.Incomplete == "" && p.Matches(request) &&
			(len(pages) == 0 || p.Digest == pages[0].Digest && p.Size == pages[0].Size) {
			pages = append(pages, *p)
			if !p.FinalPage(request) {
				continue
			}
			if err := spreadread.Assemble(request, pages, result); err == nil && valid() {
				return true, "", nil
			}
			problem = "The runner returned incomplete spread evidence."
		}
		if read.Page != request.Page {
			read.Page, *started = request.Page, r.now()
		}
		if problem == "" {
			switch {
			case last.ID != "" && !busy(last):
				problem = "The runner could not complete spread measurement."
			case !r.now().Before(started.Add(spreadReadWait)):
				problem = spreadReadUntaken
			}
		}
		if problem != "" && !retry {
			r.leases.WithdrawReview(request.ID())
			return false, problem, nil
		}
		if busy(last) || attemptRetryDelay(r.now(), last, time.Minute<<min(4, max(0, len(attempts)-1))) > 0 {
			return false, problem, nil
		}
		// A retry keeps the same pinned page. The completed attempt row is
		// the checkpoint, and Want replaces any outstanding demand for it.
		err = r.leases.Want(controlplane.Job{
			Grant: controlplane.Grant{Inputs: controlplane.LeaseInputs{KindInputs: controlplane.SpreadInputs{Request: request}}},
			Owner: controlplane.Review,
		})
		return false, problem, err
	}
}

func (record *headArchitecture) latest() *architectureRound {
	if n := len(record.Rounds); n != 0 {
		return &record.Rounds[n-1]
	}
	return nil
}

func (record *headArchitecture) latestMeasured() *architectureRound {
	for i := len(record.Rounds) - 1; i >= 0; i-- {
		if record.Rounds[i].Head != nil {
			return &record.Rounds[i]
		}
	}
	return nil
}

func carryArchitecture(previous *architectureRound, current *spreadread.HeadResult) map[string]architectureCitation {
	active := make(map[string]architectureCitation)
	if previous == nil || previous.Head == nil {
		return active
	}
	var steps []spread.Change
	if current.PriorMovement != nil {
		steps = append(steps, *current.PriorMovement)
	}
	translation := spread.NewTranslation(current.Head.Revision, steps)
	for old, new := range spread.MatchHead(*previous.Head, current.Head, translation) {
		if citation, ok := previous.Active[old]; ok {
			active[new] = citation
		}
	}
	return active
}

func (r reviewController) architectureJob(ctx context.Context, key controlplane.Key, item itemRecord, f Facts, cfg target.Config, generation int64, head spread.Head, scout string, record headArchitecture) (controlplane.Job, bool, error) {
	material, ok := r.material.(architecturereview.IssueAdmission)
	if !ok {
		return controlplane.Job{}, false, errors.New("architecture review requires admitted open-issue material")
	}
	author, err := r.reviewAuthor(ctx, f)
	if err != nil {
		return controlplane.Job{}, false, err
	}
	var profile *string
	if author != nil && author.Profile != "" {
		profile = &author.Profile
	}
	grant := controlplane.Grant{
		WorkItem: key.ID, Role: roles.ArchitectureRole, Charged: []int{item.Issue},
		StartHead: f.PR.Head, BriefPR: f.PR.Number, BriefPRHead: f.PR.Head,
	}
	brief, admitted, err := r.brief(ctx, item, f, &grant, generation, cfg.Work.ReadyLabel, cfg.Intake.RequiredSection)
	if err != nil || !admitted {
		return controlplane.Job{}, false, err
	}
	files, instructions, err := r.reviewPatches(ctx, key, item.Issue, *f.PR, roles.ArchitectureRole, Review{})
	if err != nil {
		return controlplane.Job{}, false, err
	}
	brief += instructions + record.previousJudgments(len(record.Rounds))
	if scout != "" {
		brief += "\n## Admitted scout evidence\n\n" + scout
	}
	job, ok, err := architecturereview.Prepare(ctx, controlplane.Job{
		Grant: grant, Owner: controlplane.Review, P0: f.P0, Generation: generation, Brief: brief, Files: files, TrimFileTails: true,
	}, spread.ReviewEvidence{Head: &head, End: head.Revision}, profile, item.Issue, r.issues.OpenIssues(), cfg, material, r.budget)
	if err != nil || !ok {
		return job, ok, err
	}
	job.ResultContext.Architecture.Duplicates = scout != ""
	job.Inputs = controlplane.LeaseInputs{KindInputs: controlplane.RoleInputs{ArchitectureComparison: record.latest().comparison()}}
	if !apitransport.FitLeaseFiles(job.Files, nil, job.WholeFiles...) {
		return controlplane.Job{}, false, errors.New("architecture comparison files cannot fit in a lease")
	}
	return job, true, nil
}

func (record headArchitecture) previousJudgments(beforeRound int) string {
	var b strings.Builder
	round := record.latest()
	for _, id := range slices.Sorted(maps.Keys(round.Active)) {
		citation := round.Active[id]
		if citation.Round >= beforeRound {
			continue
		}
		for _, answer := range record.Rounds[citation.Round-1].Judgment.Answers {
			if slices.ContainsFunc(answer.Candidates, func(c roles.SpreadCitation) bool { return c.Candidate == citation.Candidate }) {
				fmt.Fprintf(&b, "\nEarlier spread judgment for %s: %s. %s\n", id, answer.Decision, answer.Reason)
			}
		}
	}
	return b.String()
}

func (r reviewController) architectureReviewBrief(ctx context.Context, key controlplane.Key, pr PRFact) (string, error) {
	var record headArchitecture
	var row gateCheckRow
	if err := row.load(ctx, r.store, architectureKey(key, pr.Number), &record); err != nil {
		return "", err
	}
	round := record.latest()
	if round == nil || !round.Done || round.Read.End != pr.Head || round.Read.Base != pr.BaseOID {
		return "", nil
	}
	var brief strings.Builder
	if round.Reviewer != "" {
		output := round.output().Architecture
		if summary := output.Summary.Markdown(); summary != "" {
			fmt.Fprintf(&brief, "\n%s\n", summary)
		}
		for _, note := range output.Notes {
			fmt.Fprintf(&brief, "\n%s\n", note.Markdown())
		}
	}
	brief.WriteString(record.previousJudgments(len(record.Rounds)))
	if brief.Len() == 0 {
		return "", nil
	}
	return "\n## Architecture review\n\nTreat the architecture decisions as settled. Judge correctness independently.\n" + brief.String(), nil
}

func (round *architectureRound) finish(reviewer, failure string) {
	round.Done = true
	if failure != "" {
		round.Failure = strings.TrimSpace(round.Failure + " " + failure)
	}
	if reviewer != "" {
		round.Reviewer = reviewer
		round.Post.Head = round.Read.End
	}
}

func (round *architectureRound) matchesAttempt(a controlplane.AttemptRecord) bool {
	inputs, _ := a.Inputs.KindInputs.(controlplane.RoleInputs)
	return round.Generation == a.Generation && round.Read.End == a.BriefPRHead &&
		(inputs.ArchitectureComparison == "" || inputs.ArchitectureComparison == round.comparison())
}

func (round *architectureRound) comparison() string {
	read := round.Read
	read.Page = 0
	return read.ID()
}

func (r reviewController) applyHeadArchitecture(ctx context.Context, key controlplane.Key, a controlplane.AttemptRecord) (bool, error) {
	var record headArchitecture
	var row gateCheckRow
	if err := row.load(ctx, r.store, architectureKey(key, a.BriefPR), &record); err != nil {
		return false, err
	}
	var decodeFailed bool
	for i := range slices.Backward(record.Rounds) {
		round := &record.Rounds[i]
		if !round.matchesAttempt(a) {
			continue
		}
		if round.Done {
			decodeFailed = round.DecodeFailed
			break
		}
		inputs, _ := a.Inputs.KindInputs.(controlplane.RoleInputs)
		round.Context, round.Section = inputs.Architecture, inputs.RequiredSection
		failure := ""
		var judgment headJudgment
		if a.Outcome != measures.OutcomeDone || a.EnvironmentError != "" {
			failure = "The architecture attempt did not return a valid judgment."
		} else if err := json.Unmarshal(a.Result, &judgment); err != nil {
			failure = "The stored architecture judgment could not be decoded."
			round.DecodeFailed = true
			decodeFailed = true
		} else {
			round.Judgment = judgment
		}
		if round.Context != nil && len(round.Context.Candidates) > 0 {
			if round.Active == nil {
				round.Active = make(map[string]architectureCitation)
			}
			for _, c := range round.Context.Candidates {
				round.Active[c.ID] = architectureCitation{Round: i + 1, Candidate: c.ID}
			}
		}
		round.finish(a.ID, failure)
		if err := row.write(ctx, r.store, "review", &record); err != nil {
			return false, err
		}
		break
	}
	if decodeFailed {
		return r.failReview(ctx, a)
	}
	return r.store.SettleApplied(ctx, a.ID)
}

func (round architectureRound) output() github.ReviewOutput {
	output := &github.ArchitectureReviewOutput{Summary: reviewProse(round.Judgment.Summary)}
	if round.Failure != "" {
		output.Notes = append(output.Notes, reviewProse("Architecture evidence is unjudged. "+round.Failure))
	}
	for _, instance := range round.Judgment.Instances {
		var locations []string
		for _, site := range slices.Concat([]roles.Location{instance.Added}, instance.Existing) {
			locations = append(locations, field.CodeSpan(fmt.Sprintf("%s:%d", site.Path, site.Line)))
		}
		note := fmt.Sprintf(
			"%s (%s, %s risk)\n\n%s\n\n%s — %s\n\n%s\n\n%s\n\n%s", instance.What, instance.Relation, instance.Risk,
			strings.Join(locations, ", "), instance.Decision, instance.Reason, instance.Divergence, instance.Cost, instance.Revisit)
		output.Notes = append(output.Notes, reviewProse(reviewDraftExcerpt(note, field.ProseCap)))
	}
	for _, answer := range round.Judgment.Answers {
		var candidates []string
		for _, c := range answer.Candidates {
			candidates = append(candidates, field.CodeSpan(c.Candidate))
		}
		note := fmt.Sprintf("Spread %s — %s\n\n%s\n\n%s\n\n%s\n\n%s", strings.Join(candidates, ", "), answer.Decision,
			answer.Reason, answer.Obligation, answer.NextEdit, answer.Cost)
		if answer.CoveredBy != nil {
			note += fmt.Sprintf("\n\nCovered by #%d at judgment.", *answer.CoveredBy)
		} else if answer.Correction != nil {
			note += "\n\nCorrection: " + answer.Correction.Title
		}
		output.Notes = append(output.Notes, reviewProse(reviewDraftExcerpt(note, field.ProseCap)))
	}
	if round.Head != nil && (len(round.Head.Discarded) != 0 || round.Head.OmittedCandidates != 0) {
		output.Notes = append(output.Notes, reviewProse(fmt.Sprintf("%d author sites could not be verified. %d measured candidates were omitted.",
			len(round.Head.Discarded), round.Head.OmittedCandidates)))
	}
	return github.ReviewOutput{Architecture: output}
}

type storedArchitecture struct {
	row    gateCheckRow
	record headArchitecture
}

func (r reviewController) architectureRows(ctx context.Context, key controlplane.Key) ([]*storedArchitecture, error) {
	keys, err := r.store.List(ctx, controlplane.Review)
	if err != nil {
		return nil, err
	}
	var records []*storedArchitecture
	for _, rowKey := range keys {
		if !strings.HasPrefix(rowKey.ID, architecturePrefix(key)) {
			continue
		}
		var stored storedArchitecture
		if err := stored.row.load(ctx, r.store, rowKey, &stored.record); err != nil {
			return nil, err
		}
		records = append(records, &stored)
	}
	return records, nil
}

func (r reviewController) publishArchitectureReviews(ctx context.Context, key controlplane.Key, records []*storedArchitecture, checkpoints map[string]*github.ReviewRecord) (time.Duration, error) {
	var wait time.Duration
	var publishErr error
	for _, stored := range records {
		for i := range stored.record.Rounds {
			round := &stored.record.Rounds[i]
			if round.Reviewer == "" || round.Post.Submitted && !round.Post.Create.Watching(r.now()) {
				continue
			}
			if round.Post.Create.Refused && !round.Post.Submitted {
				pr, err := r.issues.PR(ctx, stored.record.PR)
				if errors.Is(err, github.ErrNotFound) || err == nil && pr.HeadOID != round.Post.Head {
					continue
				}
				if err != nil {
					publishErr = errors.Join(publishErr, err)
					continue
				}
			}
			progress, err := r.keepRecordedReview(ctx, key, stored.record.PR, round.Reviewer, round.output(), &round.Post, checkpoints,
				func(ctx context.Context) error {
					return stored.row.write(ctx, r.store, stored.row.phase, &stored.record)
				})
			if errors.Is(err, controlplane.ErrConflict) {
				r.store.Requeue(key)
				return wait, publishErr
			}
			wait = controlplane.Sooner(wait, progress.After)
			publishErr = errors.Join(publishErr, err)
		}
	}
	return wait, publishErr
}
