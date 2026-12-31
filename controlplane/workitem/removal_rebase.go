package workitem

import (
	"context"
	"fmt"
	"strings"

	"github.com/katl-dev/orchestrator/controlplane"
	journeyjudge "github.com/katl-dev/orchestrator/controlplane/judge"
	"github.com/katl-dev/orchestrator/measures"
)

const (
	resolver = "resolver"
	fixer    = "fixer"
)

func latestRebaseHandover(record MergeRecord, pr int, head string) *MergeRemoval {
	for i := len(record.Removals) - 1; i >= 0; i-- {
		removal := &record.Removals[i]
		if removal.PR == pr && removal.Head == head && removal.Settled == "rebase-handover" {
			return removal
		}
	}
	return nil
}

func (r reconciler) stepRebaseRemoval(ctx context.Context, key controlplane.Key, row controlplane.Resource, record MergeRecord, index, issue int, pr *PRFact, attempts []controlplane.AttemptRecord) error {
	removal := &record.Removals[index]
	if attempt := findRemovalAttempt(attempts, removal.RebaseGeneration, controlplane.KindRebase, "", removal.Head); attempt != nil {
		// Ended attempts are settled by advance. Expired and fenced attempts
		// have no admitted result and must also hand over instead of retrying.
		if !busy(*attempt) {
			return r.settleRebaseAttempt(ctx, key, *attempt)
		}
		return nil
	}
	admitted, err := r.prWorkAdmitted(ctx, key, issue, pr, removal.Head)
	if err != nil || !admitted {
		return err
	}
	if r.budget == nil {
		return nil
	}
	var turns []controlplane.TurnGrant
	for _, role := range []string{resolver, fixer} {
		profile, ok := r.budget.Choose(role, 0, nil, "")
		if !ok {
			return nil
		}
		turns = append(turns, controlplane.TurnGrant{Role: role, Profile: profile.String(), Rates: r.budget.Rates(profile)})
	}
	generation := max(removal.RebaseGeneration, nextGeneration(attempts))
	if removal.RebaseGeneration != generation {
		removal.RebaseGeneration = generation
		if err := r.writeRemovalChange(ctx, key, row, record, "merge queue rebase intent recorded", false); err != nil {
			return r.removalConflict(key, err)
		}
	}
	_, onto, _ := r.store.Target()
	// A replay posts demand at the recorded generation. Once granted, the
	// attempt identifies this removal even across a controller restart.
	return r.leases.Want(controlplane.Job{
		Grant: controlplane.Grant{
			WorkItem:  key.ID,
			Branch:    Branch(issue),
			StartHead: removal.Head,
			Charged:   []int{issue},
			Inputs:    controlplane.LeaseInputs{KindInputs: controlplane.RebaseInputs{Onto: onto, Turns: turns}},
		},
		Generation: generation,
	})
}

func (r reconciler) settleRebaseAttempt(ctx context.Context, key controlplane.Key, attempt controlplane.AttemptRecord) error {
	record, row, err := LoadMerge(ctx, r.store, key)
	if err != nil {
		return err
	}
	for i := range record.Removals {
		removal := &record.Removals[i]
		if removal.RebaseGeneration != attempt.Generation || removal.Head != attempt.StartHead {
			continue
		}
		if removal.Settled != "" {
			break
		}
		settlement := "rebase-handover"
		if result := attempt.RebaseResult; result != nil && result.Status == "pushed" {
			pushes, err := r.store.Pushes(ctx, attempt.ID)
			if err != nil {
				return err
			}
			settlement = ""
			for _, push := range pushes {
				if push.Kind != controlplane.PushPassing || push.Commit != result.Commit {
					continue
				}
				switch push.Outcome {
				case controlplane.PushMoved:
					settlement = "rebased"
				case controlplane.PushHeld, controlplane.PushCompareFailed:
					settlement = "rebase-held"
				}
				break
			}
			if settlement == "" {
				return nil
			}
		}
		removal.Settled = settlement
		if err := r.writeRemovalChange(ctx, key, row, record, "merge queue removal settled by "+settlement, true); err != nil {
			return r.removalConflict(key, err)
		}
		break
	}
	if attempt.State == measures.StateEnded {
		// The removal's settlement is durable before acknowledging the attempt.
		_, err = r.store.SettleApplied(ctx, attempt.ID)
	}
	return err
}

func rebaseInstruction(onto string) string {
	return fmt.Sprintf("\n## Rebase onto %s\n\nRebase the branch onto this commit.\n", onto)
}

func rebaseBrief(attempt controlplane.AttemptRecord, limit int) string {
	var brief strings.Builder
	rebase, _ := attempt.Rebase()
	brief.WriteString(rebaseInstruction(rebase.Onto))
	if result := attempt.RebaseResult; result != nil {
		switch result.Status {
		case "conflict":
			brief.WriteString("\nConflicts:\n")
			if result.Omitted > 0 {
				fmt.Fprintf(&brief, "\n%d omitted from the recorded result.\n", result.Omitted)
			}
			for _, conflict := range result.Conflicts {
				fmt.Fprintf(&brief, "\n### %s\n\n", conflict.Path)
				if conflict.Truncated {
					brief.WriteString("Conflict text was cut. Read this file in the worktree.\n\n")
				}
				fmt.Fprintf(&brief, "%s\n", conflict.Text)
			}
		case "environment":
			fmt.Fprintf(&brief, "\nEnvironment preparation failed:\n%s\n", result.Log)
		case "checks":
			fmt.Fprintf(&brief, "\nRebase checks failed:\n%s\n", result.Report)
		}
	} else {
		brief.WriteString("\nThe rebase job ended without a result.\n")
	}
	return journeyjudge.EvidencePrefix(brief.String(), limit)
}
