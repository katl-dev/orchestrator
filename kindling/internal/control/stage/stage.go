// Package stage owns how a stage of work is shown on GitHub: the stages' names,
// the pull request label and its colour, and the issue's project status. Which
// stage an issue or pull request is in, and when to show it, belong to its
// caller.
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
}

// Display shows stages on GitHub.
type Display struct {
	config func() *config.Config
	log    *slog.Logger
	gh     hub

	issueStatusMu  sync.Mutex
	issueStatusIDs map[status]string // cached once available, guarded by issueStatusMu
}

// New returns a Display writing through gh.
func New(config func() *config.Config, log *slog.Logger, gh hub) *Display {
	return &Display{config: config, log: log, gh: gh}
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
