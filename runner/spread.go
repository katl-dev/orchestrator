package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/gitdiff"
	"github.com/katl-dev/orchestrator/internal/spreadread"
	"github.com/katl-dev/orchestrator/review/spread"
)

const spreadReadTimeout = 2 * time.Minute

func (r *Runner) prepareSpread(ctx context.Context, lease *apiv1.Lease, _ *attempt) prepareOutcome {
	read, err := spreadread.Decode(lease.GetSpreadRequest())
	if err != nil {
		return prepareOutcome{err: err}
	}
	if read.End != lease.GetStartHead() || read.ConfigCommit != lease.GetConfigCommit() ||
		read.ID() != lease.GetWorkItem() || len(lease.GetSlots()) != 0 ||
		lease.GetRole() != "" || lease.GetProfile() != "" {
		return prepareOutcome{err: errors.New("spread request does not match its lease")}
	}
	if err := validateCommandIdentity(lease.GetAttemptId(), lease.GetWorkItem()); err != nil {
		return prepareOutcome{err: err}
	}
	ctx, cancel := context.WithTimeout(ctx, spreadReadTimeout)
	defer cancel()
	page := r.readSpread(ctx, read)
	return prepareOutcome{step: &apiv1.SpreadResult{
		ReadId: page.ID, Digest: page.Digest, Size: int64(page.Size), Data: page.Data, Incomplete: page.Incomplete,
	}}
}

func (r *Runner) readSpread(ctx context.Context, read spreadread.Request) spreadread.Report {
	page := spreadread.Report{ID: read.ID()}
	incomplete := func(err error) spreadread.Report {
		message := err.Error()
		page.Incomplete = strings.ToValidUTF8(message[:min(len(message), spreadread.MaxProblemBytes)], "?")
		return page
	}
	if err := r.layout.refreshMirror(ctx, r.cfg.Remote, false); err != nil {
		return incomplete(err)
	}
	git := func(args ...string) ([]byte, error) {
		return runGitRawInput(ctx, nil, nil, append([]string{
			"--no-replace-objects", "--literal-pathspecs", "--git-dir", r.layout.mirror(),
		}, args...)...)
	}
	value, err := measureSpread(git, read)
	if err != nil {
		return incomplete(err)
	}
	data, err := json.Marshal(value)
	if err != nil {
		return incomplete(err)
	}
	if err := ctx.Err(); err != nil {
		return incomplete(err)
	}
	return read.Result(data)
}

func measureSpread(git func(...string) ([]byte, error), read spreadread.Request) (any, error) {
	if err := gitdiff.RequireFullHistory(git); err != nil {
		return nil, err
	}
	classify := read.Paths.Classify
	switch read.Mode {
	case spreadread.Head:
		pins := []string{read.Base, read.End}
		if read.Account != nil {
			pins = append(pins, read.Account.Revision)
		}
		for _, pin := range pins {
			resolved, err := git("rev-parse", "--verify", pin+"^{commit}")
			if err != nil {
				return nil, err
			}
			if strings.TrimSpace(string(resolved)) != pin {
				return nil, errors.New("spread head read requires commit objects")
			}
		}
		// The PR base can be another work branch. Resolve the pinned merge
		// base rather than including the stack parent's changes in the diff.
		raw, err := git("merge-base", read.Base, read.End)
		if err != nil {
			return nil, err
		}
		base := strings.TrimSpace(string(raw))
		if !gitdiff.IsObjectID(base) {
			return nil, errors.New("git merge-base did not report a commit")
		}
		var accounts []spread.DecisionAccount
		if read.Account != nil {
			accounts = append(accounts, *read.Account)
		}
		head, err := spread.MeasureHead(git, base, read.End, classify, read.Settings, accounts...)
		return spreadread.HeadResult{MergeBase: base, Head: head}, err
	case spreadread.History:
		steps, err := gitdiff.FirstParents(git, read.End, read.Limit)
		if err != nil {
			return nil, err
		}
		return spreadread.HistoryResult{Steps: steps, Next: steps[len(steps)-1].Parent}, nil
	case spreadread.Movement:
		changes, err := spread.ReadWindow(git, read.End, read.Limit, classify)
		if err != nil {
			return nil, err
		}
		if changes[0].Parent != read.Base {
			return nil, fmt.Errorf("%w: movement does not start at %s", gitdiff.ErrIncompleteHistory, read.Base)
		}
		for i, change := range changes {
			changes[i] = spread.Change{Commit: change.Commit, Parent: change.Parent, Structure: change.Structure}
		}
		return changes, nil
	case spreadread.Window:
		return measureSpreadWindow(git, read)
	case spreadread.Comparison:
		return compareSpreadWindows(git, read)
	default:
		return nil, errors.New("unknown spread read")
	}
}

func spreadWindow(git func(...string) ([]byte, error), read spreadread.Request, end string) (spread.Window, error) {
	changes, err := spread.ReadWindow(git, end, read.Settings.Window, read.Paths.Classify)
	if err != nil {
		return spread.Window{}, err
	}
	return spread.MeasureWindow(changes, read.Settings)
}

func changeSteps(changes []spread.Change) []gitdiff.FirstParentStep {
	steps := make([]gitdiff.FirstParentStep, len(changes))
	for i, change := range changes {
		steps[i] = gitdiff.FirstParentStep{Commit: change.Commit, Parent: change.Parent}
	}
	return steps
}

func measureSpreadWindow(git func(...string) ([]byte, error), read spreadread.Request) (spreadread.WindowResult, error) {
	w, err := spreadWindow(git, read, read.End)
	if err != nil {
		return spreadread.WindowResult{}, err
	}
	result := spreadread.WindowResult{
		Steps: changeSteps(w.Changes), Files: w.Files,
	}
	if len(read.Keys) == 0 {
		result.Signals, result.Historical = w.Signals, w.Historical
		return result, nil
	}
	seen := make(map[spread.Key]bool, len(read.Keys))
	for _, key := range read.Keys {
		signal := w.Observation(key)
		if signal.Threshold == 0 || seen[signal.Key] {
			return spreadread.WindowResult{}, errors.New("spread key is repeated or unknown at the pinned end")
		}
		seen[signal.Key] = true
		result.Signals = append(result.Signals, signal)
		if read.Evidence {
			if !signal.Qualifies() {
				return spreadread.WindowResult{}, errors.New("spread evidence key does not qualify at the pinned end")
			}
			result.Findings = append(result.Findings, w.Finding(signal))
		}
	}
	if read.Evidence {
		matched := 0
		for i := range w.Changes {
			change := &w.Changes[i]
			if decisions, ok := read.Decisions[change.Commit]; ok {
				change.Decisions = decisions
				matched++
			}
		}
		if matched != len(read.Decisions) {
			return spreadread.WindowResult{}, errors.New("spread checked decisions reference a commit outside the pinned window")
		}
		result.Evidence, err = w.Evidence(git, result.Signals)
	}
	return result, err
}

func compareSpreadWindows(git func(...string) ([]byte, error), read spreadread.Request) (spreadread.ComparisonResult, error) {
	steps, err := gitdiff.FirstParents(git, read.End, read.Limit)
	if err != nil {
		return spreadread.ComparisonResult{}, err
	}
	history := make([]string, len(steps))
	for i, step := range steps {
		history[i] = step.Commit
	}
	if slices.Index(history, read.Base) <= read.Settings.Window ||
		(!slices.Contains(history, read.Finding.Revision) && steps[len(steps)-1].Parent != "") {
		return spreadread.ComparisonResult{}, fmt.Errorf("%w: comparison bounds do not cover disjoint windows and the original finding", gitdiff.ErrIncompleteHistory)
	}
	before, err := spreadWindow(git, read, read.Base)
	if err != nil {
		return spreadread.ComparisonResult{}, err
	}
	after, err := spreadWindow(git, read, read.End)
	if err != nil {
		return spreadread.ComparisonResult{}, err
	}
	comparison, err := spread.CompareCorrection(git, read.Paths.Classify, history, before, after, *read.Finding)
	return spreadread.ComparisonResult{
		Comparison: comparison, Before: changeSteps(before.Changes), After: changeSteps(after.Changes),
		BeforeSupport: spreadread.SupportFor(comparison.Before), AfterSupport: spreadread.SupportFor(comparison.After),
	}, err
}
