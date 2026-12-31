package controlplane

import (
	"errors"

	"github.com/katl-dev/orchestrator/internal/spreadread"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/target"
)

// SpreadInputs carries a read and its frozen target configuration. The
// controller selects the pins, keeps the snapshot across pages and joins costs.
type SpreadInputs struct {
	spreadread.Request
}

func (SpreadInputs) leaseKind() LeaseKind { return KindSpread }

func spreadLeaseKind() kindDef {
	return kindDef{
		want: func(_ *Leases, job *Job) (bool, error) {
			if job.Build || len(job.Slots) != 0 || job.Brief != "" || len(job.Files) != 0 ||
				job.ResultContext != nil || job.Holder != "" {
				return false, errors.New("spread job cannot carry preparation or model inputs")
			}
			read := job.Inputs.KindInputs.(SpreadInputs).Request
			encoded, err := read.Encode()
			if err != nil {
				return false, err
			}
			if job.WorkItem == "" {
				job.WorkItem = read.ID()
			}
			if job.StartHead == "" {
				job.StartHead = read.End
			}
			// Freeze the caller's snapshot, including nested slices, while
			// demand waits to be granted.
			read, err = spreadread.Decode(encoded)
			if err != nil {
				return false, err
			}
			job.Inputs = LeaseInputs{SpreadInputs{Request: read}}
			return true, validateGrant(job.Grant)
		},
		validate: func(g Grant) error {
			read := g.Inputs.KindInputs.(SpreadInputs).Request
			if g.WorkItem != read.ID() || g.StartHead != read.End ||
				g.Role != "" || g.Profile != "" || len(g.Rates) != 0 || len(g.Charged) != 0 ||
				g.ReviewedHead != "" || g.WritesBranch || g.Branch != "" || g.InitialBranchHead != nil ||
				g.ReviewAttempt != "" {
				return errors.New("grant does not match its pinned spread read")
			}
			return read.Validate()
		},
		resolve: func(_ *Leases, _ *Job, _ target.Config, _ string, report SyncReport) (bool, bool) {
			return !report.SupportsStructuralSpread, false
		},
		lease: func(_ *Leases, lease *LeaseGrant, job Job, _ target.Config, _ bool) {
			inputs := job.Inputs.KindInputs.(SpreadInputs)
			*lease = LeaseGrant{
				WorkItem:     job.WorkItem,
				StartHead:    job.StartHead,
				TimeLeft:     lease.TimeLeft,
				ConfigCommit: inputs.ConfigCommit,
				Inputs:       inputs,
			}
		},
		validateResult: func(g Grant, result AttemptResult) bool {
			if result.Kind != KindSpread || len(result.Usage) != 0 || result.UsageFinal ||
				result.Gate != nil || result.Rebase != nil || len(result.Body) != 0 ||
				result.Need != "" || result.Verdict != "" || result.EnvironmentError != "" || result.Session != "" {
				return false
			}
			if result.Outcome != measures.OutcomeDone {
				return result.Spread == nil
			}
			return result.Spread != nil && result.Spread.Matches(g.Inputs.KindInputs.(SpreadInputs).Request)
		},
		accept: func(record *AttemptRecord, result AttemptResult) {
			record.SpreadResult = result.Spread
		},
		settlesOnReport: true,
		mirrorOnly:      true,
		decode:          decodeInputs[SpreadInputs],
	}
}
