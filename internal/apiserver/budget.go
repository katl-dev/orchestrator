package apiserver

import (
	"context"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/controlplane/budget"
	"github.com/katl-dev/orchestrator/measures"
)

// WithBudget supplies the running Budget after the store opens.
func WithBudget(current func() *budget.Budget) Option {
	return func(s *service) { s.budget = current }
}

// WithMeasures supplies the exporter shared with the metrics listener.
func WithMeasures(exporter *measures.Exporter) Option {
	return func(s *service) { s.measures = exporter }
}

func (s service) GetBudgetPacing(context.Context, *apiv1.GetBudgetPacingRequest) (*apiv1.GetBudgetPacingResponse, error) {
	var pacing *budget.Budget
	if s.budget != nil {
		pacing = s.budget()
	}
	if pacing == nil {
		return nil, status.Error(codes.Unavailable, "budget pacing is not ready")
	}
	view, ready := pacing.Pacing()
	if !ready {
		return nil, status.Error(codes.Unavailable, "budget pacing is not ready")
	}

	response := &apiv1.GetBudgetPacingResponse{FleetLevel: int32(view.Level)}
	for _, pool := range view.Pools {
		wire := &apiv1.BudgetPool{Name: pool.Name}
		for _, limit := range pool.Limits {
			row := &apiv1.BudgetLimit{
				Window:       limit.Window,
				Scope:        limit.Scope,
				Paced:        limit.Paced,
				State:        limit.State,
				ResetsAt:     timestamppb.New(limit.Reset),
				ResetSource:  limit.ResetSource,
				Uncalibrated: limit.Uncalibrated,
			}
			if limit.UsedKnown {
				row.UsedPercent = proto.Float64(limit.Used)
				if limit.Paced {
					row.LeadPoints = proto.Float64(limit.Lead)
				}
			}
			wire.Limits = append(wire.Limits, row)
		}
		response.Pools = append(response.Pools, wire)
	}
	return response, nil
}

func (s service) GetBudgetFigures(context.Context, *apiv1.GetBudgetFiguresRequest) (*apiv1.GetBudgetFiguresResponse, error) {
	if s.measures == nil {
		return nil, status.Error(codes.Unavailable, "budget figures are not ready")
	}
	view, ready := s.measures.Windowed()
	if !ready {
		return nil, status.Error(codes.Unavailable, "budget figures are not ready")
	}
	response := &apiv1.GetBudgetFiguresResponse{Samples: make([]*apiv1.BudgetSample, 0, len(view))}
	for _, sample := range view {
		response.Samples = append(response.Samples, &apiv1.BudgetSample{
			Name:   sample.Name,
			Labels: sample.Labels,
			Value:  sample.Value,
		})
	}
	return response, nil
}
