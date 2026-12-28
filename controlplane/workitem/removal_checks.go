package workitem

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/logread"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/sandboxlayout"
)

const (
	journeyJudge        = "journey-judge"
	invalidJudgeVerdict = "The Journey judge produced no valid verdict."
)

const removalEvidenceLimit = apitransport.MaxMessageSize / 4

func latestRealRemoval(record MergeRecord, pr int, head string) *MergeRemoval {
	for i := len(record.Removals) - 1; i >= 0; i-- {
		removal := &record.Removals[i]
		if removal.PR == pr && removal.Head == head && removal.Verdict == "real" {
			return removal
		}
	}
	return nil
}

func (r reconciler) stepJudgedRemoval(ctx context.Context, key controlplane.Key, row controlplane.Resource, record MergeRecord, index, issue int, pr *PRFact, attempts []controlplane.AttemptRecord) error {
	removal := &record.Removals[index]
	if removal.Verdict != "" {
		return r.stepRemovalCause(ctx, key, row, record, index, issue)
	}
	if r.budget == nil {
		return nil
	}
	admitted, err := r.prWorkAdmitted(ctx, key, issue, pr, removal.Head)
	if err != nil || !admitted {
		return err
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
		if attempt := findRemovalAttempt(attempts, cut.Generation, controlplane.KindRole, logread.Role, removal.Head); attempt != nil {
			return r.settleRemovalAttempt(ctx, key, issue, pr, *attempt)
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
	if attempt := findRemovalAttempt(attempts, removal.JudgeGeneration, controlplane.KindRole, journeyJudge, removal.Head); attempt != nil {
		return r.settleRemovalAttempt(ctx, key, issue, pr, *attempt)
	}
	profile, ok := r.budget.Choose(journeyJudge, 0, nil, "")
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

func findRemovalAttempt(attempts []controlplane.AttemptRecord, generation int64, kind controlplane.LeaseKind, role, head string) *controlplane.AttemptRecord {
	for i := range attempts {
		if generation != 0 && attempts[i].Generation == generation && attempts[i].Kind() == kind &&
			(role == "" || attempts[i].Role == role) && attempts[i].StartHead == head && !judgesJourney(attempts[i]) {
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
	for delay := 50 * time.Millisecond; ; delay = min(2*delay, time.Second) {
		log, err := r.repo.JobLog(logCtx, id, apitransport.MaxLeaseFilesSize)
		var status *github.StatusError
		if err == nil || logCtx.Err() != nil || errors.Is(err, github.ErrNotFound) ||
			errors.As(err, &status) && (status.Status == http.StatusNotFound || status.Status == http.StatusGone) {
			return log, err
		}
		// Retry within the diagnostic download budget, including signed
		// storage errors. Each call obtains a fresh download URL.
		select {
		case <-logCtx.Done():
			return nil, logCtx.Err()
		case <-time.After(delay/2 + rand.N(delay/2)):
		}
	}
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

func (r reconciler) settleRemovalAttempt(ctx context.Context, key controlplane.Key, issue int, pr *PRFact, attempt controlplane.AttemptRecord) error {
	if attempt.State == measures.StateOpen || judgesJourney(attempt) {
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
		if attempt.Role == journeyJudge && removal.JudgeGeneration == attempt.Generation {
			if removal.Verdict == "" {
				removal.applyJudgement(attempt)
				err = r.writeRemovalChange(ctx, key, row, record, "merge queue removal judged "+removal.Verdict, removal.Settled != "")
				if removal.CauseFiling {
					return r.removalConflict(key, err)
				}
			} else if removal.causePending() {
				return nil
			} else if pr != nil && !pr.Closed && !pr.Merged && pr.Number == removal.PR && pr.Head == removal.Head &&
				removal.Cause != 0 && removal.Hold == "" && !removal.CauseLinked && record.repeatedFailure(i) {
				// Confirm the dependency before acknowledging the current result.
				return r.stepRemovalCause(ctx, key, row, record, i, issue)
			}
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
			cut.useFallback()
			if attempt.State == measures.StateEnded && attempt.Outcome == measures.OutcomeDone && attempt.EnvironmentError == "" {
				log, logErr := r.removalLog(ctx, cut.CheckID)
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if logErr == nil && fmt.Sprintf("%x", sha256.Sum256(log)) == cut.LogDigest {
					cut.record(logread.Cut(attempt, log))
				}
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

type judgeResult struct {
	Judgements []struct {
		Surprise, Answer, Reason string
		Calls                    []string
	}
	Cause *struct{ Title, Body string }
}

func decodeJudgement(attempt controlplane.AttemptRecord) (judgeResult, bool) {
	var result judgeResult
	if attempt.State != measures.StateEnded || attempt.Outcome != measures.OutcomeDone || attempt.EnvironmentError != "" {
		return result, false
	}
	template, err := roles.Load(journeyJudge)
	if err != nil || template.ValidateStored(attempt.Result) != nil {
		return result, false
	}
	err = json.Unmarshal(attempt.Result, &result)
	return result, err == nil && len(result.Judgements) != 0
}

func (removal *MergeRemoval) applyJudgement(attempt controlplane.AttemptRecord) {
	removal.Verdict, removal.Settled = "real", "real"
	removal.VerdictReason = invalidJudgeVerdict
	result, valid := decodeJudgement(attempt)
	if !valid {
		return
	}
	verdict := "flake"
	var reasons []string
	next := 1
	for _, judgement := range result.Judgements {
		first, last, rangeGiven := strings.Cut(judgement.Surprise, "-")
		end := next
		if rangeGiven {
			n, err := strconv.Atoi(last)
			if err != nil || last != strconv.Itoa(n) || n <= next {
				return
			}
			end = n
		}
		if first != strconv.Itoa(next) || end > len(removal.Checks) || len(judgement.Calls) != 0 {
			return
		}
		if judgement.Answer == "real" || judgement.Answer == "environment" && verdict == "flake" {
			verdict = judgement.Answer
		}
		name := removal.Checks[next-1].Name
		if rangeGiven {
			name = "Jobs " + judgement.Surprise
		}
		reasons = append(reasons, fmt.Sprintf("%s (%s): %s", name, judgement.Answer, judgement.Reason))
		next = end + 1
	}
	if next != len(removal.Checks)+1 {
		return
	}
	if verdict != "real" {
		if result.Cause == nil || strings.TrimSpace(result.Cause.Title) == "" || strings.TrimSpace(result.Cause.Body) == "" {
			return
		}
		removal.CauseTitle, removal.CauseBody = result.Cause.Title, result.Cause.Body
		removal.CauseFiling = true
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
		fmt.Fprintf(&brief, "End a cause issue body with a line of the exact form %q, replacing the example text with a testable acceptance criterion.\n",
			"**"+cfg.Intake.RequiredSection+":** The affected job passes under the stated conditions.")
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
				if brief.Len() >= removalEvidenceLimit/4 {
					fmt.Fprintln(&brief, "Additional commits omitted from the brief.")
					break
				}
				fmt.Fprintf(&brief, "- %s %s\n", evidencePrefix(commit.SHA, 64), evidencePrefix(commit.Title, 512))
			}
		}
	} else {
		fmt.Fprintln(&brief, "The group's base is unavailable. The diff, group comparison and base checks are unavailable.")
	}
	fmt.Fprintf(&brief, "\nThe group has %d failing jobs.\n", len(removal.Checks))
	brief.WriteString(removal.jobEvidence(otherGroups, baseRuns, removalEvidenceLimit))
	return brief.String(), files, nil
}

func evidencePrefix(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	for limit > 0 && !utf8.RuneStart(text[limit]) {
		limit--
	}
	return text[:limit]
}

func (removal MergeRemoval) jobEvidence(otherGroups map[string]bool, base []github.MergeCheckRun, limit int) string {
	var brief strings.Builder
	perJob := max(256, limit/max(1, len(removal.Checks)))
	for i, check := range removal.Checks {
		var job strings.Builder
		fmt.Fprintf(&job, "\n### Surprise %d — %s\n\n%s %s\n", i+1,
			evidencePrefix(check.Name, perJob/4), evidencePrefix(check.Conclusion, 24), evidencePrefix(check.URL, perJob/4))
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
			fmt.Fprintf(&job, "Failed in another recorded group: %t. On base: %s.\n", otherGroups[check.Name], evidencePrefix(status, 24))
		}
		if i < len(removal.Cuts) {
			lines := removal.Cuts[i].Lines
			lineLimit := (perJob-job.Len())/max(1, len(lines)) - 3
			if lineLimit > 0 {
				for _, line := range lines {
					fmt.Fprintf(&job, "> %s\n", evidencePrefix(line, lineLimit))
				}
			}
		}
		if brief.Len()+job.Len() > limit-100 {
			fmt.Fprintf(&brief, "\nEvidence for jobs %d through %d omitted to fit the lease.\n", i+1, len(removal.Checks))
			break
		}
		brief.WriteString(job.String())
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
