package workitem

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/logread"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/sandboxlayout"
)

const journeyJudge = "journey-judge"

func latestRealRemoval(record MergeRecord, pr int, head string) *MergeRemoval {
	for i := len(record.Removals) - 1; i >= 0; i-- {
		removal := &record.Removals[i]
		if removal.PR == pr && removal.Head == head && removal.Verdict == "real" {
			return removal
		}
	}
	return nil
}

func (r reconciler) stepJudgedRemoval(ctx context.Context, key controlplane.Key, row controlplane.Resource, record MergeRecord, index, issue int, attempts []controlplane.AttemptRecord) error {
	removal := &record.Removals[index]
	if removal.Verdict != "" {
		return r.stepRemovalCause(ctx, key, row, record, index, issue)
	}
	var next int64 = 1
	for _, attempt := range attempts {
		next = max(next, attempt.Generation+1)
	}
	for i, check := range removal.Checks {
		if i == len(removal.Cuts) {
			removal.Cuts = append(removal.Cuts, LogCut{CheckID: check.ID})
		}
		cut := &removal.Cuts[i]
		if cut.Done {
			continue
		}
		if attempt := findRemovalAttempt(attempts, cut.Generation, logread.Role, removal.Head); attempt != nil {
			return r.settleRemovalAttempt(ctx, key, *attempt)
		}
		log, err := r.removalLog(ctx, check.ID)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			cut.useFallback()
			return r.saveRemoval(ctx, key, row, record, "merge queue job log unavailable", false)
		}
		generation := max(cut.Generation, next)
		job, ok := logread.Job(r.budget, key.ID, []int{issue}, removal.Head, generation, check.Name, log)
		if !ok {
			return nil
		}
		digest := fmt.Sprintf("%x", sha256.Sum256(log))
		if cut.Generation != generation {
			cut.Generation, cut.LogDigest = generation, digest
			cut.Lines = logread.Tail(log)
			if err := r.writeRemovalChange(ctx, key, row, record, "log reader intent recorded", false); err != nil {
				return r.removalConflict(key, err)
			}
		}
		// The recorded generation identifies the attempt even when demand is
		// lost on restart. Lease admission rejects a stale generation.
		return r.leases.Want(job)
	}
	if attempt := findRemovalAttempt(attempts, removal.JudgeGeneration, journeyJudge, removal.Head); attempt != nil {
		return r.settleRemovalAttempt(ctx, key, *attempt)
	}
	if r.budget == nil {
		return nil
	}
	profile, ok := r.budget.Choose(journeyJudge, 0, nil)
	if !ok {
		return nil
	}
	brief, files, err := r.mergeJudgeBrief(ctx, *removal)
	if err != nil {
		return err
	}
	generation := max(removal.JudgeGeneration, next)
	if removal.JudgeGeneration != generation {
		removal.JudgeGeneration = generation
		if err := r.writeRemovalChange(ctx, key, row, record, "merge queue judge intent recorded", false); err != nil {
			return r.removalConflict(key, err)
		}
	}
	// Like the log reader, a replay posts demand for the recorded generation.
	return r.leases.Want(controlplane.Job{
		Grant: controlplane.Grant{
			WorkItem: key.ID, Role: journeyJudge, Charged: []int{issue},
			StartHead: removal.Head, Profile: profile.String(), Rates: r.budget.Rates(profile),
		},
		Generation: generation, Slots: map[string]int{"agent": 1}, Brief: brief, Files: files, TrimFileTails: true,
	})
}

func findRemovalAttempt(attempts []controlplane.AttemptRecord, generation int64, role, head string) *controlplane.AttemptRecord {
	for i := range attempts {
		if generation != 0 && attempts[i].Generation == generation && attempts[i].Role == role && attempts[i].StartHead == head {
			return &attempts[i]
		}
	}
	return nil
}

func (r reconciler) removalLog(ctx context.Context, id int64) ([]byte, error) {
	if id == 0 {
		return nil, errors.New("check run ID unavailable")
	}
	logCtx, cancel := context.WithTimeout(ctx, ciLogBudget)
	defer cancel()
	return r.repo.JobLog(logCtx, id, apitransport.MaxLeaseFilesSize)
}

func (cut *LogCut) record(excerpt logread.Excerpt) {
	cut.Lines, cut.Fallback, cut.Done = excerpt.Lines, excerpt.Fallback, true
}

func (cut *LogCut) useFallback() {
	if cut.Generation == 0 {
		cut.Lines = []string{"Job log unavailable."}
	}
	cut.Fallback, cut.Done = true, true
}

func (r reconciler) settleRemovalAttempt(ctx context.Context, key controlplane.Key, attempt controlplane.AttemptRecord) error {
	if attempt.State == measures.StateOpen {
		return nil
	}
	record, row, err := LoadMerge(ctx, r.store, key)
	if err != nil {
		return err
	}
	for i := range record.Removals {
		removal := &record.Removals[i]
		if removal.Head != attempt.StartHead {
			continue
		}
		if attempt.Role == journeyJudge && removal.JudgeGeneration == attempt.Generation && removal.Verdict == "" {
			removal.applyJudgement(attempt)
			err = r.writeRemovalChange(ctx, key, row, record, "merge queue removal judged "+removal.Verdict, removal.Settled != "")
			break
		}
		if attempt.Role != logread.Role {
			continue
		}
		for j := range removal.Cuts {
			cut := &removal.Cuts[j]
			if cut.Generation != attempt.Generation || cut.Done {
				continue
			}
			log, logErr := r.removalLog(ctx, cut.CheckID)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			switch {
			case logErr != nil || fmt.Sprintf("%x", sha256.Sum256(log)) != cut.LogDigest || attempt.State != measures.StateEnded:
				cut.useFallback()
			default:
				cut.record(logread.Cut(attempt, log))
			}
			err = r.writeRemovalChange(ctx, key, row, record, "merge queue job log excerpt recorded", false)
			break
		}
		if err != nil {
			break
		}
	}
	if err != nil {
		return r.removalConflict(key, err)
	}
	if attempt.State == measures.StateEnded {
		// A replay after the effect write skips the recorded excerpt or verdict.
		_, err = r.store.SettleApplied(ctx, attempt.ID)
	}
	return err
}

func (removal *MergeRemoval) applyJudgement(attempt controlplane.AttemptRecord) {
	removal.Verdict, removal.Settled = "real", "real"
	removal.VerdictReason = "The Journey judge produced no valid verdict."
	if attempt.State != measures.StateEnded || attempt.Outcome != measures.OutcomeDone || attempt.EnvironmentError != "" {
		return
	}
	template, err := roles.Load(journeyJudge)
	if err != nil || template.Validate(attempt.Result, roles.Context{}) != nil {
		return
	}
	var result struct {
		Judgements []struct {
			Surprise, Answer, Reason string
			Calls                    []string
		}
		Cause *struct{ Title, Body string }
	}
	if json.Unmarshal(attempt.Result, &result) != nil || len(result.Judgements) != len(removal.Checks) || len(result.Judgements) == 0 {
		return
	}
	verdict := "flake"
	var reasons []string
	for i, judgement := range result.Judgements {
		if judgement.Surprise != strconv.Itoa(i+1) || len(judgement.Calls) != 0 {
			return
		}
		if judgement.Answer == "real" || judgement.Answer == "environment" && verdict == "flake" {
			verdict = judgement.Answer
		}
		reasons = append(reasons, fmt.Sprintf("%s (%s): %s", removal.Checks[i].Name, judgement.Answer, judgement.Reason))
	}
	if verdict != "real" {
		if result.Cause == nil || strings.TrimSpace(result.Cause.Title) == "" || strings.TrimSpace(result.Cause.Body) == "" {
			return
		}
		removal.CauseTitle, removal.CauseBody = result.Cause.Title, result.Cause.Body
		removal.Settled = ""
	}
	removal.Verdict, removal.VerdictReason = verdict, strings.Join(reasons, "\n")
}

func (r reconciler) mergeJudgeBrief(ctx context.Context, removal MergeRemoval) (string, map[string][]byte, error) {
	otherGroups := make(map[string]bool)
	keys, err := r.store.List(ctx, controlplane.Merge)
	if err != nil {
		return "", nil, err
	}
	for _, key := range keys {
		record, _, err := LoadMerge(ctx, r.store, key)
		if err != nil {
			return "", nil, err
		}
		for _, other := range record.Removals {
			if other.Group == "" || other.Group == removal.Group {
				continue
			}
			for _, check := range other.Checks {
				otherGroups[check.Name] = true
			}
		}
	}
	const diffName = "change.diff"
	var brief strings.Builder
	cfg, _, _ := r.store.Target()
	fmt.Fprintf(&brief, "## A merge group's failure\n\nPR #%d, head %s, group %s, base %s. Queue removal reason: %s.\n", removal.PR, removal.Head, removal.Group, removal.Base, removal.Reason)
	if cfg.Intake.RequiredSection != "" {
		fmt.Fprintf(&brief, "Use %q as the final acceptance section of a cause issue.\n", cfg.Intake.RequiredSection)
	}
	var baseRuns []github.MergeCheckRun
	var files map[string][]byte
	if removal.Base != "" {
		baseRuns, err = r.repo.MergeCheckRuns(ctx, removal.Base)
		if err != nil {
			return "", nil, err
		}
		diff, err := r.repo.ComparePatches(ctx, removal.Base, removal.Head)
		if err != nil {
			return "", nil, err
		}
		files = map[string][]byte{diffName: diff}
		apitransport.FitLeaseFiles(files, nil)
		fmt.Fprintf(&brief, "Read the change's diff at %s/%s.\n", sandboxlayout.OutDir, diffName)
		fmt.Fprintln(&brief, "\n### Commits between base and group")
		if removal.Group != "" {
			commits, err := r.repo.CompareCommits(ctx, removal.Base, removal.Group)
			if err != nil {
				return "", nil, err
			}
			for _, commit := range commits {
				fmt.Fprintf(&brief, "- %s %s\n", commit.SHA, commit.Title)
			}
		}
	} else {
		fmt.Fprintln(&brief, "The group's base is unavailable. The diff, group comparison and base checks are unavailable.")
	}
	brief.WriteString(removal.jobEvidence(otherGroups, baseRuns))
	return brief.String(), files, nil
}

func (removal MergeRemoval) jobEvidence(otherGroups map[string]bool, base []github.MergeCheckRun) string {
	var brief strings.Builder
	for i, check := range removal.Checks {
		fmt.Fprintf(&brief, "\n### Surprise %d — %s\n\n%s %s\n", i+1, check.Name, check.Conclusion, check.URL)
		if otherGroups != nil {
			status := "unknown"
			if removal.Base != "" {
				status = "did not run"
				for _, run := range base {
					if run.Name != check.Name {
						continue
					}
					if slices.Contains([]string{"failure", "timed_out", "cancelled"}, run.Conclusion) {
						status = "failed"
						break
					}
					if status == "did not run" || run.Conclusion == "success" {
						status = run.Conclusion
						switch status {
						case "success":
							status = "passed"
						case "":
							status = "unfinished"
						}
					}
				}
			}
			fmt.Fprintf(&brief, "Failed in another recorded group: %t. On base: %s.\n", otherGroups[check.Name], status)
		}
		if i < len(removal.Cuts) {
			for _, line := range removal.Cuts[i].Lines {
				fmt.Fprintf(&brief, "> %s\n", line)
			}
		}
	}
	return brief.String()
}

func (r reconciler) saveRemoval(ctx context.Context, key controlplane.Key, row controlplane.Resource, record MergeRecord, cause string, settled bool) error {
	return r.removalConflict(key, r.writeRemovalChange(ctx, key, row, record, cause, settled))
}

func (r reconciler) removalConflict(key controlplane.Key, err error) error {
	if errors.Is(err, controlplane.ErrConflict) {
		r.store.Requeue(key)
		return nil
	}
	return err
}
