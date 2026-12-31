package author

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/gitdiff"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
	"github.com/katl-dev/orchestrator/review/ownership"
	"github.com/katl-dev/orchestrator/review/pathclass"
	"github.com/katl-dev/orchestrator/roles"
)

// ownershipTree reads the pinned revisions and takes snapshots without changing the index.
type ownershipTree interface {
	Head(ctx context.Context, work string) (string, error)
	WorktreeTree(ctx context.Context, work string) (string, error)
	GitOutput(ctx context.Context, dir, index string, stdin []byte, args ...string) ([]byte, error)
}

// supersedes reports whether a replaces the evidence held for b: it answers the
// same question, or names the same owner and retirements.
func supersedes(a, b roles.OwnershipRepair) bool {
	retired := func(r roles.OwnershipRepair) []string {
		var literals []string
		for _, retirement := range r.Retire {
			literals = append(literals, retirement.Literal)
		}
		slices.Sort(literals)
		return literals
	}
	return a.Question == b.Question ||
		a.OwnerPath == b.OwnerPath && a.Definition == b.Definition && slices.Equal(retired(a), retired(b))
}

// noAccount reports a result that left out every ownership field.
func noAccount(a roles.AuthorOwnership) bool {
	return a.Change == nil && a.Owners == nil && a.Repairs == nil
}

// accountProblems checks the ownership fields a result with this status
// carries. Whether a done result needs an account depends on its change, so an
// absent one is left to ownershipCheck.
func accountProblems(a roles.AuthorOwnership, status string) []string {
	done := status == ledger.OutcomeDone
	if done && noAccount(a) {
		return nil
	}
	if err := a.Validate(done, issue.DoneWhenName); err != nil {
		return answers.Problems(err)
	}
	return nil
}

// ownershipCheck judges the decision account of one author job against its
// worktree and settles the account its delivery records.
type ownershipCheck struct {
	git     ownershipTree
	baseRef string
	cfg     config.Architecture
	work    string
	role    string
	// active is false for a job whose change is not code, such as a design's,
	// or that keeps the author's account, such as a nit edit.
	active  bool
	carried *ledger.OwnershipAccount // in force for the head the job continues
	from    string                   // the head the job replaces

	source          string // the starting tree, or a commit holding it
	reportedRepairs []ledger.RepairEvidence
	reported        roles.AuthorOwnership
	tree            string // the worktree snapshot the account was last checked against
	account         *ledger.OwnershipAccount
}

// attach has r refuse a done result whose account does not hold, and check the
// account again when the check's own commands changed the tree.
func (c *ownershipCheck) attach(ctx context.Context, r *Rounds) error {
	if c.active && c.source == "" {
		var err error
		c.source, err = c.git.WorktreeTree(ctx, c.work)
		if err != nil {
			return err
		}
		head, err := c.git.Head(ctx, c.work)
		if err != nil {
			return err
		}
		committed, err := c.git.GitOutput(ctx, c.work, "", nil, "rev-parse", head+"^{tree}")
		if err != nil {
			return err
		}
		if strings.TrimSpace(string(committed)) == c.source {
			c.source = head
		}
	}
	validate := r.Validate
	r.ownership = c
	r.RefusalRound = true
	r.Validate = func(res ImplementerResult, raw json.RawMessage) (string, error) {
		var report string
		if validate != nil {
			var err error
			if report, err = validate(res, raw); err != nil {
				return "", err
			}
		}
		c.reported = res.AuthorOwnership
		problems, err := c.settle(ctx)
		if err != nil || len(problems) == 0 {
			return report, err
		}
		return strings.TrimSpace(report + "\n\n" + ownershipReport(problems)), nil
	}
	r.recheck = func() (string, error) {
		if !c.active {
			return "", nil
		}
		tree, err := c.git.WorktreeTree(ctx, c.work)
		if err != nil || tree == c.tree {
			return "", err
		}
		problems, err := c.settle(ctx)
		if err != nil || len(problems) == 0 {
			return "", err
		}
		return ownershipReport(problems), nil
	}
	return nil
}

func ownershipReport(problems []string) string {
	return "Your account of the decision owners was refused, for these reasons:\n\n- " + strings.Join(problems, "\n- ") +
		"\n\nCorrect the account. If a local repair is unfinished, finish it in /work. Then return the whole result again."
}

// settle checks the reported account against the current worktree. Without
// problems it leaves the account for delivery in c.account.
func (c *ownershipCheck) settle(ctx context.Context) ([]string, error) {
	c.account = nil
	if !c.active {
		if noAccount(c.reported) {
			return nil, nil
		}
		return []string{"change, owners and repairs: must be null for this job"}, nil
	}
	ws, cfg := c.git, c.cfg
	head, err := ws.Head(ctx, c.work)
	if err != nil {
		return nil, err
	}
	git := c.reader(ctx)
	baseOutput, err := git("merge-base", head, c.baseRef)
	if err != nil {
		return nil, err
	}
	if c.tree, err = ws.WorktreeTree(ctx, c.work); err != nil {
		return nil, err
	}
	base := strings.TrimSpace(string(baseOutput))

	earlier := c.reportedRepairs
	if earlier == nil && c.carried != nil {
		earlier = c.carried.Repairs
	}
	reported := c.reported
	if noAccount(reported) {
		paths, err := reviewpolicy.SubstantiveChangedPaths(git, base, c.tree, cfg.Classify, cfg.Comments)
		if err != nil {
			return nil, err
		}
		if len(paths) > 0 {
			return []string{fmt.Sprintf("change, owners and repairs: the pull request changes production code (%s), so return its account", quotedPaths(paths))}, nil
		}
		// An absent account never clears evidence supplied earlier.
		if len(earlier) == 0 {
			c.account = c.carried
			return nil, nil
		}
		if c.carried == nil {
			return []string{"change, owners and repairs: return the account for the repairs reported earlier"}, nil
		}
		reported = roles.AuthorOwnership{DecisionOwners: c.carried.DecisionOwners, Repairs: []roles.OwnershipRepair{}}
	}
	problems := accountProblems(reported, ledger.OutcomeDone)
	if len(problems) > 0 {
		return problems, nil
	}
	if ledger.MechanicalRole(c.role) && *reported.Change == roles.MechanicalChange &&
		c.carried != nil && c.carried.Change != nil && *c.carried.Change == roles.BehaviourChange {
		return []string{"change: describe the whole pull request, whose account in the brief is behaviour, and return its owners"}, nil
	}

	account := &ledger.OwnershipAccount{DecisionOwners: reported.DecisionOwners, Repairs: []ledger.RepairEvidence{}}
	for i, repair := range reported.Repairs {
		var sources []string
		for _, old := range earlier {
			if supersedes(repair, old.OwnershipRepair) {
				sources = append(sources, old.Observed.SourceRevision)
			}
		}
		name := fmt.Sprintf("repairs[%d]", i)
		sources = append(sources, c.source)
		evidence, found, err := c.verify(git, name, repair, sources)
		if err != nil {
			return nil, err
		}
		if evidence.Observed.SourceRevision != "" {
			account.Repairs = append(account.Repairs, evidence)
		} else if len(found) == 0 {
			found = []string{name + ": no starting tree is available to check its citations"}
		}
		problems = append(problems, found...)
	}
	verified := len(account.Repairs)
	var withdrawnRepairs []ledger.RepairEvidence
	for _, old := range earlier {
		if slices.ContainsFunc(account.Repairs[:verified], func(r ledger.RepairEvidence) bool {
			return supersedes(r.OwnershipRepair, old.OwnershipRepair)
		}) {
			continue
		}
		withdrawn, err := c.withdrawnPaths(git, base, old.OwnershipRepair)
		if err != nil {
			return nil, err
		}
		if withdrawn {
			withdrawnRepairs = append(withdrawnRepairs, old)
			continue
		}
		name := fmt.Sprintf("earlier repair %q, missing from repairs", old.Question)
		evidence, found, err := c.verify(git, name, old.OwnershipRepair, []string{old.Observed.SourceRevision})
		if err != nil {
			return nil, err
		}
		restored, err := restoredRepairLiterals(git, old, evidence, cfg.Classify)
		if err != nil {
			return nil, err
		}
		if restored {
			withdrawnRepairs = append(withdrawnRepairs, old)
			continue
		}
		if evidence.Observed.SourceRevision == "" {
			// Keep the original evidence if its tree can no longer be read.
			evidence = old
			if old.Local(cfg.Classify) && len(found) == 0 {
				found = []string{name + ": cannot check its original source tree"}
			}
		}
		account.Repairs = append(account.Repairs, evidence)
		problems = append(problems, found...)
	}
	if err := account.Reported().Validate(true, issue.DoneWhenName); err != nil {
		// An oversized replacement cannot become the next turn's baseline.
		return append(problems, answers.Problems(err)...), nil
	}
	// A later round can restore a withdrawn diff, including through a fix
	// command. Reconsider those repairs until the new head is delivered.
	c.reportedRepairs = append(slices.Clone(account.Repairs), withdrawnRepairs...)
	if len(problems) == 0 {
		c.account = account
	}
	return problems, nil
}

// withdrawnPaths recognises a published repair whose entire footprint was
// reverted, including a deferred repair when the change that reached it is gone.
func (c *ownershipCheck) withdrawnPaths(git func(...string) ([]byte, error), base string, repair roles.OwnershipRepair) (bool, error) {
	if c.from == "" || c.carried == nil ||
		!slices.ContainsFunc(c.carried.Repairs, func(old ledger.RepairEvidence) bool {
			return supersedes(repair, old.OwnershipRepair)
		}) {
		return false, nil
	}
	inRepair := func(path string) bool {
		return path == repair.OwnerPath || slices.ContainsFunc(repair.Retire, func(site roles.RepairRetirement) bool {
			return site.Path == path
		}) || slices.ContainsFunc(repair.Callers, func(site roles.RepairCaller) bool {
			return site.Path == path
		})
	}
	current, err := gitdiff.Paths(git, base, c.tree)
	if err != nil || slices.ContainsFunc(current, inRepair) {
		return false, err
	}
	oldBase, err := git("merge-base", base, c.from)
	if err != nil {
		return false, err
	}
	previous, err := gitdiff.Paths(git, strings.TrimSpace(string(oldBase)), c.from)
	return slices.ContainsFunc(previous, inRepair), err
}

// restoredRepairLiterals recognises withdrawal of a local repair when the same
// files still carry independent edits. Compare the cited definitions with
// their original state. Review still checks the callers' routes.
func restoredRepairLiterals(git func(...string) ([]byte, error), old, current ledger.RepairEvidence, classify func(string) pathclass.Class) (bool, error) {
	if current.Observed.Status != ownership.RepairFailed || len(old.Observed.Matches) == 0 ||
		!old.Local(classify) {
		return false, nil
	}
	source := current.Observed.SourceRevision
	before, err := ownership.VerifyOwnershipRepair(git, old.OwnershipRepair, source, source, classify)
	if err != nil {
		return false, err
	}
	sameSites := func(a, b ownership.LiteralMatches) bool {
		// Line numbers can shift. Truncated locations cannot establish that
		// all the matches are back in their original paths.
		return a.Count == b.Count && a.Count == len(a.Locations) &&
			slices.EqualFunc(a.Locations, b.Locations, func(a, b ownership.MatchLocation) bool { return a.Path == b.Path })
	}
	return maps.EqualFunc(before.Matches, current.Observed.Matches, sameSites) &&
		!maps.EqualFunc(before.Matches, old.Observed.Matches, sameSites), nil
}

// verify checks the repair's citations in the first of sources that holds them
// all, and its result in the current tree when the repair is small enough to be
// due in this change. A deferred repair keeps its observation without a problem.
func (c *ownershipCheck) verify(git func(...string) ([]byte, error), name string, repair roles.OwnershipRepair, sources []string) (ledger.RepairEvidence, []string, error) {
	classify := c.cfg.Classify
	evidence := ledger.RepairEvidence{OwnershipRepair: repair}
	var uncited []string
	for _, source := range sources {
		if source == "" {
			continue
		}
		if _, err := git("cat-file", "-e", source+"^{tree}"); err != nil {
			continue
		}
		observed, err := ownership.VerifyOwnershipRepair(git, repair, source, c.tree, classify)
		if err != nil {
			return evidence, nil, err
		}
		problems, err := citationProblems(git, name, repair, observed)
		if err != nil {
			return evidence, nil, err
		}
		if len(problems) > 0 {
			if uncited == nil {
				uncited = problems
			}
			continue
		}
		evidence.Observed = observed
		if observed.Status == ownership.RepairPassed || !repair.Local(classify) {
			return evidence, nil, nil
		}
		return evidence, resultProblems(name, repair, observed), nil
	}
	return evidence, uncited, nil
}

// citationProblems lists what the source tree lacks. Only the owner may be a
// new file.
func citationProblems(git func(...string) ([]byte, error), name string, repair roles.OwnershipRepair, observed ownership.RepairVerification) ([]string, error) {
	entries, err := gitdiff.TreeEntries(git, observed.SourceRevision)
	if err != nil {
		return nil, err
	}
	files := make(map[string]bool, len(entries))
	for _, e := range entries {
		files[e.Path] = gitdiff.RegularFileMode(e.Mode)
	}
	var problems []string
	for i, source := range observed.Source {
		if source.Matches.Count == 0 {
			problems = append(problems, fmt.Sprintf("%s.retire[%d]: %q does not hold %q before this change", name, i, source.Retirement.Path, source.Retirement.Literal))
		}
	}
	for i, caller := range repair.Callers {
		if !files[caller.Path] {
			problems = append(problems, fmt.Sprintf("%s.callers[%d]: %q does not exist before this change", name, i, caller.Path))
		}
	}
	return problems, nil
}

func resultProblems(name string, repair roles.OwnershipRepair, observed ownership.RepairVerification) []string {
	var problems []string
	if owner := observed.Matches[repair.Definition]; owner.Count != 1 || owner.Locations[0].Path != repair.OwnerPath {
		problems = append(problems, fmt.Sprintf("%s: production code must hold the owner %q exactly once, in %q; found %s",
			name, repair.Definition, repair.OwnerPath, matchText(owner)))
	}
	for _, retirement := range repair.Retire {
		if matches := observed.Matches[retirement.Literal]; matches.Count > 0 {
			problems = append(problems, fmt.Sprintf("%s: this repair is small enough to finish here, but production code still holds %q, %s",
				name, retirement.Literal, matchText(matches)))
		}
	}
	return problems
}

func matchText(m ownership.LiteralMatches) string {
	if m.Count == 0 {
		return "none"
	}
	var at []string
	for _, l := range m.Locations {
		at = append(at, fmt.Sprintf("%s:%d", l.Path, l.Line))
	}
	return fmt.Sprintf("%d at %s", m.Count, strings.Join(at, ", "))
}

func quotedPaths(paths []string) string {
	const shown = 5
	var quoted []string
	for _, p := range paths[:min(len(paths), shown)] {
		quoted = append(quoted, fmt.Sprintf("%q", p))
	}
	if more := len(paths) - shown; more > 0 {
		quoted = append(quoted, fmt.Sprintf("%d more", more))
	}
	return strings.Join(quoted, ", ")
}

// reader reads pinned objects through the worktree. Repairs search the same
// trees, so each object is read once.
func (c *ownershipCheck) reader(ctx context.Context) func(...string) ([]byte, error) {
	seen := map[string][]byte{}
	return func(args ...string) ([]byte, error) {
		key := strings.Join(args, "\x00")
		if out, ok := seen[key]; ok {
			return out, nil
		}
		out, err := c.git.GitOutput(ctx, c.work, "", nil, args...)
		if err == nil {
			seen[key] = out
		}
		return out, err
	}
}
