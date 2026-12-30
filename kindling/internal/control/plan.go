package control

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/katl-dev/orchestrator/gitdiff"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

const maxPlanCommits = 20

func (s *Kindling) PlanHistory(ctx context.Context, n int, plan *issue.Plan, head string) issue.PlanHistory {
	if plan == nil || plan.Base == "" {
		return issue.PlanHistory{}
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	history, err := readPlanHistory(s.ws.LiteralMirrorGit(ctx), plan, head, s.defaultRef())
	if err != nil {
		s.log.Warn("read merges since the plan", "issue", n, "base", plan.Base, "err", err)
		return issue.PlanHistory{}
	}
	return history
}

func readPlanHistory(git func(...string) ([]byte, error), plan *issue.Plan, head, defaultRef string) (issue.PlanHistory, error) {
	var history issue.PlanHistory
	common, err := git("merge-base", head, defaultRef)
	if err != nil {
		return history, err
	}
	end := strings.TrimSpace(string(common))
	if end == plan.Base {
		return history, nil
	}
	names := planFileNames(plan.Text)
	paths := make(map[string]bool)
	for _, tree := range []string{plan.Base, end} {
		entries, err := gitdiff.TreeEntries(git, tree)
		if err != nil {
			return history, err
		}
		for _, entry := range entries {
			if names[entry.Path] && gitdiff.RegularFileMode(entry.Mode) {
				paths[entry.Path] = true
			}
		}
	}
	if len(paths) == 0 {
		return history, nil
	}
	// A pathspec can also include descendants where a file became a directory.
	// Read the first-parent diffs in the same log and count only exact matches.
	args := []string{
		"log", "--first-parent", "--no-show-signature", "--diff-merges=first-parent",
		"--no-renames", "--name-only", "-z", "--format=%x00%H%x00%s", plan.Base + ".." + end, "--",
	}
	args = append(args, slices.Sorted(maps.Keys(paths))...)
	out, err := git(args...)
	if err != nil {
		return history, err
	}
	return matchingPlanCommits(string(out), paths)
}

func planFileNames(text string) map[string]bool {
	names := make(map[string]bool)
	for _, name := range strings.FieldsFunc(text, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune("_-./+@", r)
	}) {
		name = strings.TrimPrefix(strings.TrimPrefix(name, "/work/"), "./")
		names[strings.TrimRight(name, ".")] = true
	}
	return names
}

func matchingPlanCommits(log string, paths map[string]bool) (issue.PlanHistory, error) {
	var history issue.PlanHistory
	// Each record starts with a NUL, followed by the hash, subject and paths.
	// Git adds a newline before the first path in the NUL-delimited diff.
	for log != "" {
		header, marked := strings.CutPrefix(log, "\x00")
		hash, rest, hasHash := strings.Cut(header, "\x00")
		subject, rest, hasSubject := strings.Cut(rest, "\x00")
		if !marked || !hasHash || hash == "" || !hasSubject {
			return issue.PlanHistory{}, fmt.Errorf("invalid Git plan history record")
		}
		rest = strings.TrimPrefix(rest, "\n")
		commit := issue.PlanCommit{Hash: hash, Subject: subject}
		matches := false
		for rest != "" && rest[0] != 0 {
			path, next, ok := strings.Cut(rest, "\x00")
			if !ok {
				return issue.PlanHistory{}, fmt.Errorf("invalid Git plan history path")
			}
			if paths[path] {
				matches = true
				if history.Total < maxPlanCommits {
					commit.Paths = append(commit.Paths, path)
				}
			}
			rest = next
		}
		if matches {
			history.Total++
			if len(commit.Paths) > 0 {
				history.Commits = append(history.Commits, commit)
			}
		}
		log = rest
	}
	return history, nil
}

// planStop records the one plan an unplanned issue gets in place of triage. The
// entry is its own replan decision: ledger.replan finds it, and the existing
// replan steps then run the planner and deliver the plan on the kept pull
// request or from the default branch. Nothing else is written, so the issue
// body and its comments are untouched.
//
// The ledger write is the only effect, and CompleteAttempt makes a repeat after
// a crash append nothing more: the entry names its own start as the decision it
// completes, and planFirst finds no second entry eligible once one exists.
func (s *Kindling) planStop(ctx context.Context, o observed, act action) error {
	started := time.Now()
	t := ledger.Triage{Action: ledger.TriageRedo, Reason: act.reason}
	target := &ledger.TriageTarget{Stop: act.reason}
	if o.PR != nil && o.PR.State == "open" {
		t.PRDisposition = ledger.PrKeep
		target.PR, target.Head = o.PR.Number, o.PR.Head.SHA
	}
	s.log.Info("planning before triage", "issue", o.Issue.Number, "reason", act.reason)
	err := s.appendAttempt(ctx, nil, o.Issue.Number, ledger.Attempt{
		Role: ledger.RoleKindling, Outcome: ledger.OutcomeReplanned, Detail: "one plan before triage: " + act.reason, Started: started,
		Triage: &t, TriageTarget: target, Replan: &ledger.ReplanCompletion{TriageStarted: started},
	})
	if err != nil {
		return err
	}
	s.sched.Add(o.Issue.Number)
	return nil
}
