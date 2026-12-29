package workitem

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/architecturereview"
	"github.com/katl-dev/orchestrator/controlplane/budget"
	"github.com/katl-dev/orchestrator/controlplane/control"
	"github.com/katl-dev/orchestrator/controlplane/filing"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/gitdiff"
	"github.com/katl-dev/orchestrator/internal/spreadread"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/target"
)

const (
	spreadWatching  = "watching"
	spreadReviewing = "reviewing"

	// A pending review that cannot be prepared for this long is recorded as
	// failed, so it cannot keep later ends from being measured. It outlasts an
	// ordinary outage. Waiting for budget or a runner has no such limit.
	spreadPrepareLimit = 6 * time.Hour
)

// spreadSource reads the merge facts that Git does not hold.
type spreadSource interface {
	mergeHistorySource
	DefaultBranch(context.Context) (string, error)
	BranchPullRequests(context.Context, string) ([]github.PR, error)
	ClosingPullRequests(context.Context, int) ([]github.PR, error)
}

// spreadIssues also says when its open issues are complete enough to offer the
// reviewer as existing coverage.
type spreadIssues interface {
	issueSource
	HasResynced() bool
}

// spreadRecord is the repository's whole spread state. One row holds it so
// the cursor, the keys and the pending review always change together.
//
// Deliberate duplication: spreadDocument in kindling/internal/control/window.go
// keeps the same ledger over a local checkout and a blocking slot. The rules
// both apply are in review/spread. Share the ledger when its transitions can
// run without the store and the reads they checkpoint between.
type spreadRecord struct {
	Chain        spreadChain
	Cursor       string // The last evaluated end.
	Sequence     int    // First-parent steps up to the cursor since the start.
	Settings     spread.Settings
	Paths        target.SpreadPaths
	Dispositions map[string]spreadDisposition
	Evaluation   *spreadEvaluation
	Pending      *spreadReview
	Summaries    map[string]spreadSummary     // By window end.
	Corrections  map[string]trackedCorrection // By finding.
}

type spreadDisposition struct {
	Key spread.Key
	spread.Disposition
	Correction string `json:",omitempty"` // The finding whose standing issue covers the key.
}

type spreadPages struct {
	spreadread.Request
	Started time.Time
	Problem string `json:",omitempty"` // Why the latest try did not finish.
}

// spreadEvaluation pins the next due end while its window is measured.
type spreadEvaluation struct {
	Steps int
	Gap   bool
	Read  spreadPages
}

// spreadReview reserves the keys selected at End until their answers settle.
type spreadReview struct {
	End          string
	Candidates   []spreadCandidate
	PRs          map[string]int // Contributing commits with a known pull request.
	Evidence     spreadPages
	Findings     map[string]spreadread.PinnedFinding
	Problem      string `json:",omitempty"`
	ProblemSince time.Time

	// The validated judgment is saved before anything is filed from it.
	Judged  bool
	Attempt string
	Context *roles.ArchitectureContext
	Section string
	Answers []roles.SpreadAnswer
}

type spreadCandidate struct {
	ID     string
	Signal spread.Signal // Levels only. The evidence read rebuilds the support.
	Cost   spread.CostComparison
}

// spreadSummary is the compact result of one window kept for reporting.
type spreadSummary struct {
	Sequence           int
	First              string // The oldest step. The key is the newest.
	Evaluated, Settled time.Time
	Settings           spread.Settings
	Paths              target.SpreadPaths
	Gap                bool
	Files              map[spread.Class][2]int // median, p90
	Cost               spread.CohortCost
	Qualifying         map[spread.Measure]int
	Selected           []spreadCandidate
	Deferred           int
	Movement           []spread.Movement               `json:",omitempty"`
	Attempt, Profile   string                          `json:",omitempty"`
	Failure            string                          `json:",omitempty"` // Why the keys stayed unjudged.
	Answers            []roles.SpreadAnswer            `json:",omitempty"`
	Outcomes           map[string]filing.SpreadOutcome `json:",omitempty"` // By candidate, including refused filings.
}

type spreadController struct {
	reconciler
	source   spreadSource
	filer    architecturereview.SpreadFiler
	resynced func() bool
}

// NewSpreadController measures the default branch's change spread, has each
// crossing judged once and compares the changes around merged corrections. It
// reads no WorkItem and nothing else waits for it.
func NewSpreadController(store *controlplane.Store, leases *controlplane.Leases, pacing *budget.Budget, source spreadSource, issues spreadIssues, material materialSource, filer *filing.Filer) (*controlplane.Controller, error) {
	if filer == nil {
		return nil, errors.New("change spread requires the filing service")
	}
	r := newSpreadController(store, leases, pacing, source, issues, material, filer)
	return controlplane.NewController(store, controlplane.Review, interval, r.reconcile)
}

func newSpreadController(store *controlplane.Store, leases *controlplane.Leases, pacing *budget.Budget, source spreadSource, issues spreadIssues, material materialSource, filer architecturereview.SpreadFiler) spreadController {
	return spreadController{
		reconciler: reconciler{store: store, leases: leases, budget: pacing, issues: issues, material: material, now: time.Now},
		source:     source, filer: filer, resynced: issues.HasResynced,
	}
}

func (r spreadController) reconcile(ctx context.Context, key controlplane.Key) (time.Duration, error) {
	if key != controlplane.SpreadKey {
		return 0, nil // WorkItem passes own the pull request rows of this kind.
	}
	cfg, head, configured := r.store.Target()
	if !configured || !gitdiff.IsObjectID(head) {
		return interval, nil
	}
	p := spreadPass{spreadController: r, cfg: cfg, head: head, paths: spreadPaths(cfg)}
	if err := p.row.load(ctx, r.store, key, &p.spreadRecord); err != nil {
		return interval, err
	}
	var correctionErr error
	if p.paths.Enabled() {
		if err := p.followChain(ctx); err != nil {
			return interval, err
		}
		// Corrections and the reviews progress independently, so one that
		// cannot be observed holds back only its own keys.
		correctionErr = p.followCorrections(ctx)
		if errors.Is(correctionErr, controlplane.ErrConflict) {
			return interval, correctionErr
		}
		if p.Pending == nil {
			if err := p.evaluate(ctx); err != nil {
				return interval, errors.Join(correctionErr, err)
			}
		}
	}
	// A reserved review keeps its own pinned settings and finishes even if the
	// target stops configuring paths.
	var after time.Duration
	var err error
	if p.Pending != nil {
		after, err = p.review(ctx)
	}
	return controlplane.Sooner(interval, after), errors.Join(correctionErr, err)
}

type spreadPass struct {
	spreadController
	spreadRecord
	row   gateCheckRow
	cfg   target.Config
	head  string // The default branch at the observed target commit.
	paths target.SpreadPaths
}

// save checkpoints the record at the revision this pass loaded. A step marks a
// transition that must happen once for an end, and its cause is kept as an event.
func (p *spreadPass) save(ctx context.Context, step, cause string) error {
	data, err := json.Marshal(p.spreadRecord)
	if err != nil {
		return err
	}
	phase := spreadWatching
	if p.Pending != nil {
		phase = spreadReviewing
	}
	written, err := p.store.Write(ctx, p.row.key, controlplane.Change{
		ExpectedRevision: p.row.revision, Phase: phase, Data: data,
		Step: step, Cause: cmp.Or(cause, "track change spread"), RecordEvent: step != "",
	})
	if err != nil {
		return err
	}
	if written {
		p.row.revision++
	} else if step != "" {
		return fmt.Errorf("spread step %q is already recorded: %w", step, controlplane.ErrConflict)
	}
	return nil
}

func (p *spreadPass) read(ctx context.Context, pages *spreadPages, result any) (bool, error) {
	done, problem, err := p.readSpread(ctx, &pages.Request, &pages.Started, true, result, func() bool { return true })
	if err == nil {
		pages.Problem = problem
	}
	return done, err
}

func (p *spreadPass) request(mode, end string) spreadPages {
	return spreadPages{Started: p.now(), Request: spreadread.Request{
		Mode: mode, End: end, ConfigCommit: p.head, Settings: p.cfg.Spread, Paths: p.paths,
	}}
}

// spreadPaths puts each class's globs in one order. They form a union, so
// reordering them must not invalidate earlier judgments.
func spreadPaths(cfg target.Config) target.SpreadPaths {
	paths := cfg.SpreadPaths()
	for _, globs := range []*[]string{&paths.Code, &paths.Tests, &paths.Docs} {
		slices.Sort(*globs)
		*globs = slices.Compact(*globs)
	}
	return paths
}

func sameSpreadPaths(a, b target.SpreadPaths) bool {
	return slices.Equal(a.Code, b.Code) && slices.Equal(a.Tests, b.Tests) && slices.Equal(a.Docs, b.Docs)
}

func spreadKeyID(key spread.Key) string {
	data, _ := json.Marshal(key)
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

// spreadChain is the part of the default branch's first-parent history that
// the cursor, the open corrections and their windows need.
type spreadChain struct {
	Commits []string // Newest first.
	Root    bool     // Commits ends at the root.
	Read    *spreadPages
	Deeper  bool `json:",omitempty"` // Read continues below Commits.
}

// full reports whether a window ending at index i has all its steps. The root
// has no first parent and is not a step.
func (c spreadChain) full(i, window int) bool { return len(c.Commits)-1-i >= window }

// extend joins a finished history read. A read from the top that meets no
// known commit is widened until it does or reaches the root, so a rewritten
// branch replaces exactly the commits it dropped.
func (c *spreadChain) extend(history spreadread.HistoryResult, now time.Time) {
	commits := make([]string, len(history.Steps))
	for i, step := range history.Steps {
		commits[i] = step.Commit
	}
	root := history.Next == ""
	switch {
	case c.Deeper:
		c.Commits, c.Root = append(c.Commits, commits[1:]...), root
	case len(c.Commits) == 0 || root && !slices.ContainsFunc(commits, c.contains):
		c.Commits, c.Root = commits, root
	default:
		i := slices.IndexFunc(commits, c.contains)
		if i < 0 {
			c.Read.Limit *= 2
			c.Read.Page, c.Read.Started = 0, now
			return
		}
		c.Commits = append(commits[:i:i], c.Commits[slices.Index(c.Commits, commits[i]):]...)
	}
	c.Read, c.Deeper = nil, false
}

func (c *spreadChain) contains(commit string) bool { return slices.Contains(c.Commits, commit) }

// followChain keeps the history up to date without holding up the pass. Older
// commits are still in first-parent order while a newer read is out.
func (p *spreadPass) followChain(ctx context.Context) error {
	c := &p.Chain
	if c.Read == nil {
		if len(c.Commits) != 0 && c.Commits[0] == p.head {
			return nil
		}
		read := p.request(spreadread.History, p.head)
		read.Limit = p.cfg.Spread.Stride + 1
		if len(c.Commits) == 0 {
			read.Limit = p.cfg.Spread.Window + 1
		}
		c.Read = &read
	}
	var history spreadread.HistoryResult
	done, err := p.read(ctx, c.Read, &history)
	if err != nil {
		return err
	}
	if done {
		deeper := c.Deeper
		c.extend(history, p.now())
		if !deeper {
			p.trimChain()
		}
	}
	return p.save(ctx, "", "")
}

// deepen asks for older history. It reports false when there is none.
func (p *spreadPass) deepen() bool {
	c := &p.Chain
	if c.Root || len(c.Commits) == 0 {
		return false
	}
	if c.Read == nil {
		read := p.request(spreadread.History, c.Commits[len(c.Commits)-1])
		read.Limit = max(p.cfg.Spread.Window+1, len(c.Commits))
		c.Read, c.Deeper = &read, true
	}
	return true
}

func (p *spreadPass) trimChain() {
	deepest := max(0, slices.Index(p.Chain.Commits, p.Cursor))
	for _, c := range p.Corrections {
		if !c.settled() && c.Finding != nil {
			deepest = max(deepest, slices.Index(p.Chain.Commits, c.Finding.Revision))
		}
	}
	if keep := deepest + p.cfg.Spread.Window + 1; keep < len(p.Chain.Commits) {
		p.Chain.Commits, p.Chain.Root = p.Chain.Commits[:keep:keep], false
	}
}

// nextEnd picks the next window in first-parent order. A cursor lost to a
// rewritten branch restarts at the latest full window and reports the gap.
func (p *spreadPass) nextEnd() (end string, steps int, gap bool) {
	c, settings := &p.Chain, p.cfg.Spread
	if len(c.Commits) == 0 {
		return "", 0, false
	}
	at := slices.Index(c.Commits, p.Cursor)
	if at < 0 {
		if !c.full(0, settings.Window) {
			p.deepen()
			return "", 0, false
		}
		if p.Cursor == "" {
			return c.Commits[0], settings.Window, false
		}
		return c.Commits[0], settings.Stride, true
	}
	// A larger configured window may need more history than existed at the
	// next stride. Start at the first stride that can supply it.
	for steps = settings.Stride; at >= steps; steps += settings.Stride {
		if c.full(at-steps, settings.Window) {
			return c.Commits[at-steps], steps, false
		}
		if p.deepen() {
			break
		}
	}
	return "", 0, false
}

// evaluate measures the next due end. The cursor, dispositions, summary and
// any pending review become visible in one write, before anything is dispatched.
func (p *spreadPass) evaluate(ctx context.Context) error {
	ev := p.Evaluation
	if ev != nil && !p.Chain.contains(ev.Read.End) {
		p.leases.WithdrawReview(ev.Read.ID())
		ev = nil // The branch was rewritten during the read.
	}
	if ev == nil {
		p.Evaluation = nil
		end, steps, gap := p.nextEnd()
		if end == "" {
			return p.save(ctx, "", "")
		}
		if summary, seen := p.Summaries[end]; seen {
			summary.Gap = summary.Gap || gap
			p.Summaries[end] = summary
			p.Cursor = end
			p.Sequence += steps
			return p.save(ctx, "", "")
		}
		ev = &spreadEvaluation{Steps: steps, Gap: gap, Read: p.request(spreadread.Window, end)}
		p.Evaluation = ev
	}
	var window spreadread.WindowResult
	done, err := p.read(ctx, &ev.Read, &window)
	if err != nil {
		return err
	}
	if !done {
		return p.save(ctx, "", "")
	}
	changes := spreadChanges(window.Steps)
	if err := p.observeCosts(ctx, changes); err != nil {
		return err
	}
	p.applyWindow(*ev, window, spread.Window{Changes: changes})
	summary := p.Summaries[ev.Read.End]
	return p.save(ctx, "window:"+ev.Read.End, fmt.Sprintf(
		"measured change spread at %s: %d keys selected, %d deferred", ev.Read.End, len(summary.Selected), summary.Deferred))
}

func spreadChanges(steps []gitdiff.FirstParentStep) []spread.Change {
	changes := make([]spread.Change, len(steps))
	for i, step := range steps {
		changes[i] = spread.Change{Commit: step.Commit, Parent: step.Parent}
	}
	return changes
}

func (p *spreadPass) observeCosts(ctx context.Context, changes []spread.Change) error {
	branch, err := p.source.DefaultBranch(ctx)
	if err != nil {
		return err
	}
	return ObserveChangeCosts(ctx, p.store, p.source, branch, changes)
}

func (p *spreadPass) applyWindow(ev spreadEvaluation, window spreadread.WindowResult, costs spread.Window) {
	end, settings := ev.Read.End, ev.Read.Settings
	if p.Cursor != "" && (p.Settings.Window != settings.Window || !sameSpreadPaths(p.Paths, ev.Read.Paths)) {
		// Levels from another measurement basis do not compare. The standing
		// issue still covers its key.
		for id, d := range p.Dispositions {
			d.Disposition = spread.Disposition{Issue: d.Issue}
			p.Dispositions[id] = d
		}
	}
	p.Evaluation = nil
	p.Cursor, p.Settings, p.Paths = end, settings, ev.Read.Paths
	p.Sequence += ev.Steps

	state := make(map[spread.Key]spread.Disposition)
	covered := make(map[int]bool)
	for _, d := range p.Dispositions {
		state[d.Key] = d.Disposition
		if d.Correction != "" {
			// Issue state and any correction in flight were just observed.
			covered[d.Issue] = true
		}
	}
	selected, deferred := spread.SelectCrossings(window.Signals, state, func(n int) bool { return covered[n] }, p.Sequence)
	if p.Dispositions == nil {
		p.Dispositions = make(map[string]spreadDisposition)
	}
	for key, disposition := range state {
		id := spreadKeyID(key)
		d := p.Dispositions[id]
		d.Key, d.Disposition = key, disposition
		p.Dispositions[id] = d
	}

	everything := make([]int, len(costs.Changes))
	for i := range everything {
		everything[i] = i
	}
	summary := spreadSummary{
		Sequence: p.Sequence, First: costs.Changes[0].Commit, Evaluated: p.now(),
		Settings: settings, Paths: ev.Read.Paths, Gap: ev.Gap, Deferred: deferred, Movement: window.Movement,
		Files:      make(map[spread.Class][2]int),
		Cost:       costs.CompareCost(spread.Signal{Support: everything}).Support,
		Qualifying: make(map[spread.Measure]int),
	}
	for class, files := range window.Files {
		summary.Files[class] = [2]int{files.Median, files.P90}
	}
	for _, signal := range window.Signals {
		summary.Qualifying[signal.Key.Measure]++
	}
	pending := spreadReview{End: end, PRs: make(map[string]int)}
	keys := make([]spread.Key, 0, len(selected))
	for _, signal := range selected {
		for _, i := range signal.Support {
			if change := costs.Changes[i]; change.PR != 0 {
				pending.PRs[change.Commit] = change.PR
			}
		}
		cost := costs.CompareCost(signal)
		signal.Support, signal.Groups = nil, nil
		summary.Selected = append(summary.Selected, spreadCandidate{ID: spreadKeyID(signal.Key), Signal: signal, Cost: cost})
		keys = append(keys, signal.Key)
	}
	if len(selected) != 0 {
		pending.Candidates = summary.Selected
		pending.Evidence = spreadPages{Request: ev.Read.Request, Started: p.now()}
		pending.Evidence.Page, pending.Evidence.Keys, pending.Evidence.Evidence = 0, keys, true
		p.Pending = &pending
	}
	if p.Summaries == nil {
		p.Summaries = make(map[string]spreadSummary)
	}
	p.Summaries[end] = summary
}

// review carries the reserved review from its evidence through one model
// attempt to filing. The end names the attempt's WorkItem and the job accepts
// only its first generation, so the store can never grant a second one.
func (p *spreadPass) review(ctx context.Context) (time.Duration, error) {
	pending := p.Pending
	item := controlplane.SpreadWindowItem(pending.End)
	if !pending.Judged {
		attempts, err := p.store.WorkItemAttempts(ctx, item)
		if err != nil {
			return 0, err
		}
		if len(attempts) == 0 {
			return 0, p.dispatch(ctx, item)
		}
		attempt := attempts[0]
		if attempt.State == measures.StateOpen {
			return 0, nil
		}
		if problem := pending.takeJudgment(attempt); problem != "" {
			return 0, p.fail(ctx, attempt, problem)
		}
		if err := p.save(ctx, "judged:"+pending.End, "saved the spread judgment of "+pending.End); err != nil {
			return 0, err
		}
	}
	// The answers are durable. Settling again is a no-op.
	if _, err := p.store.SettleApplied(ctx, pending.Attempt); err != nil {
		return 0, err
	}
	// The review's end and its candidates key every draft, so filing resumes
	// from the drafts and issues it already recorded.
	outcomes, after, err := architecturereview.FileWindow(ctx, p.store, p.filer, filing.SpreadReview{
		ID: pending.End, Evidence: pending.Context, RequiredSection: pending.Section, Answers: pending.Answers,
	})
	if err != nil {
		return after, err
	}
	for _, c := range pending.Candidates {
		if outcome, ok := outcomes[c.ID]; !ok || outcome.State == filing.SpreadPending {
			return after, nil
		}
	}
	return 0, p.finish(ctx, outcomes)
}

// dispatch prepares the reserved review from its pinned evidence and posts the
// demand. A repeat replaces the outstanding demand.
func (p *spreadPass) dispatch(ctx context.Context, item string) error {
	pending := p.Pending
	waiting, err := p.prepare(ctx, item)
	if errors.Is(err, controlplane.ErrConflict) {
		return err
	}
	pending.Problem = waiting
	failing := err != nil || pending.Evidence.Problem != "" && pending.Evidence.Problem != spreadReadUntaken
	if err != nil {
		pending.Problem = err.Error()
	}
	if !failing {
		pending.ProblemSince = time.Time{}
	} else if pending.ProblemSince.IsZero() {
		pending.ProblemSince = p.now()
	}
	if failing && !p.now().Before(pending.ProblemSince.Add(spreadPrepareLimit)) {
		// Nothing can grant the review once the demand is gone. A grant that
		// came first is an attempt the next pass takes up.
		p.leases.WithdrawReview(item)
		attempts, readErr := p.store.WorkItemAttempts(ctx, item)
		if readErr != nil || len(attempts) != 0 {
			return readErr
		}
		return p.fail(ctx, controlplane.AttemptRecord{}, "The review could not be prepared: "+pending.Problem)
	}
	return errors.Join(err, p.save(ctx, "", ""))
}

// prepare reports what the review waits for, or posts its demand.
func (p *spreadPass) prepare(ctx context.Context, item string) (waiting string, err error) {
	pending := p.Pending
	var window spreadread.WindowResult
	done, err := p.read(ctx, &pending.Evidence, &window)
	if err != nil {
		return "", err
	}
	if !done {
		return cmp.Or(pending.Evidence.Problem, "Reading the selected evidence."), nil
	}
	if n := len(pending.Candidates); len(window.Evidence) != n || len(window.Findings) != n {
		return "", errors.New("spread evidence does not cover the selected keys")
	}
	evidence := spread.ReviewEvidence{End: pending.End, Deferred: p.Summaries[pending.End].Deferred}
	pending.Findings = make(map[string]spreadread.PinnedFinding)
	for i, c := range pending.Candidates {
		pending.Findings[c.ID] = window.Findings[i]
		measured := window.Evidence[i]
		measured.Cost = c.Cost
		for j := range measured.Changes {
			measured.Changes[j].PR = pending.PRs[measured.Changes[j].Commit]
		}
		evidence.Window = append(evidence.Window, spread.WindowReviewCandidate{
			ID: c.ID, Key: c.Signal.Key, Previous: p.Dispositions[c.ID].Disposition, Evidence: measured,
		})
	}

	if !p.resynced() {
		return "Waiting for the open issues.", nil
	}
	checkpoint, err := control.Read(ctx, p.store)
	if err != nil {
		return "", err
	}
	source := int(checkpoint.Issue.ObjectID)
	if source == 0 {
		return "Waiting for the control issue.", nil
	}
	material, ok := p.material.(architecturereview.IssueAdmission)
	if !ok {
		return "", errors.New("spread review requires admitted open-issue material")
	}
	cfg := p.cfg
	cfg.Spread = pending.Evidence.Settings
	job, ok, err := architecturereview.Prepare(ctx, controlplane.Job{
		Grant:      controlplane.Grant{WorkItem: item, Charged: []int{source}, StartHead: pending.End},
		Owner:      controlplane.Review,
		Generation: 1,
		Brief: fmt.Sprintf("The window holds the %d first-parent changes ending at this commit. Judge every numbered candidate.",
			pending.Evidence.Settings.Window),
	}, evidence, nil, source, p.issues.OpenIssues(), cfg, material, p.budget)
	if err != nil {
		return "", err
	}
	if !ok {
		p.leases.WithdrawReview(item)
		return "No architecture profile has budget.", nil
	}
	// The findings and the reservation are durable before the demand exists.
	pending.Problem, pending.ProblemSince = "", time.Time{}
	if err := p.save(ctx, "", ""); err != nil {
		return "", err
	}
	return "", p.leases.Want(job)
}

// takeJudgment reads the answers of the end's only attempt. Its problem, if
// any, is final.
func (pending *spreadReview) takeJudgment(a controlplane.AttemptRecord) string {
	pending.Attempt = a.ID
	applied := a.State == measures.StateSettled && a.Settlement == measures.SettlementApplied
	switch {
	case a.State != measures.StateEnded && !applied:
		return "The architecture attempt was lost without a result."
	case a.EnvironmentError != "":
		return "The architecture attempt could not load its environment."
	case a.Outcome != measures.OutcomeDone:
		problem := "The architecture attempt ended without a judgment."
		if a.Need != "" {
			problem += " It reported a " + a.Need + " need."
		}
		return problem
	}
	inputs, _ := a.Inputs.KindInputs.(controlplane.RoleInputs)
	var judgment headJudgment
	if err := json.Unmarshal(a.Result, &judgment); err != nil || inputs.Architecture == nil {
		return "The stored architecture judgment could not be decoded."
	}
	if problems := roles.ValidateSpreadAnswers(inputs.Architecture.Candidates, judgment.Answers, func(answer roles.SpreadAnswer) error {
		_, _, err := inputs.Architecture.RenderCorrection(answer, inputs.RequiredSection)
		return err
	}); len(problems) != 0 {
		return "The stored architecture judgment is invalid: " + strings.Join(problems, "; ")
	}
	pending.Judged = true
	pending.Context, pending.Section, pending.Answers = inputs.Architecture, inputs.RequiredSection, judgment.Answers
	return ""
}

// fail spends the crossing. The keys come back at the same level only after a
// full window of fresh changes, and the end is never judged again.
func (p *spreadPass) fail(ctx context.Context, attempt controlplane.AttemptRecord, problem string) error {
	if attempt.State == measures.StateEnded {
		// Settle first. A repeat finds the same failure on the settled attempt.
		settle := p.store.SettleApplied
		if attempt.Outcome == measures.OutcomeDone && attempt.EnvironmentError == "" {
			settle = p.store.SettleFailed
		}
		if _, err := settle(ctx, attempt.ID); err != nil {
			return err
		}
	}
	pending := p.Pending
	for _, c := range pending.Candidates {
		d := p.Dispositions[c.ID]
		d.Fail(c.Signal.Level(), p.Sequence, p.Settings, problem)
		p.Dispositions[c.ID] = d
	}
	summary := p.Summaries[pending.End]
	summary.Settled, summary.Failure = p.now(), problem
	summary.Attempt, summary.Profile = attempt.ID, attempt.Profile
	p.Summaries[pending.End] = summary
	p.Pending = nil
	return p.save(ctx, "settled:"+pending.End, fmt.Sprintf("spread review of %s failed: %s", pending.End, problem))
}

// finish applies the answers and releases the reserved keys together.
func (p *spreadPass) finish(ctx context.Context, outcomes map[string]filing.SpreadOutcome) error {
	pending := p.Pending
	attempt, err := p.store.Attempt(ctx, pending.Attempt)
	if err != nil {
		return err
	}
	reasons := make(map[string]string)
	for _, answer := range pending.Answers {
		for _, citation := range answer.Candidates {
			reasons[citation.Candidate] = answer.Reason
		}
	}
	standing := make(map[int]bool)
	for _, c := range pending.Candidates {
		outcome := outcomes[c.ID]
		d := p.Dispositions[c.ID]
		// An answer that filed nothing keeps the revisit rule of a leave, so
		// a refusal or a filing cap cannot cause a review at every end.
		d.Judge(c.Signal.Level(), p.Settings, reasons[c.ID])
		d.Correction = ""
		switch {
		case outcome.Issue != 0:
			d.Issue = outcome.Issue
			d.Correction = "window:" + pending.End + ":" + c.ID
			finding := pending.Findings[c.ID]
			p.addCorrection(d.Correction, trackedCorrection{Issue: outcome.Issue, Finding: &finding})
			standing[outcome.Issue] = true
		case outcome.State == filing.SpreadDeferred:
			// The cited coverage closed. Any fresh observation asks again.
			d.Next = spread.Level{}
		}
		p.Dispositions[c.ID] = d
	}
	summary := p.Summaries[pending.End]
	summary.Settled, summary.Answers, summary.Outcomes = p.now(), pending.Answers, maps.Clone(outcomes)
	summary.Attempt, summary.Profile = attempt.ID, attempt.Profile
	p.Summaries[pending.End] = summary
	p.Pending = nil
	return p.save(ctx, "settled:"+pending.End, fmt.Sprintf("spread review of %s settled with %d standing issues", pending.End, len(standing)))
}
