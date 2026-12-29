// Package steering applies the maintainer's GitHub steering commands.
package steering

import (
	"context"
	"errors"
	"fmt"

	"github.com/katl-dev/orchestrator/controlplane/admission"
	"github.com/katl-dev/orchestrator/controlplane/control"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/issues"
)

var (
	ErrUntrustedHold   = errors.New("action-needed label is attributed to an untrusted account")
	ErrUnconfirmedHold = errors.New("pause is unconfirmed")
	ErrWrite           = errors.New("GitHub steering write failed")
)

type Steering struct {
	client   *github.Client
	cache    *github.Cache
	admitter *admission.Admitter
}

func New(client *github.Client, cache *github.Cache, admitter *admission.Admitter) *Steering {
	return &Steering{client: client, cache: cache, admitter: admitter}
}

// SetScope places the issue in the open milestone with the given exact title.
func (s *Steering) SetScope(ctx context.Context, number int, title string) error {
	milestone, err := s.client.OpenMilestone(ctx, title)
	if err != nil {
		return fmt.Errorf("list open milestones: %w", err)
	}
	if milestone.Number == 0 {
		return fmt.Errorf("open milestone %q: %w", title, github.ErrNotFound)
	}
	issue, err := s.cache.RefreshIssue(ctx, number)
	if err != nil {
		return fmt.Errorf("read issue #%d: %w", number, err)
	}
	// The live milestone detects a repeat, including after a lost write response.
	if issue.Milestone.Number == milestone.Number {
		return nil
	}
	err = s.client.SetIssueMilestone(ctx, number, milestone.Number)
	s.cache.InvalidateIssue(number)
	if err != nil {
		return fmt.Errorf("%w while setting the milestone of issue #%d: %w", ErrWrite, number, err)
	}
	return nil
}

// Pause puts a trusted hold on the given issue.
func (s *Steering) Pause(ctx context.Context, number int) error {
	// EnsureLabel reads the live labels, so a repeat after a lost write response
	// skips the write when the label landed.
	err := s.client.EnsureLabel(ctx, number, issues.ActionNeededLabel)
	s.cache.InvalidateIssue(number)
	if err != nil {
		return fmt.Errorf("%w while labelling issue #%d: %w", ErrWrite, number, err)
	}
	issue, err := s.cache.RefreshIssue(ctx, number)
	if err != nil {
		return fmt.Errorf("check pause on issue #%d: %w", number, err)
	}
	held, err := control.Held(ctx, issue, s.admitter.TrustedAccount)
	if err != nil {
		return fmt.Errorf("attribute pause on issue #%d: %w", number, err)
	}
	if held {
		return nil
	}
	for attribution := range control.HoldAttributions(issue) {
		if !attribution.At.IsZero() {
			return ErrUntrustedHold
		}
	}
	return ErrUnconfirmedHold
}
