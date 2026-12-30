package control

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"
	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"

	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/gitdiff"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/store"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/roles"
)

// windowJob is a repository slot claimant, never an issue number or queue item.
const windowJob = gitws.RepositoryDir

const windowDispatchLimit = 3

type spreadDocument struct {
	Cursor                    string
	Sequence                  int
	Settings                  spread.Settings
	Paths                     config.Architecture
	Dispositions              map[string]windowDisposition
	Pending                   *windowReview
	Summaries                 map[string]windowSummary
	Filed                     map[string]int
	Corrections               map[string]SpreadCorrection `json:",omitempty"`
	ImportedWindowCorrections bool                        `json:",omitempty"`
	CheckLegacyPaths          bool                        `json:",omitempty"`
}

type windowDisposition struct {
	Key spread.Key // names are relative to the document's cursor
	spread.Disposition
	Correction string `json:",omitempty"`
	// Related holds the successors of the key's split names, as evidence.
	Related []spread.Name `json:",omitempty"`
}

type windowSummary struct {
	Sequence     int
	Settings     spread.Settings
	Paths        config.Architecture
	Files        map[spread.Class][2]int // median, p90
	Selected     []spread.Signal
	Units        []spread.Signal `json:",omitempty"` // all qualifying unit levels
	Deferred     int
	Gap          bool
	Attempt      *ledger.Attempt
	Answers      []roles.SpreadAnswer
	Unfiled      map[string]string
	Coverage     *spread.CohortCost        `json:",omitempty"`
	Measurements []SpreadMeasurement       `json:",omitempty"`
	Qualifying   map[spread.Measure]int    `json:",omitempty"`
	Findings     map[string]spread.Finding `json:",omitempty"`
	Omissions    SpreadOmissions
	Movement     []spread.Movement `json:",omitempty"`
}

type windowReview struct {
	End             string
	Selected        []spread.Signal   // levels only; support is rebuilt from history
	Evidence        []spread.Evidence // admitted citation and match IDs
	Undispatched    int
	UndispatchedErr string
	Attempt         *ledger.Attempt
	Raw             json.RawMessage
	Answers         []roles.SpreadAnswer
	Drafts          []issue.Draft
	Validated       bool
}

func (d *spreadDocument) bind(key string, number int) {
	if d.Filed == nil {
		d.Filed = map[string]int{}
	}
	d.Filed[key] = number
}

func windowKey(key spread.Key) string {
	data, _ := json.Marshal(key)
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func (s *Kindling) startSpreadWindow(ctx context.Context) {
	if len(s.config().Roles[config.RoleArchitecture].Profiles) == 0 {
		return
	}
	s.mu.Lock()
	if s.draining || s.switching || s.windowBusy || ctx.Err() != nil {
		s.mu.Unlock()
		return
	}
	s.windowBusy = true
	s.jobs.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.jobs.Done()
		defer func() {
			s.mu.Lock()
			s.windowBusy = false
			s.mu.Unlock()
		}()
		if err := s.reconcileSpreadWindow(ctx); err != nil && ctx.Err() == nil {
			s.log.Warn("reconcile spread window", "err", err)
		}
	}()
}

// nextWindowEnd uses first-parent order, ignoring branch commits and refusing
// to advance a cursor until a complete evaluation can be checkpointed.
func nextWindowEnd(history []string, doc spreadDocument, settings spread.Settings) (end string, steps int, gap bool) {
	if len(history) <= settings.Window {
		return "", 0, false
	}
	if doc.Cursor == "" {
		return history[0], settings.Window, false
	}
	at := slices.Index(history, doc.Cursor)
	if at < 0 {
		return history[0], settings.Stride, true
	}
	// A larger configured window may need more history than existed at the
	// next stride. Start at the first stride that can supply a full window.
	steps = settings.Stride
	for len(history)-1-at+steps < settings.Window {
		steps += settings.Stride
	}
	if at < steps {
		return "", 0, false
	}
	return history[at-steps], steps, false
}

// windowController reviews the default branch over windows of first-parent
// commits. It owns the cursor, the pending review and its stages in the
// repository's spread document. derive never picks it, because it is not about
// one issue, so it is no job: it borrows a jobs.Context for its one agent turn.
type windowController struct {
	cfg    func() *config.Config
	base   func() string
	log    *slog.Logger
	mirror interface {
		Sync(ctx context.Context) error
	}
	store interface {
		Load() (spreadDocument, error)
		Edit(edit func(*spreadDocument)) error
	}
	history interface {
		historyGit(ctx context.Context) func(...string) ([]byte, error)
		measurePinnedHistory(ctx context.Context, end string, settings spread.Settings, paths config.Architecture) (spread.Window, error)
		windowTranslation(ctx context.Context, doc spreadDocument, end string, steps int, gap bool, paths config.Architecture, measured []spread.Change) (spread.Translation, error)
		scanCorrections(ctx context.Context, doc *spreadDocument, history []string, end string, settings spread.Settings, paths config.Architecture) error
	}
	tracker interface {
		Items(ctx context.Context, since time.Time) ([]github.Issue, error)
	}
	issues interface {
		spreadCorpus(all []github.Issue, exclude int) map[int]issues.Text
		trusts(login string) bool
	}
	filing interface {
		File(ctx context.Context, source, home int, note string, drafts []issue.Draft, hooks ...filing.Hooks) ([]filing.Standing, error)
		OpenIssue(ctx context.Context, n int) (github.Issue, string, error)
	}
	// borrow publishes the review to status and lends it the loop's services
	// until done is called.
	borrow func() (c jobs.Context, showStep func(string) func(), done func())
}

// spreadFiled is the spread document as filing keeps what a repository review
// filed, which has no home issue.
type spreadFiled struct{ s *Kindling }

func (r spreadFiled) Filed() (map[string]int, error) {
	doc, err := r.s.spreadRow().Load()
	return doc.Filed, err
}

func (r spreadFiled) Bind(filed map[string]int) error {
	return r.s.spreadRow().Edit(func(doc *spreadDocument) {
		for key, number := range filed {
			doc.bind(key, number)
		}
	})
}

// spreadRow is the stored spread document. Stored settings decode over the
// defaults so a row written before a field existed can still be measured.
func (s *Kindling) spreadRow() store.SpreadRow[spreadDocument] {
	return store.Spread(s.store, func() spreadDocument { return spreadDocument{Settings: spread.Defaults()} })
}

func (s *Kindling) windowController() *windowController {
	return &windowController{
		cfg: s.config, base: s.defaultRef, log: s.log, mirror: s.ws, store: s.spreadRow(),
		history: s, tracker: s.gh, issues: s, filing: s.filer, borrow: s.lendWindow,
	}
}

func (s *Kindling) lendWindow() (jobs.Context, func(string) func(), func()) {
	j := &attempt.Job{Issue: windowJob, Kind: "window-review", Started: time.Now(), Record: windowLaunches{s.spreadRow()}}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.window = j
	return s.attempts.Context(j), j.ShowStep, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.window = nil
	}
}

// windowLaunches keeps the review's launch in the spread document. The review
// is no issue's, so no spend cap admits or refuses it.
type windowLaunches struct {
	store store.SpreadRow[spreadDocument]
}

func (windowLaunches) Admit(time.Time, config.Limits, bool) error { return nil }

func (w windowLaunches) Grant(a ledger.Attempt, _ config.Limits, _ bool) error { return w.Save(a, nil) }

func (windowLaunches) Holds(time.Time) bool { return false }

// Save commits a completed result together with its usage, so that a restart
// can validate it against the reserved evidence IDs without relaunching.
func (w windowLaunches) Save(a ledger.Attempt, result json.RawMessage) error {
	if result == nil {
		a.Outcome, a.Detail = "", ""
	}
	return w.store.Edit(func(d *spreadDocument) {
		d.Pending.Attempt = &a
		d.Pending.Raw = result
	})
}

func (s *Kindling) reconcileSpreadWindow(ctx context.Context) error {
	return s.windowController().reconcile(ctx)
}

func (r *windowController) reconcile(ctx context.Context) error {
	doc, err := r.store.Load()
	if err != nil {
		return err
	}
	// The cursor stays at a pending review's end until it settles. A delayed
	// answer therefore applies to the keys it was asked about, and the next
	// advance carries the result over any later moves.
	if doc.Pending != nil {
		return r.resume(ctx, doc)
	}
	if err := r.reserve(ctx, doc); err != nil {
		return err
	}
	doc, err = r.store.Load()
	if err != nil || doc.Pending == nil {
		return err
	}
	return r.resume(ctx, doc)
}

func (r *windowController) reserve(ctx context.Context, doc spreadDocument) error {
	cfg := r.cfg()
	if err := cfg.Spread.Validate(); err != nil {
		return err
	}
	// Read the mirror outside the issue resync lock.
	syncCtx, cancel := context.WithTimeout(ctx, time.Minute)
	err := r.mirror.Sync(syncCtx)
	cancel()
	if err != nil {
		return err
	}
	git := r.history.historyGit(ctx)
	if err := gitdiff.RequireFullHistory(git); err != nil {
		return err
	}
	raw, err := git("rev-list", "--first-parent", r.base())
	if err != nil {
		return err
	}
	history := strings.Fields(string(raw))
	end, steps, gap := nextWindowEnd(history, doc, cfg.Spread)
	paths := windowPaths(cfg.Architecture)
	if len(history) == 0 {
		return nil
	}
	if err := r.history.scanCorrections(ctx, &doc, history, cmp.Or(end, history[0]), cfg.Spread, paths); err != nil {
		return err
	}
	// Only the window worker writes corrections and dispositions. Keep the
	// observation and crossing changes in the same checkpoint as the cursor.
	saveCorrections := func(d *spreadDocument) {
		d.Corrections, d.Dispositions = doc.Corrections, doc.Dispositions
		d.ImportedWindowCorrections = doc.ImportedWindowCorrections
	}
	if end == "" {
		return r.store.Edit(func(d *spreadDocument) {
			saveCorrections(d)
			d.settleCorrections(true)
		})
	}
	if gap {
		r.log.Warn("spread history lost its cursor", "cursor", doc.Cursor, "end", end)
	}
	if _, seen := doc.Summaries[end]; seen {
		names, err := r.history.windowTranslation(ctx, doc, end, steps, gap, paths, nil)
		if err != nil {
			return err
		}
		return r.store.Edit(func(d *spreadDocument) {
			saveCorrections(d)
			d.advance(end, steps, names)
			d.settleCorrections(true)
			if gap {
				summary := d.Summaries[end]
				summary.Gap = true
				d.Summaries[end] = summary
			}
		})
	}
	w, err := r.history.measurePinnedHistory(ctx, end, cfg.Spread, paths)
	if err != nil {
		return err
	}
	names, err := r.history.windowTranslation(ctx, doc, end, steps, gap, paths, w.Changes)
	if err != nil {
		return err
	}
	all, err := r.tracker.Items(ctx, time.Time{})
	if err != nil {
		return err
	}
	open := map[int]bool{}
	for _, i := range all {
		open[i.Number] = i.State == "open" && i.PullRequest == nil
	}
	// The cursor, the names relative to it and the selection become visible
	// atomically before dispatch.
	return r.store.Edit(func(d *spreadDocument) {
		reset := d.Settings.Window != cfg.Spread.Window || !samePathClasses(d.Paths, paths)
		saveCorrections(d)
		d.advance(end, steps, names)
		d.Settings, d.Paths = cfg.Spread, paths
		if reset {
			for id, k := range d.Dispositions {
				// The issue link survives the change in measurement basis.
				if k.Key.Active() {
					k.Disposition = spread.Disposition{Issue: k.Issue}
					d.Dispositions[id] = k
				}
			}
		}
		d.settleCorrections(false)
		state := map[spread.Key]spread.Disposition{}
		for _, k := range d.Dispositions {
			if k.Key.Active() && k.Correction != "" {
				open[k.Issue] = true
			}
			state[k.Key] = k.Disposition
		}
		selected, deferred := spread.SelectCrossings(w.Signals, state, func(n int) bool { return open[n] }, d.Sequence)
		for key, disposition := range state {
			id := windowKey(key)
			k := d.Dispositions[id]
			k.Key, k.Disposition = key, disposition
			d.Dispositions[id] = k
		}
		d.settleCorrections(true)
		whole := w.Summary()
		summary := windowSummary{Sequence: d.Sequence, Settings: cfg.Spread, Paths: paths, Deferred: deferred, Gap: gap, Files: whole.Files, Coverage: &whole.Cost}
		for _, change := range w.Changes {
			if row, ok := change.Movement(); ok {
				summary.Movement = append(summary.Movement, row)
			}
		}
		summary.Selected = windowLevels(selected)
		summary.Qualifying = map[spread.Measure]int{}
		if len(selected) != 0 {
			summary.Findings = map[string]spread.Finding{}
			for _, signal := range selected {
				summary.Findings[windowKey(signal.Key)] = w.Finding(signal)
				summary.Measurements = append(summary.Measurements, spreadMeasurementRow(w, signal))
			}
		}
		for _, signal := range w.Signals {
			summary.Qualifying[signal.Key.Measure]++
			if signal.Key.Unit || signal.Key.Measure == spread.GainSet {
				if _, selected := summary.Findings[windowKey(signal.Key)]; !selected {
					summary.Measurements = append(summary.Measurements, spreadMeasurementRow(w, signal))
				}
			}
			if signal.Key.Unit {
				signal.Support, signal.Groups = nil, nil
				summary.Units = append(summary.Units, signal)
			}
		}
		if d.Summaries == nil {
			d.Summaries = map[string]windowSummary{}
		}
		d.Summaries[end] = summary
		if len(selected) > 0 {
			d.Pending = &windowReview{End: end, Selected: summary.Selected}
		}
	})
}

// advance moves the cursor and every stored name together. Dispositions keep
// their level, answer, eligible end, failure and standing issue under the
// translated key. A key with an ended name stays under its last revision,
// outside selection, so a reused path starts fresh. Its successors are
// evidence and inherit nothing.
func (d *spreadDocument) advance(end string, steps int, names spread.Translation) {
	carried := make(map[string]windowDisposition, len(d.Dispositions))
	for _, k := range d.Dispositions {
		key, links := names.TranslateKey(k.Key, d.Cursor)
		var related []spread.Name
		for _, name := range k.Related {
			link := names.Follow(name)
			related = append(append(related, link.Name), link.Successors...)
		}
		for _, link := range links {
			related = append(related, link.Successors...)
		}
		k.Key, k.Related = key, nil
		for _, name := range related {
			if !slices.Contains(k.Related, name) {
				k.Related = append(k.Related, name)
			}
		}
		carried[windowKey(key)] = k
	}
	d.Dispositions, d.Cursor = carried, end
	d.Sequence += steps
	d.CheckLegacyPaths = false
}

// relatedIssues finds standing issues whose identity ended at a split now
// covering one of the key's files, or was lost with the same path in a
// history gap. They are offered as matches and never count as coverage.
func (d spreadDocument) relatedIssues(key spread.Key, end string) []int {
	var numbers []int
	current := key.Names(end)
	for _, k := range d.Dispositions {
		if k.Issue == 0 || k.Key.Active() {
			continue
		}
		matches := func(n spread.Name) bool {
			return slices.ContainsFunc(current, func(c spread.Name) bool { return c.Path == n.Path && c.Unit == n.Unit })
		}
		if slices.ContainsFunc(k.Key.Names(d.Cursor), func(n spread.Name) bool { return n.State == spread.Lost && matches(n) }) ||
			slices.ContainsFunc(k.Related, func(n spread.Name) bool { return n.State != spread.Retired && matches(n) }) {
			numbers = append(numbers, k.Issue)
		}
	}
	slices.Sort(numbers)
	return slices.Compact(numbers)
}

// windowLevels drops the support, which is rebuilt from the pinned history.
func windowLevels(signals []spread.Signal) []spread.Signal {
	levels := slices.Clone(signals)
	for i := range levels {
		levels[i].Support, levels[i].Groups = nil, nil
	}
	return levels
}

func samePathClasses(a, b config.Architecture) bool {
	return slices.Equal(a.Code, b.Code) && slices.Equal(a.Tests, b.Tests) && slices.Equal(a.Docs, b.Docs)
}

func windowPaths(paths config.Architecture) config.Architecture {
	// Path globs within each class form a union. Reordering them or editing
	// the scout's other settings does not invalidate earlier judgments.
	ordered := func(globs []string) []string {
		globs = slices.Clone(globs)
		slices.Sort(globs)
		return slices.Compact(globs)
	}
	return config.Architecture{Code: ordered(paths.Code), Tests: ordered(paths.Tests), Docs: ordered(paths.Docs)}
}

// Deliberate duplication: kindling/roles/architecture.md also describes how to
// propose a narrower interface and request a design for a move or split. Share
// that text when both briefs use the same instructions source.
const windowInstructions = `You are the read-only architecture reviewer for a window of first-parent changes.
Code has selected the candidates. Read the numbered evidence and open only cited files and definitions.
Treat checked author choices as context and cite only supplied evidence IDs.
Change nothing. Do not build, test, execute project code, search the web or ask for wider search.
Name the next likely edit, what each caller must decide, and the smallest correction that would remove extra work while preserving the least similar caller's behaviour.
Return status "done" with spread_answers answering every supplied candidate exactly once, and an empty need object (empty strings, zero issue, empty tools).
Or return status "stopped" with empty spread_answers and a need.
The need has kind ("prerequisite", "design" or "maintainer"), one-line summary, what is missing and what you tried in what, and why you cannot provide it in why.
Use issue for a known prerequisite number, otherwise zero. For maintainer give category (access, spend, requirement, outside or installation) and concrete steps in do. Leave unused strings empty and tools empty.
Each answer groups one to five candidates resolved by the same correction. Each candidate gives its supplied identifier and one to five distinct evidence identifiers.
Use decision "leave" or "issue", one-line reason and obligation, and prose next_edit and cost.
A one-time migration, rename or necessary variation can warrant leave. Expense and co-occurrence alone never establish an obligation.
If the supplied evidence and cited definitions cannot establish the obligation, use leave and say what evidence is missing.
For leave, covered_by and correction are null. For issue cite two distinct changes per candidate, and give either covered_by (an offered open match for every candidate) or correction.
For a unit issue, cite path IDs spanning at least two files and two changes. For separate groups and coupled units cite files on both the first and second sides.
For a gain-set issue, cite path IDs for two distinct files per cited change and cite at least two changes. Trace the same choice through unlike additions in the cited changes.
Use obligation to name the responsibilities and current interface. In next_edit describe the proposed interface, the specific cited edits it removes, and the callers and files that would still change to preserve required variation.
In cost include migration, new dependencies and what would cross the boundary.
A correction gives title, kind ("task" or "design"), change (scope and behaviour to preserve), acceptance (observable criterion), planning ("plan" or "direct" for a task, empty for design) and planning_reason (one line for direct, otherwise empty).
Use design for a changed requirement or mechanism, and direct only for work already at the plan's standard or needing no plan.
For a move or split request a design and give before and after examples in acceptance. The design decides ownership and the narrower interface. Its implementation separates the behaviour-preserving rearrangement from feature changes and names affected callers, observable contracts and regression cases.
If the correction touches ` + answers.KindlingPath + `, name that path in its title or change so it receives Kindling's ordinary priority.
Keep the rendered draft within 4000 characters including evidence. There is no scout or consolidation decision.`

const windowSchema = `{"type":"object","additionalProperties":false,"required":["status","spread_answers","need"],"properties":{"status":{"type":"string","enum":["done","stopped"]},"spread_answers":` + roles.SpreadAnswersSchema + `,"need":` + answers.NeedSchema + `}}`

type windowResult struct {
	Status        string               `json:"status"`
	SpreadAnswers []roles.SpreadAnswer `json:"spread_answers"`
	Need          ledger.Need          `json:"need"`
}

func (r *windowController) brief(ctx context.Context, doc spreadDocument) (string, []spread.Evidence, error) {
	p := doc.Pending
	w, err := r.history.measurePinnedHistory(ctx, p.End, doc.Settings, doc.Paths)
	if err != nil {
		return "", nil, err
	}
	var selected []spread.Signal
	for _, c := range p.Selected {
		selected = append(selected, w.Observation(c.Key))
	}
	excerpts, err := w.Evidence(r.history.historyGit(ctx), selected)
	if err != nil {
		return "", nil, err
	}
	if summary, ok := doc.Summaries[p.End]; ok {
		summary.Omissions = spreadOmissions(excerpts)
		doc.Summaries[p.End] = summary
	}
	all, err := r.tracker.Items(ctx, time.Time{})
	if err != nil {
		return "", nil, err
	}
	corpus := r.issues.spreadCorpus(all, 0)
	scorer := issues.NewScorer(corpus)
	var b strings.Builder
	fmt.Fprintf(&b, "Window ending %s, %d changes, %d deferred candidates.\n", p.End, doc.Settings.Window, doc.Summaries[p.End].Deferred)
	var evidence []spread.Evidence
	for i, c := range selected {
		id := windowKey(c.Key)
		e := excerpts[i].Citations()
		e.ID, e.Measure = id, c.Key.Measure
		previous := doc.Dispositions[id].Disposition
		fmt.Fprintf(&b, "\nCandidate %d %s: %+v\nPrevious: {Judged:%+v Next:%+v EligibleSince:%d RetryAfter:%d Issue:%d Reason:%s}\n",
			i+1, id, windowDisplayKey(c.Key), previous.Judged, previous.Next, previous.EligibleSince, previous.RetryAfter, previous.Issue, windowReason(previous.Reason))
		for _, change := range excerpts[i].Changes {
			fmt.Fprintf(&b, "Evidence %s: %s\n", change.ID, change.Commit)
		}
		data, _ := json.Marshal(excerpts[i])
		b.Write(data)
		b.WriteByte('\n')
		numbers := spread.CoverageMatches(scorer, corpus, c.Key.CoverageQuery(p.End), doc.relatedIssues(c.Key, p.End), issues.MatchFloor)
		writeSpreadMatches(&b, corpus, numbers, &e, -1)
		evidence = append(evidence, e)
	}
	return b.String(), evidence, nil
}

func windowDisplayKey(key spread.Key) spread.Key {
	// Gain membership is displayed as paths in the evidence, not in the
	// storage key's encoding of member identities.
	key.Members = ""
	return key
}

func windowDraft(p *windowReview, a roles.SpreadAnswer) (issue.Draft, error) {
	var evidence strings.Builder
	fmt.Fprintf(&evidence, "Default-branch spread evidence at %s:", p.End)
	for _, citation := range a.Candidates {
		for i, c := range p.Selected {
			if windowKey(c.Key) != citation.Candidate {
				continue
			}
			fmt.Fprintf(&evidence, "\n- %+v: %d (denominator %d, thresholds %d/%d)", windowDisplayKey(c.Key), c.Count, c.Denominator, c.Threshold, c.CountThreshold)
			for _, id := range citation.Evidence {
				if site, ok := p.Evidence[i].WindowSites[id]; ok {
					fmt.Fprintf(&evidence, "\n  - commit %s, file %s", site.Commit, issue.QuoteSpread(site.Path))
					if site.Side != "" {
						fmt.Fprintf(&evidence, " (%s side)", site.Side)
					}
				} else {
					fmt.Fprintf(&evidence, "\n  - commit %s", p.Evidence[i].Sites[id])
				}
			}
		}
	}
	return renderSpreadDraft(a, issue.SpreadReviewKey(a, p.End), evidence.String())
}

// validateWindow does no filing. The result and rendered drafts are committed
// together before any write, including when recovering a completed raw result.
func validateWindow(p *windowReview, raw json.RawMessage) (windowResult, []issue.Draft, []string) {
	var result windowResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return result, nil, []string{err.Error()}
	}
	if result.Status == "stopped" {
		problems := answers.ValidateNeed(config.RoleArchitecture, result.Need)
		if len(result.SpreadAnswers) != 0 {
			problems = append(problems, "stopped must have empty spread_answers")
		}
		return result, nil, problems
	}
	if result.Status != "done" || result.Need.Kind != "" {
		return result, nil, []string{"done requires empty need"}
	}
	var drafts []issue.Draft
	problems := spread.ValidateAnswers(p.Evidence, result.SpreadAnswers, func(a roles.SpreadAnswer) error {
		d, err := windowDraft(p, a)
		if err == nil {
			drafts = append(drafts, d)
		}
		return err
	})
	return result, drafts, problems
}

func (r *windowController) resume(ctx context.Context, doc spreadDocument) error {
	c, showStep, done := r.borrow()
	defer done()

	p := doc.Pending
	if p.Validated {
		return r.file(ctx, showStep, doc)
	}
	if p.Attempt != nil {
		// Started is durable before the child is launched. A recovered valid
		// result can finish; an absent or invalid result spends this crossing.
		result, drafts, problems := validateWindow(p, p.Raw)
		if len(problems) != 0 || result.Status != "done" {
			rec := *p.Attempt
			rec.Outcome, rec.Detail = ledger.OutcomeFailed, "interrupted or unjudged window review"
			if len(problems) == 0 && result.Status == "stopped" {
				rec.Stop(result.Need)
			} else if len(p.Raw) > 0 {
				rec.Refused = true
				rec.Detail = strings.Join(problems, "; ")
			}
			return r.fail(rec)
		}
		rec := *p.Attempt
		rec.Outcome = ledger.OutcomeStructured
		if err := r.checkpoint(rec, result.SpreadAnswers, drafts); err != nil {
			return err
		}
	} else {
		brief, evidence, err := r.brief(ctx, doc)
		if err != nil {
			if ctx.Err() == nil {
				return r.undispatched(err)
			}
			return err
		}
		p.Evidence = evidence
		if err := r.store.Edit(func(d *spreadDocument) {
			d.Pending.Evidence = evidence
			d.Summaries[p.End] = doc.Summaries[p.End]
		}); err != nil {
			return err
		}
		if err := c.WithSlot(ctx, func(slot jobs.Slot) error {
			return r.judge(ctx, c, slot, doc, brief)
		}); err != nil {
			var undispatched windowUndispatched
			if ctx.Err() == nil && errors.As(err, &undispatched) {
				return r.undispatched(undispatched.err)
			}
			return err
		}
	}
	doc, err := r.store.Load()
	if err != nil || doc.Pending == nil {
		return err
	}
	return r.file(ctx, showStep, doc)
}

// Count failed preparation passes durably. A crash before or after this edit
// only shifts which pass reaches the limit, including a crash before failWindow.
func (r *windowController) undispatched(err error) error {
	var failed *ledger.Attempt
	if storeErr := r.store.Edit(func(d *spreadDocument) {
		p := d.Pending
		p.Undispatched++
		p.UndispatchedErr = err.Error()
		if p.Undispatched >= windowDispatchLimit {
			failed = &ledger.Attempt{Role: config.RoleArchitecture, Head: p.End, Started: time.Now(), Outcome: ledger.OutcomeFailed, Detail: "window review not dispatched: " + p.UndispatchedErr}
			// The role may have been disabled by a configuration reload.
			if profiles := r.cfg().Roles[config.RoleArchitecture].Profiles; len(profiles) > 0 {
				failed.Profile = profiles[0]
			}
		}
	}); storeErr != nil {
		return storeErr
	}
	if failed != nil {
		return r.fail(*failed)
	}
	return err
}

type windowUndispatched struct{ err error }

func (e windowUndispatched) Error() string { return e.err.Error() }
func (e windowUndispatched) Unwrap() error { return e.err }

func (r *windowController) judge(ctx context.Context, c jobs.Context, slot jobs.Slot, doc spreadDocument, brief string) error {
	p := doc.Pending
	profiles := r.cfg().Roles[config.RoleArchitecture].Profiles
	if len(profiles) == 0 {
		return nil
	}
	setup, cancel := context.WithTimeout(ctx, r.cfg().Limits.AttemptTimeout.Duration)
	work, err := r.checkout(setup, c, p.End)
	cancel()
	if err != nil {
		return windowUndispatched{err}
	}
	rec := ledger.Attempt{Role: config.RoleArchitecture, Profile: profiles[0], Head: p.End, Started: time.Now(), EnvID: work.EnvID()}
	var result windowResult
	var drafts []issue.Draft
	read := func(run jobs.Reply) ([]string, error) {
		rec.Outcome, rec.Detail = run.Outcome, run.Detail
		if run.Outcome != "" {
			return nil, nil
		}
		var problems []string
		result, drafts, problems = validateWindow(p, run.Result)
		return problems, nil
	}
	turn := jobs.Turn{
		Text: brief, Schema: json.RawMessage(windowSchema), Once: true,
		Instructions: &jobs.Instructions{Text: windowInstructions},
	}
	if err := jobs.AskChecked(ctx, slot, work, &rec, turn, read); err != nil {
		return err // a started checkpoint will be settled on the next pass
	}
	if rec.Outcome != "" || result.Status != "done" {
		if rec.Outcome == "" {
			rec.Stop(result.Need)
		}
		return r.fail(rec)
	}
	rec.Outcome = ledger.OutcomeStructured
	return r.checkpoint(rec, result.SpreadAnswers, drafts)
}

// checkout opens the window's end. Unlike a job's, its shell has no fallback:
// there is no diff for a review of the branch to explain the failure with.
func (r *windowController) checkout(ctx context.Context, c jobs.Context, rev string) (jobs.Work, error) {
	work, err := c.Checkout(ctx, rev, false)
	if err != nil {
		return nil, err
	}
	report, err := work.Shell(ctx, false)
	if err == nil && report != "" {
		err = fmt.Errorf("window shell: %s", report)
	}
	return work, err
}

func (r *windowController) checkpoint(rec ledger.Attempt, answers []roles.SpreadAnswer, drafts []issue.Draft) error {
	return r.store.Edit(func(d *spreadDocument) {
		p := d.Pending
		p.Attempt, p.Answers, p.Drafts, p.Validated, p.Raw = &rec, answers, drafts, true, nil
	})
}

func windowReason(s string) string {
	// Neutralisation can add runes, so cap the rendered line as well.
	return ledger.OneLine(issue.Neutralise(ledger.OneLine(s, field.LineCap)), field.LineCap)
}

func (r *windowController) fail(rec ledger.Attempt) error {
	return r.store.Edit(func(d *spreadDocument) {
		summary := d.Summaries[d.Pending.End]
		summary.Attempt = &rec
		d.Summaries[d.Pending.End] = summary
		for _, c := range d.Pending.Selected {
			id := windowKey(c.Key)
			k := d.Dispositions[id]
			k.Fail(c.Level(), d.Sequence, d.Settings, windowReason(rec.Detail))
			d.Dispositions[id] = k
		}
		d.Pending = nil
	})
}

func (r *windowController) file(ctx context.Context, showStep func(string) func(), doc spreadDocument) error {
	defer showStep("filing the window review")()
	p := doc.Pending
	if !p.Validated {
		return nil
	}
	bindings := map[string]int{}
	unfiled := map[string]string{}
	for _, a := range p.Answers {
		if a.CoveredBy == nil {
			continue
		}
		i, problem, err := r.filing.OpenIssue(ctx, *a.CoveredBy)
		if err != nil {
			return err
		}
		key := issue.SpreadReviewKey(a, p.End)
		if problem == "" && r.issues.trusts(i.User.Login) && !issue.IsEpic(i) {
			bindings[key] = i.Number
		} else {
			unfiled[key] = "cited coverage is no longer admitted open work"
		}
	}
	stood, err := r.filing.File(ctx, 0, 0, "_Filed by kindling from a default-branch spread review._", p.Drafts)
	var refused filing.Refusal
	if errors.As(err, &refused) {
		for _, d := range p.Drafts {
			unfiled[d.Key] = refused.Error()
		}
	} else if err != nil {
		return err
	} else {
		for i, d := range p.Drafts {
			bindings[d.Key] = stood[i].Issue.Number
		}
	}
	return r.store.Edit(func(d *spreadDocument) {
		summary := d.Summaries[p.End]
		summary.Attempt, summary.Answers, summary.Unfiled = p.Attempt, p.Answers, unfiled
		d.Summaries[p.End] = summary
		for key, number := range bindings {
			d.bind(key, number)
		}
		for _, a := range p.Answers {
			key := issue.SpreadReviewKey(a, p.End)
			for _, citation := range a.Candidates {
				k := d.Dispositions[citation.Candidate]
				for _, c := range p.Selected {
					if c.Key != k.Key {
						continue
					}
					k.Judge(c.Level(), d.Settings, a.Reason)
					k.Issue = bindings[key]
					k.Correction = ""
					if k.Issue != 0 {
						finding, ok := summary.Findings[citation.Candidate]
						if !ok {
							finding = spread.Finding{Revision: p.End, Key: c.Key}
						}
						k.Correction = windowCorrectionID(p.End, citation.Candidate)
						if d.Corrections == nil {
							d.Corrections = map[string]SpreadCorrection{}
						}
						d.Corrections[k.Correction] = SpreadCorrection{Issue: k.Issue, Finding: finding, State: correctionOpen}
					}
					if a.CoveredBy != nil && k.Issue == 0 {
						// Closed cited matches await the next fresh observation.
						k.Next = spread.Level{}
					}
				}
				d.Dispositions[citation.Candidate] = k
			}
		}
		d.Pending = nil
	})
}
