package filing

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/target"
)

// SpreadReview contains the validated answers and the evidence they were
// judged against. ID identifies the recorded review across retries.
type SpreadReview struct {
	ID              string
	Evidence        *roles.ArchitectureContext
	RequiredSection string
	Answers         []roles.SpreadAnswer
}

type SpreadState string

const (
	SpreadLeft     SpreadState = "leave"
	SpreadCovered  SpreadState = "covered"
	SpreadDeferred SpreadState = "deferred" // Reported coverage no longer qualifies.
	SpreadPending  SpreadState = "pending"
	SpreadFiled    SpreadState = "filed" // Intake created or matched an issue.
	SpreadRefused  SpreadState = "refused"
	SpreadCapped   SpreadState = "capped"
)

type SpreadOutcome struct {
	State SpreadState
	Issue int // Standing issue, or zero when the candidate has none.
}

// FileSpread reconciles one advisory review through ordinary found-work
// intake. Callers retain the outcomes by candidate and retry after the
// returned delay. The home is the source PR's WorkItem for a head. For a
// window only the control issue's source number is used.
func (f *Filer) FileSpread(ctx context.Context, source int, home github.Issue, review SpreadReview) (map[string]SpreadOutcome, time.Duration, error) {
	if source <= 0 || review.ID == "" || review.Evidence == nil || !review.Evidence.Window && home.Number <= 0 {
		return nil, 0, errors.New("spread filing requires a source and a recorded review, and a WorkItem for a head")
	}
	cfg, _, ok := f.store.Target()
	if !ok {
		return nil, 0, errors.New("spread filing requires an active target configuration")
	}
	mode := "head"
	var areas []string
	batch := Batch{Source: source, Found: true}
	if review.Evidence.Window {
		mode = "window"
	} else {
		batch.Home = home.Number
		areas = cfg.Labels.Read(slices.Sorted(maps.Keys(home.Labels)), home.Type).Areas
	}
	batch.spreadReview = spreadKey(mode, review.ID, nil)
	outcomes := make(map[string]SpreadOutcome)
	var drafted []roles.SpreadAnswer
	for _, answer := range review.Answers {
		outcome := SpreadOutcome{State: SpreadLeft}
		switch {
		case answer.CoveredBy != nil:
			number := *answer.CoveredBy
			open, err := f.spreadCoverage(ctx, cfg, number)
			if err != nil {
				return nil, 0, err
			}
			outcome = SpreadOutcome{State: SpreadDeferred}
			if open {
				outcome = SpreadOutcome{State: SpreadCovered, Issue: number}
			}
		case answer.Decision == "issue":
			draft, err := review.draft(batch.spreadReview, answer, cfg.Priority.FoundWorkOption(), areas)
			if err != nil {
				return nil, 0, err
			}
			batch.Drafts = append(batch.Drafts, draft)
			drafted = append(drafted, answer)
			continue
		}
		setSpreadOutcome(outcomes, answer, outcome)
	}
	if len(drafted) == 0 {
		return outcomes, 0, nil
	}
	// The review scope and group keys identify saved intake decisions and
	// let the App's origin marker recover a create whose reply went missing.
	result, after, err := f.File(ctx, batch)
	if err != nil {
		return nil, after, err
	}
	for i, answer := range drafted {
		outcome := SpreadOutcome{State: SpreadPending, Issue: result.Issues[i]}
		switch {
		case result.OverLimit[i]:
			outcome.State = SpreadCapped
		case outcome.Issue != 0 && (result.State == Filed || result.State == Refused):
			outcome.State = SpreadFiled
		case result.State == Refused:
			outcome.State = SpreadRefused
		}
		setSpreadOutcome(outcomes, answer, outcome)
	}
	return outcomes, after, nil
}

func setSpreadOutcome(outcomes map[string]SpreadOutcome, answer roles.SpreadAnswer, outcome SpreadOutcome) {
	for _, citation := range answer.Candidates {
		outcomes[citation.Candidate] = outcome
	}
}

func (f *Filer) spreadCoverage(ctx context.Context, cfg target.Config, number int) (bool, error) {
	issue, err := f.cache.RefreshIssue(ctx, number)
	if errors.Is(err, github.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("recheck spread coverage #%d: %w", number, err)
	}
	if !MayCoverSpread(cfg, issue) {
		return false, nil
	}
	return f.admitter.IssueAdmitted(ctx, issue, cfg.Work.ReadyLabel)
}

// MayCoverSpread applies the same eligibility rule when offering coverage to
// the reviewer and rechecking it before filing. Callers choose which issues
// to offer and handle text admission.
func MayCoverSpread(cfg target.Config, issue github.Issue) bool {
	facts := cfg.Labels.Read(slices.Collect(maps.Keys(issue.Labels)), issue.Type)
	return issue.State == "OPEN" && facts.Kind != "epic" && !facts.Excluded
}

func (r SpreadReview) draft(scope string, answer roles.SpreadAnswer, priority string, areas []string) (Draft, error) {
	title, body, err := r.Evidence.RenderCorrection(answer, r.RequiredSection)
	if err != nil {
		return Draft{}, err
	}
	keys := make([]string, 0, len(answer.Candidates))
	for _, candidate := range answer.Candidates {
		keys = append(keys, candidate.Candidate)
	}
	slices.Sort(keys)
	return Draft{
		Key:      spreadKey("draft", scope, keys),
		Title:    title,
		Body:     body,
		Kind:     answer.Correction.Kind,
		NoPlan:   answer.Correction.Planning == "direct",
		Priority: priority,
		Areas:    areas,
	}, nil
}

// Quote every component to keep the tuple unambiguous even when identifiers
// contain punctuation. The prefix and digest fit in the draft key limit.
func spreadKey(domain, review string, candidates []string) string {
	sum := sha256.Sum224([]byte(fmt.Sprintf("%q %q %q", domain, review, candidates)))
	return fmt.Sprintf("spread-%x", sum)
}
