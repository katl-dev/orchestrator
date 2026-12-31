package apiserver

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/controlplane/control"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/release"
	"github.com/katl-dev/orchestrator/controlplane/steering"
	"github.com/katl-dev/orchestrator/issues"
)

// WithSteering supplies the maintainer's GitHub writes once they are ready.
func WithSteering(load func() *steering.Steering) Option {
	return func(s *service) { s.steering = load }
}

func (s service) loadSteering() (*steering.Steering, error) {
	if s.steering != nil {
		if ops := s.steering(); ops != nil {
			return ops, nil
		}
	}
	return nil, status.Error(codes.Unavailable, "GitHub steering is not ready")
}

func (s service) SetScope(ctx context.Context, req *apiv1.SetScopeRequest) (*apiv1.SetScopeResponse, error) {
	number, title := req.GetNumber(), req.GetMilestoneTitle()
	if number < 1 || strings.TrimSpace(title) == "" {
		return nil, status.Error(codes.InvalidArgument, "a positive issue number and milestone title are required")
	}
	ops, err := s.loadSteering()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, githubTimeout)
	defer cancel()
	store := storeFromContext(ctx)
	url := issues.URL(store.Identity().Repository, int(number))
	if err := ops.SetScope(ctx, int(number), title); err != nil {
		return nil, steeringStatus(ctx, err, url)
	}
	return &apiv1.SetScopeResponse{Number: number, Url: url}, nil
}

func (s service) Pause(ctx context.Context, req *apiv1.PauseRequest) (*apiv1.PauseResponse, error) {
	target := req.GetTarget()
	if target != apiv1.PauseTarget_PAUSE_TARGET_NEW_WORK && target != apiv1.PauseTarget_PAUSE_TARGET_RELEASE {
		return nil, status.Error(codes.InvalidArgument, "pause target must be new work or release")
	}
	ops, err := s.loadSteering()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, githubTimeout)
	defer cancel()
	store := storeFromContext(ctx)
	var number int
	if target == apiv1.PauseTarget_PAUSE_TARGET_RELEASE {
		record, _, err := release.InWork(ctx, store)
		if err != nil {
			return nil, storeStatus(err)
		}
		if record == nil {
			return nil, status.Error(codes.FailedPrecondition, "there is no release in work")
		}
		number = int(record.Issue.ObjectID)
		if number == 0 {
			return nil, status.Error(codes.FailedPrecondition, "the release in work has no issue yet")
		}
	} else {
		record, err := control.Read(ctx, store)
		if err != nil {
			return nil, storeStatus(err)
		}
		number = int(record.Issue.ObjectID)
		if number == 0 {
			return nil, status.Error(codes.FailedPrecondition, "there is no control issue yet")
		}
	}
	url := issues.URL(store.Identity().Repository, number)
	if err := ops.Pause(ctx, number); err != nil {
		return nil, steeringStatus(ctx, err, url)
	}
	return &apiv1.PauseResponse{Number: int32(number), Url: url}, nil
}

func steeringStatus(ctx context.Context, err error, url string) error {
	if ctx.Err() != nil {
		return status.FromContextError(ctx.Err()).Err()
	}
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return status.FromContextError(err).Err()
	case errors.Is(err, github.ErrNotFound):
		return status.Error(codes.NotFound, err.Error())
	case errors.Is(err, steering.ErrUntrustedHold):
		return status.Errorf(codes.FailedPrecondition, "pause is not in effect. Remove %s on GitHub first: %s", issues.ActionNeededLabel, url)
	case errors.Is(err, steering.ErrUnconfirmedHold):
		return status.Errorf(codes.Unavailable, "pause is unconfirmed on %s. Run the command again", url)
	case github.WriteRefused(err):
		return status.Error(codes.FailedPrecondition, err.Error())
	default:
		slog.WarnContext(ctx, "GitHub steering command failed", "issue", url, "error", err)
		if errors.Is(err, steering.ErrWrite) {
			return status.Error(codes.Unavailable, "GitHub write could not be confirmed. It is safe to run the command again")
		}
		return status.Error(codes.Unavailable, "GitHub steering is unavailable")
	}
}
