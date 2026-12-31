package apiserver

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/release"
	"github.com/katl-dev/orchestrator/issues"
)

func storeStatus(err error) error {
	switch {
	case errors.Is(err, decisions.ErrNotFound), errors.Is(err, controlplane.ErrUnknownAttempt), errors.Is(err, controlplane.ErrUnknownWorkItem):
		return status.Error(codes.NotFound, err.Error())
	case errors.Is(err, decisions.ErrNotOpen):
		return status.Error(codes.FailedPrecondition, err.Error())
	case errors.Is(err, decisions.ErrInvalidChoice), errors.Is(err, controlplane.ErrInvalidEventFilter):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, controlplane.ErrConflict):
		return status.Error(codes.Aborted, err.Error())
	default:
		return status.Error(codes.Internal, err.Error())
	}
}

func decisionMessage(store *controlplane.Store, v decisions.DecisionView, now time.Time) *apiv1.Decision {
	return &apiv1.Decision{
		Id:            v.ID,
		Phase:         v.Phase,
		Target:        int64(v.Target),
		Rule:          v.Rule,
		Kind:          v.Kind,
		Text:          v.Text,
		Options:       v.Options,
		DefaultOption: v.Default,
		Deadline:      timestamppb.New(v.Deadline),
		Escalation:    string(v.Escalation),
		Answer:        v.Answer,
		AnsweredBy:    v.AnsweredBy,
		Reason:        v.Reason,
		Choice:        v.Choice,
		Answerable:    v.Answerable(now),
		Escalated:     v.Escalated(),
		Url:           issues.URL(store.Identity().Repository, v.Target),
	}
}

func (service) ListDecisions(ctx context.Context, _ *apiv1.ListDecisionsRequest) (*apiv1.ListDecisionsResponse, error) {
	store := storeFromContext(ctx)
	views, err := decisions.ListDecisions(ctx, store)
	if err != nil {
		return nil, storeStatus(err)
	}
	response := &apiv1.ListDecisionsResponse{}
	now := time.Now()
	for _, v := range views {
		if message := decisionMessage(store, v, now); message.GetAnswerable() || message.GetEscalated() {
			response.Decisions = append(response.Decisions, message)
		}
	}
	return response, nil
}

func (service) GetDecision(ctx context.Context, req *apiv1.GetDecisionRequest) (*apiv1.Decision, error) {
	if req.GetId() == "" {
		return nil, status.Error(codes.InvalidArgument, "decision ID is required")
	}
	store := storeFromContext(ctx)
	view, err := decisions.GetDecision(ctx, store, req.GetId())
	if err != nil {
		return nil, storeStatus(err)
	}
	return decisionMessage(store, view, time.Now()), nil
}

func (service) AnswerDecision(ctx context.Context, req *apiv1.AnswerDecisionRequest) (*apiv1.Decision, error) {
	if req.GetId() == "" {
		return nil, status.Error(codes.InvalidArgument, "decision ID is required")
	}
	store := storeFromContext(ctx)
	view, err := decisions.AnswerDecision(ctx, store, req.GetId(), req.GetChoice())
	if err != nil {
		return nil, storeStatus(err)
	}
	return decisionMessage(store, view, time.Now()), nil
}

func (service) RecordChoice(ctx context.Context, req *apiv1.RecordChoiceRequest) (*apiv1.Decision, error) {
	if req.GetDecisionId() == "" {
		return nil, status.Error(codes.InvalidArgument, "decision ID is required")
	}
	store := storeFromContext(ctx)
	view, err := decisions.ChooseDecision(ctx, store, req.GetDecisionId(), req.GetChoice())
	if err != nil {
		return nil, storeStatus(err)
	}
	return decisionMessage(store, view, time.Now()), nil
}

func approvalMessage(store *controlplane.Store, v decisions.ApprovalView) *apiv1.Approval {
	return &apiv1.Approval{
		Id:         v.ID,
		Phase:      v.Phase,
		Action:     string(v.Action),
		Number:     int64(v.Number),
		Head:       v.Head,
		Requester:  v.Requester,
		Quote:      v.Quote,
		Authorises: v.Authorises,
		Open:       v.Open(),
		Url:        issues.URL(store.Identity().Repository, v.Number),
	}
}

func (service) ListApprovals(ctx context.Context, _ *apiv1.ListApprovalsRequest) (*apiv1.ListApprovalsResponse, error) {
	store := storeFromContext(ctx)
	views, err := decisions.ListApprovals(ctx, store)
	if err != nil {
		return nil, storeStatus(err)
	}
	response := &apiv1.ListApprovalsResponse{}
	for _, v := range views {
		response.Approvals = append(response.Approvals, approvalMessage(store, v))
	}
	return response, nil
}

func (service) GetApproval(ctx context.Context, req *apiv1.GetApprovalRequest) (*apiv1.Approval, error) {
	if req.GetId() == "" {
		return nil, status.Error(codes.InvalidArgument, "approval ID is required")
	}
	store := storeFromContext(ctx)
	view, err := decisions.GetApproval(ctx, store, req.GetId())
	if err != nil {
		return nil, storeStatus(err)
	}
	return approvalMessage(store, view), nil
}

func attemptMessage(r controlplane.AttemptRecord) *apiv1.Attempt {
	a := &apiv1.Attempt{
		Id:         r.ID,
		WorkItem:   r.WorkItem,
		Role:       r.Role,
		Profile:    r.Profile,
		Generation: r.Generation,
		State:      string(r.State),
		Settlement: string(r.Settlement),
		Outcome:    string(r.Outcome),
		Need:       r.Need,
		Verdict:    r.Verdict,
		Stop:       r.Stop,
		Granted:    timestamppb.New(r.Granted),
	}
	if !r.Ended.IsZero() {
		a.Ended = timestamppb.New(r.Ended)
	}
	return a
}

func (service) ListAttempts(ctx context.Context, req *apiv1.ListAttemptsRequest) (*apiv1.ListAttemptsResponse, error) {
	limit, err := pageLimit(req.GetLimit(), 50)
	if err != nil {
		return nil, err
	}
	store := storeFromContext(ctx)
	keys, err := store.List(ctx, controlplane.Attempt)
	if err != nil {
		return nil, storeStatus(err)
	}
	records := make([]controlplane.AttemptRecord, 0, len(keys))
	for _, key := range keys {
		record, err := store.Attempt(ctx, key.ID)
		if err != nil {
			return nil, storeStatus(err)
		}
		records = append(records, record)
	}
	slices.SortFunc(records, func(a, b controlplane.AttemptRecord) int {
		return cmp.Or(b.Granted.Compare(a.Granted), cmp.Compare(a.ID, b.ID))
	})
	response := &apiv1.ListAttemptsResponse{}
	for _, record := range records[:min(limit, len(records))] {
		response.Attempts = append(response.Attempts, attemptMessage(record))
	}
	return response, nil
}

func (service) GetAttempt(ctx context.Context, req *apiv1.GetAttemptRequest) (*apiv1.Attempt, error) {
	if req.GetId() == "" {
		return nil, status.Error(codes.InvalidArgument, "attempt ID is required")
	}
	record, err := storeFromContext(ctx).Attempt(ctx, req.GetId())
	if err != nil {
		return nil, storeStatus(err)
	}
	return attemptMessage(record), nil
}

func (service) ListEvents(ctx context.Context, req *apiv1.ListEventsRequest) (*apiv1.ListEventsResponse, error) {
	limit, err := pageLimit(req.GetLimit(), 100)
	if err != nil {
		return nil, err
	}
	events, err := storeFromContext(ctx).EventsAfter(ctx, controlplane.Kind(req.GetKind()), req.GetResourceId(), req.GetAfter(), limit)
	if err != nil {
		return nil, storeStatus(err)
	}
	response := &apiv1.ListEventsResponse{NextAfter: req.GetAfter()}
	for _, event := range events {
		response.Events = append(response.Events, &apiv1.Event{
			Sequence:   event.Sequence,
			Kind:       string(event.Kind),
			ResourceId: event.ResourceID,
			From:       event.From,
			To:         event.To,
			Cause:      event.Cause,
			RecordedAt: timestamppb.New(event.RecordedAt),
		})
		response.NextAfter = event.Sequence
	}
	return response, nil
}

func (service) ResetCounters(ctx context.Context, req *apiv1.ResetCountersRequest) (*apiv1.ResetCountersResponse, error) {
	number, key := req.GetNumber(), req.GetKey()
	if number <= 0 {
		return nil, status.Error(codes.InvalidArgument, "issue number must be positive")
	}
	if len(key) > 128 || strings.TrimSpace(key) == "" {
		return nil, status.Error(codes.InvalidArgument, "reset key must be nonblank and at most 128 bytes")
	}
	store := storeFromContext(ctx)
	reset, err := store.ResetCounters(ctx, int(number), key)
	if err != nil {
		return nil, storeStatus(err)
	}
	return &apiv1.ResetCountersResponse{
		Number:   number,
		Url:      issues.URL(store.Identity().Repository, int(number)),
		Sequence: reset.Sequence,
		ResetAt:  timestamppb.New(reset.At),
	}, nil
}

func (service) ListWorkItems(ctx context.Context, req *apiv1.ListWorkItemsRequest) (*apiv1.ListWorkItemsResponse, error) {
	if req.GetAfter() < 0 {
		return nil, status.Error(codes.InvalidArgument, "after must be nonnegative")
	}
	limit, err := pageLimit(req.GetLimit(), 100)
	if err != nil {
		return nil, err
	}
	store := storeFromContext(ctx)
	items, err := store.ListWorkItems(ctx, req.GetAfter(), limit)
	if err != nil {
		return nil, storeStatus(err)
	}

	repository := store.Identity().Repository
	response := &apiv1.ListWorkItemsResponse{NextAfter: req.GetAfter()}
	for _, item := range items {
		response.WorkItems = append(response.WorkItems, &apiv1.WorkItem{
			Issue: int64(item.Issue),
			Phase: item.Phase,
			Url:   issues.URL(repository, item.Issue),
		})
		response.NextAfter = int64(item.Issue)
	}
	return response, nil
}

func (service) GetReleaseInWork(ctx context.Context, _ *apiv1.GetReleaseInWorkRequest) (*apiv1.GetReleaseInWorkResponse, error) {
	store := storeFromContext(ctx)
	record, phase, err := release.InWork(ctx, store)
	if err != nil {
		return nil, storeStatus(err)
	}
	if record == nil {
		return &apiv1.GetReleaseInWorkResponse{}, nil
	}

	message := &apiv1.Release{
		Key:       record.Key,
		Milestone: int64(record.Milestone),
		Issue:     record.Issue.ObjectID,
		Phase:     string(phase),
	}
	if message.Issue != 0 {
		message.Url = issues.URL(store.Identity().Repository, int(message.Issue))
	}
	if record.Plan != nil {
		message.Plan = &apiv1.ReleasePlan{}
		for _, issue := range record.Plan {
			message.Plan.Issues = append(message.Plan.Issues, int64(issue))
		}
	}
	return &apiv1.GetReleaseInWorkResponse{Release: message}, nil
}

func (service) GetWorkOrder(ctx context.Context, _ *apiv1.GetWorkOrderRequest) (*apiv1.GetWorkOrderResponse, error) {
	store := storeFromContext(ctx)
	response := &apiv1.GetWorkOrderResponse{}
	if cfg, _, ok := store.Target(); ok {
		response.Concurrent = proto.Int64(int64(cfg.Work.Concurrent))
	}
	if order, ok := store.WorkOrder(); ok {
		repository := store.Identity().Repository
		response.Order = &apiv1.WorkOrder{Entries: make([]*apiv1.WorkOrderEntry, 0, len(order))}
		for _, entry := range order {
			response.Order.Entries = append(response.Order.Entries, &apiv1.WorkOrderEntry{
				Issue:     int64(entry.Number),
				Url:       issues.URL(repository, entry.Number),
				Place:     entry.Place,
				DecidedBy: string(entry.DecidedBy),
			})
		}
	}
	return response, nil
}

func pageLimit(limit, fallback int32) (int, error) {
	switch {
	case limit < 0:
		return 0, status.Error(codes.InvalidArgument, "limit must be nonnegative")
	case limit == 0:
		return int(fallback), nil
	default:
		return min(int(limit), 500), nil
	}
}
