package issue

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/tracker"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

const (
	RequirementDecide = "decide"
	RequirementDesign = "design"
	RequirementRefuse = "refuse"
	RequirementHold   = "hold"
)

type RequirementAnswer struct {
	Action      string `json:"action"`
	Reason      string `json:"reason"`
	Evidence    string `json:"evidence"`
	Original    string `json:"original,omitempty"`
	Replacement string `json:"replacement,omitempty"`
	Rejected    string `json:"rejected,omitempty"`
	Question    string `json:"question,omitempty"`
	Missing     string `json:"missing,omitempty"`
	Steps       string `json:"steps,omitempty"`
}

type RequirementJudgment struct {
	Stop        time.Time          `json:"stop"`
	Compactions int                `json:"compactions,omitempty"`
	Base        string             `json:"base,omitempty"`
	Inputs      RequirementInputs  `json:"inputs"`
	Answer      *RequirementAnswer `json:"answer,omitempty"`
	Disposition string             `json:"disposition,omitempty"`
	Applied     time.Time          `json:"applied,omitzero"`
	Detail      string             `json:"detail,omitempty"`
}

type RequirementInputs struct {
	Issue    string `json:"issue_revision"`
	Comments string `json:"comments_revision"`
	PR       int    `json:"pr,omitempty"`
	Head     string `json:"head,omitempty"`
}

type RequirementReversal struct {
	Stop    time.Time      `json:"stop"`
	Comment github.Comment `json:"comment"`
}

func RequirementStop(a *Attempt) bool {
	return a != nil && a.Outcome == OutcomeStopped && a.Need != nil &&
		a.Need.Kind == NeedMaintainer && a.Need.Category == CategoryRequirement
}

func (l Ledger) RequirementGrantSpent() bool {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		a := l.Attempts[i]
		if a.Outcome == OutcomeReleased {
			break
		}
		if a.Role == config.RoleRequirementJudge {
			return true
		}
	}
	return false
}

func (l Ledger) RequirementAuthor(stop time.Time) *Attempt {
	for i := range l.Attempts {
		if l.Attempts[i].Started.Equal(stop) && RequirementStop(&l.Attempts[i]) {
			return &l.Attempts[i]
		}
	}
	return nil
}

// ReleasedRequirement keeps the saved stop across unfinished attempts and
// unrelated releases. An author settles it by finishing, with or without a
// change, or by stopping again with a need. A finished plan settles only a
// planner's stop.
func (l Ledger) ReleasedRequirement() *Attempt {
	plannerFinished := false
	for i, a := range slices.Backward(l.Attempts) {
		if a.Outcome == OutcomeReleased {
			if i == 0 {
				continue
			}
			hold := l.Attempts[i-1]
			if hold.Outcome != OutcomeEscalated || hold.Statement == nil {
				continue
			}
			prior := Ledger{Attempts: l.Attempts[:i-1]}
			stop := prior.RequirementAuthor(hold.Statement.Raised)
			if judge := prior.Last(); stop == nil && judge != nil && judge.Requirement != nil {
				stop = prior.RequirementAuthor(judge.Requirement.Stop)
			}
			if stop != nil {
				if plannerFinished && Authored(*stop, config.RolePlanner) {
					return nil
				}
				return stop
			}
		}
		if !a.Class().Active(KindAuthor) {
			continue
		}
		switch a.Outcome {
		case OutcomeStopped, OutcomeMet, OutcomeMetUnchecked, OutcomeNoChanges:
			return nil
		case OutcomeDone:
			if !Authored(a, config.RolePlanner) {
				return nil
			}
			plannerFinished = true
		}
	}
	return nil
}

func (j RequirementJudgment) Account() string {
	a := j.Answer
	return fmt.Sprintf("## Requirement decision\n\n**Original.** %s\n\n**Replacement.** %s\n\n**Reason.** %s\n\n**Evidence.** %s\n\n**Rejected alternatives.** %s\n\nJudged against default-branch revision `%s`.",
		Neutralise(a.Original), Neutralise(a.Replacement), Neutralise(a.Reason), Neutralise(a.Evidence), Neutralise(a.Rejected), j.Base)
}

// RequirementDirection returns the last accepted change to the delivery
// criterion. A release with qualifying direction binds it to the old decision.
func (l Ledger) RequirementDirection() (*Attempt, time.Time) {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		a := &l.Attempts[i]
		switch {
		case a.Reversal != nil:
			return a, a.Started
		case a.Requirement != nil && a.Requirement.Disposition == RequirementDecide:
			return a, a.Requirement.Applied
		}
	}
	return nil, time.Time{}
}

func (l Ledger) RequirementDecisions() []*RequirementJudgment {
	var decisions []*RequirementJudgment
	var reversed []time.Time
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		a := l.Attempts[i]
		if a.Reversal != nil {
			reversed = append(reversed, a.Reversal.Stop)
		}
		j := a.Requirement
		if j != nil && j.Disposition == RequirementDecide && !slices.ContainsFunc(reversed, j.Stop.Equal) {
			decisions = append(decisions, j)
		}
	}
	slices.Reverse(decisions)
	return decisions
}

// RequirementInputsOf identifies the issue, comments and open pull request that
// a requirement judgment reads, including edits even when text is restored.
func RequirementInputsOf(ghIssue github.Issue, pr *github.PR, comments []github.Comment) RequirementInputs {
	revisions := make([]string, 0, len(comments))
	for _, c := range comments {
		revisions = append(revisions, fmt.Sprintf("%d %s %s %s %s", c.ID, c.User.Login, c.CreatedAt, c.UpdatedAt, tracker.BodyRevision(c.Body)))
	}
	input := RequirementInputs{
		Issue:    tracker.BodyRevision(ghIssue.User.Login + "\n" + ghIssue.Title + "\n" + ghIssue.Body),
		Comments: tracker.BodyRevision(strings.Join(revisions, "\n")),
	}
	if pr != nil && pr.State == "open" && !pr.Merged {
		input.PR, input.Head = pr.Number, pr.Head.SHA
	}
	return input
}
