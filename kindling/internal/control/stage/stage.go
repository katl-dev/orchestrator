// Package stage owns how work is shown on GitHub: the stage label and its
// colour, the issue's project status, and the issue field linking its pull
// request. The caller chooses the stage and when to show it and the link.
package stage

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// Prefix begins the pull request label that shows a stage.
const Prefix = "kindling/status/"

// The stages that can be shown.
const (
	ActionNeeded        = "Action needed"
	Blocked             = "Blocked"
	NeedsApproval       = "Needs approval"
	ReadyToMerge        = "Ready to merge"
	ResolvingConflicts  = "Resolving conflicts"
	Rebase              = "Rebase"
	ArchitecturalReview = "Architectural review"
	Review              = "Review"
	FixingCI            = "Fixing CI"
	FixingFindings      = "Fixing findings"
	UpdatingPR          = "Updating PR"
	RequirementJudgment = "Requirement judgment"
	Diagnosis           = "Diagnosis"
	Triage              = "Triage"
	Planning            = "Planning"
	Queued              = "Queued"
	WaitingToMerge      = "Waiting to merge"
	WaitingForBuild     = "Waiting for build"
	RunningCI           = "Running CI"
	WaitingForCI        = "Waiting for CI"
)

type hub interface {
	EnsureRepositoryLabel(ctx context.Context, name, color string) error
	AddLabel(ctx context.Context, n int, label string) error
	RemoveLabel(ctx context.Context, n int, label string) error
	PlanningStatuses(ctx context.Context) ([]github.PlanningStatus, error)
	SetIssueStatus(ctx context.Context, n int, statusID string) error
	TextFieldID(ctx context.Context, name string) (int64, error)
	SetIssueField(ctx context.Context, n int, fieldID int64, value string) error
}

// Display shows stages and pull request links on GitHub.
type Display struct {
	config func() *config.Config
	log    *slog.Logger
	gh     hub

	issueStatusMu  sync.Mutex
	issueStatusIDs map[status]string // cached once available, guarded by issueStatusMu

	pullRequestMu       sync.Mutex
	pullRequestFailures map[int]string // guarded by pullRequestMu
}

// New returns a Display writing through gh.
func New(config func() *config.Config, log *slog.Logger, gh hub) *Display {
	return &Display{config: config, log: log, gh: gh, pullRequestFailures: map[int]string{}}
}

func color(stage string) string {
	switch stage {
	case ReadyToMerge, Queued, WaitingToMerge:
		return "238636"
	case NeedsApproval, ActionNeeded:
		return "d1242f"
	case ArchitecturalReview, Review:
		return "8250df"
	case ResolvingConflicts, Rebase, FixingCI, FixingFindings:
		return "ed8b00"
	case Blocked, WaitingForBuild:
		return "656d76"
	default:
		return "0969da"
	}
}

// ShowPR makes stage the only one on pr, or removes every stage if it is empty.
// Add first so a failed update never removes the only visible stage.
// Re-reading the PR settles both writes without replacing unrelated labels.
func (s *Display) ShowPR(ctx context.Context, pr *github.PR, stage string) error {
	want := Prefix + stage
	if stage != "" && !pr.HasLabel(want) {
		if err := s.gh.EnsureRepositoryLabel(ctx, want, color(stage)); err != nil {
			return err
		}
		if err := s.gh.AddLabel(ctx, pr.Number, want); err != nil {
			return err
		}
	}
	for _, l := range pr.Labels {
		if strings.HasPrefix(l.Name, Prefix) && l.Name != want {
			if err := s.gh.RemoveLabel(ctx, pr.Number, l.Name); err != nil {
				return err
			}
		}
	}
	return nil
}

// ShowPullRequest displays pr's URL on the issue. Each pass compares the
// observed value, so it also repairs a failed write or replaces an old URL.
func (s *Display) ShowPullRequest(ctx context.Context, i github.Issue, pr *github.PR) {
	err := s.updatePullRequest(ctx, i, pr.HTMLURL)
	s.pullRequestMu.Lock()
	defer s.pullRequestMu.Unlock()
	if err == nil {
		delete(s.pullRequestFailures, i.Number)
		return
	}
	detail := err.Error()
	seen := false
	for _, previous := range s.pullRequestFailures {
		if previous == detail {
			seen = true
			break
		}
	}
	if !seen {
		s.log.Warn("show issue field", "field", issue.PullRequestField, "issue", i.Number, "err", err)
	}
	s.pullRequestFailures[i.Number] = detail
}

func (s *Display) updatePullRequest(ctx context.Context, i github.Issue, url string) error {
	if i.FieldText(issue.PullRequestField) == url {
		return nil
	}
	id, err := s.gh.TextFieldID(ctx, issue.PullRequestField)
	if err != nil {
		return err
	}
	if i.FieldTextByID(id) == url {
		return nil
	}
	return s.gh.SetIssueField(ctx, i.Number, id, url)
}

// PullRequestWarnings groups equal failures for issues still showing a PR.
func (s *Display) PullRequestWarnings(accept func(int) bool) []string {
	s.pullRequestMu.Lock()
	defer s.pullRequestMu.Unlock()
	groups := map[string][]string{}
	for _, n := range slices.Sorted(maps.Keys(s.pullRequestFailures)) {
		if accept(n) {
			detail := s.pullRequestFailures[n]
			groups[detail] = append(groups[detail], fmt.Sprintf("#%d", n))
		}
	}
	var warnings []string
	for _, detail := range slices.Sorted(maps.Keys(groups)) {
		warnings = append(warnings, fmt.Sprintf("%s issue field for %s: %s", issue.PullRequestField, strings.Join(groups[detail], ", "), detail))
	}
	return warnings
}

type status string

const (
	statusWaiting    status = "waiting"
	statusInProgress status = "in_progress"
	statusInReview   status = "in_review"
)

func boardStatus(stage string) (status, bool) {
	switch stage {
	case Blocked, WaitingForBuild:
		return statusWaiting, true
	case Planning, UpdatingPR, FixingCI, FixingFindings, Rebase, ResolvingConflicts, Triage, Diagnosis, RequirementJudgment:
		return statusInProgress, true
	case Review, ArchitecturalReview, RunningCI, WaitingForCI, WaitingToMerge, ReadyToMerge, Queued, NeedsApproval:
		return statusInReview, true
	default:
		return "", false
	}
}

// CheckIssueStatus validates the mapping when the preview API is available.
// An API error only delays the display; a successful lookup with invalid
// options is a configuration error.
func (s *Display) CheckIssueStatus(ctx context.Context) error {
	if !s.config().IssueStatus.Enabled() {
		return nil
	}
	s.issueStatusMu.Lock()
	defer s.issueStatusMu.Unlock()
	if s.issueStatusIDs != nil {
		return nil
	}
	statuses, err := s.gh.PlanningStatuses(ctx)
	if err != nil {
		s.log.Warn("read issue statuses", "err", err)
		return nil
	}
	options := s.config().IssueStatus.Options()
	ids := make(map[status]string, len(options))
	for _, key := range slices.Sorted(maps.Keys(options)) {
		var match github.PlanningStatus
		for _, candidate := range statuses {
			if candidate.Name == options[key] {
				match = candidate
				break
			}
		}
		if match.ID == "" {
			return fmt.Errorf("issue_status.%s: status %q does not exist", key, options[key])
		}
		if match.Category.State != "OPEN" {
			return fmt.Errorf("issue_status.%s: status %q must have an open category", key, options[key])
		}
		ids[status(key)] = match.ID
	}
	s.issueStatusIDs = ids
	return nil
}

func (s *Display) showIssueStatus(ctx context.Context, n int, st status) {
	if !s.config().IssueStatus.Enabled() {
		return
	}
	if err := s.updateIssueStatus(ctx, n, st); err != nil {
		s.log.Warn("show issue status", "issue", n, "err", err)
	}
}

func (s *Display) updateIssueStatus(ctx context.Context, n int, st status) error {
	if err := s.CheckIssueStatus(ctx); err != nil {
		return err
	}
	s.issueStatusMu.Lock()
	want := s.issueStatusIDs[st]
	s.issueStatusMu.Unlock()
	if want == "" {
		return nil
	}
	return s.gh.SetIssueStatus(ctx, n, want)
}

// ShowIssue puts issue n in stage's project status, or in that of Blocked while
// it is waiting. A stage with no status leaves the issue as it is, and a failed
// write is logged.
func (s *Display) ShowIssue(ctx context.Context, n int, stage string, waiting bool) {
	if waiting {
		stage = Blocked
	}
	if st, ok := boardStatus(stage); ok {
		s.showIssueStatus(ctx, n, st)
	}
}
