package control

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/sandbox"
)

// groomResult is what the groomer returns.
type groomResult struct {
	Drafts  []groomDraft `json:"drafts"`
	Notes   []groomNote  `json:"notes"`
	Summary string       `json:"summary"`
}

type groomDraft struct {
	Title     string   `json:"title"`
	Body      string   `json:"body"`
	Kind      string   `json:"kind"`
	Areas     []string `json:"areas"`
	After     []int    `json:"after"`      // one-based positions of earlier drafts it waits on
	BlockedBy []int    `json:"blocked_by"` // open issues it waits on
	Blocks    []int    `json:"blocks"`     // open issues that wait on it
}

type groomNote struct {
	Issue int    `json:"issue"`
	Body  string `json:"body"`
}

const (
	draftTask   = "task"
	draftDesign = "design"
	draftSpike  = "spike"

	labelTask  = "kind/task"
	labelSpike = "kind/spike"
)

// The sizes of Line and Prose in docs/design/delivery.md.
const (
	maxLine  = 120
	maxProse = 4000
)

var bodyHeadings = []string{"**Done when:**", "**Design:**", "**Depends on:**"}

// groomRef is what the ledger holds of an accepted result: the result itself is
// in this many marker comments on the groom issue, keyed by the attempt's start.
type groomRef struct {
	Parts  int    `json:"parts"`
	Digest string `json:"sha256"`
}

type partKey struct {
	Started time.Time `json:"started"`
	Index   int       `json:"index"`
}

type groomPart struct {
	Started time.Time `json:"started"`
	Index   int       `json:"index"`
	Count   int       `json:"count"`
	Data    []byte    `json:"data"`
}

// partSize keeps a part, base64 encoded twice, within GitHub's 65,536
// characters for a comment.
const partSize = 30000

type noteKey struct {
	For   int `json:"for"`
	Index int `json:"index"`
}

var (
	designLineRE  = regexp.MustCompile(`(?m)^\*\*Design:\*\*(.*)$`)
	designValueRE = regexp.MustCompile("^(?:`([^\\s`()\\[\\],]+)`|\\[[^\\]]*\\]\\(([^\\s`()\\[\\],]+)\\)|([^\\s`()\\[\\],]+))\\.?$")
)

// designRef returns the one design a groom issue names: the path of a file under
// docs/design/ and the reference as written, with any section fragment.
func designRef(body string) (file, ref string, err error) {
	lines := designLineRE.FindAllStringSubmatch(body, -1)
	if len(lines) != 1 {
		return "", "", fmt.Errorf("the issue must have exactly one **Design:** line; it has %d", len(lines))
	}
	value := strings.TrimSpace(lines[0][1])
	m := designValueRE.FindStringSubmatch(value)
	if m == nil {
		return "", "", fmt.Errorf("the **Design:** line must name one design file, not %q", value)
	}
	ref = m[1] + m[2] + m[3]
	if m[3] != "" {
		ref = strings.TrimSuffix(ref, ".")
	}
	file, _, _ = strings.Cut(ref, "#")
	if path.Clean(file) != file || !strings.HasPrefix(file, "docs/design/") || path.Ext(file) != ".md" || strings.ContainsFunc(file, unicode.IsControl) {
		return "", "", fmt.Errorf("%q is not a Markdown file under docs/design/", ref)
	}
	return file, ref, nil
}

// groomAttempt keeps the last candidate and its usage when a tracker read
// prevents validation. Before acceptance it has no filing effects.
type groomAttempt struct {
	rec       Attempt
	work      string
	env       sandbox.Env
	brief     string
	files     map[string]string
	candidate json.RawMessage
	repaired  bool
}

// groomJob runs the groomer on the design the issue names, with one repair turn
// for a result that is not valid, and saves an accepted result on the issue.
// Nothing is filed before the whole result has been accepted.
func (s *Kindling) groomJob(ctx context.Context, o observed) error {
	n := o.issue.Number
	s.mu.Lock()
	pending := s.groomPending[n]
	delete(s.groomPending, n)
	s.mu.Unlock()
	if pending != nil {
		return s.groomTurns(ctx, n, pending)
	}

	refuse := func(err error) error {
		return s.handOver(ctx, o, fixedStatement(causeGroom, err.Error()))
	}
	file, ref, err := designRef(o.issue.Body)
	if err != nil {
		return refuse(err)
	}
	profile := escalate(o.ledger, config.RoleGroomer, s.cfg.Roles[config.RoleGroomer].Profiles)
	started := time.Now()
	work, env, _, err := s.readOnlyCheckout(ctx, n, "origin/"+s.defaultBranch)
	if err != nil {
		return err
	}
	// Look in the commit so neither untracked files nor symlinks can supply
	// the design, even when a symlink is in a parent directory.
	entry, err := s.ws.git(ctx, work, nil, "--literal-pathspecs", "ls-tree", "--full-tree", "HEAD", "--", file)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(entry, "100644 blob ") && !strings.HasPrefix(entry, "100755 blob ") {
		return refuse(fmt.Errorf("the design %s is not a regular file on the default branch", file))
	}
	// The sandbox cannot read the worktree's git directory, so the history is
	// exported for the groomer to search.
	history, err := s.ws.git(ctx, work, nil, "log", "--format=%ncommit %H%n%n%B", "--name-only", "HEAD")
	if err != nil {
		return err
	}
	files := map[string]string{"commits.txt": history + "\n"}
	text, err := s.issueText(ctx, o)
	if err != nil {
		return err
	}
	brief := fmt.Sprintf(`%s
# Task

Groom the design %s. /work holds the default branch, read-only, and
/launch/commits.txt its history: each commit's ID, message and changed paths.
This is issue #%d; never name it in the result. Return at most %d drafts.
`, text, "`"+ref+"`", n, s.cfg.Limits.GroomDrafts)

	return s.groomTurns(ctx, n, &groomAttempt{
		rec:  Attempt{Role: config.RoleGroomer, Profile: profile, EnvID: env.ID, Started: started},
		work: work, env: env, brief: brief, files: files,
	})
}

func (s *Kindling) groomTurns(ctx context.Context, n int, a *groomAttempt) error {
	rec := &a.rec
	fail := func(err error) error {
		if ctx.Err() != nil {
			return err
		}
		rec.Outcome, rec.Detail = outcomeFailed, err.Error()
		return errors.Join(err, s.appendAttempt(ctx, n, *rec))
	}
	runTurn := func(brief, resume string) (agentRun, error) {
		run, err := s.runAgent(ctx, n, rec.Role, rec.Profile, a.env, a.work, brief, resume, rec.SessionUsage, a.files)
		rec.Session, rec.SessionUsage = run.session, run.usage
		rec.Cost += run.cost
		rec.OtherModels = append(rec.OtherModels, run.other...)
		return run, err
	}
	if a.candidate == nil {
		run, err := runTurn(a.brief, "")
		if err != nil {
			return err
		}
		if run.outcome != "" {
			rec.Outcome, rec.Detail = run.outcome, run.detail
			return s.appendAttempt(ctx, n, *rec)
		}
		a.candidate = run.result
	}
	for {
		result, problems, err := s.validateGroom(ctx, n, a.candidate)
		if err != nil {
			// Reference validation is a tracker read. Retry it at the next
			// poll with the same candidate and accounting, even on the last attempt.
			s.mu.Lock()
			s.groomPending[n] = a
			s.mu.Unlock()
			return err
		}
		if len(problems) == 0 {
			ref, err := s.saveGroom(ctx, n, rec.Started, result)
			if err != nil {
				return fail(err)
			}
			rec.Outcome, rec.Groom = outcomeDrafted, &ref
			rec.Detail = fmt.Sprintf("%d drafts, %d notes", len(result.Drafts), len(result.Notes))
			return s.appendAttempt(ctx, n, *rec)
		}
		if a.repaired {
			rec.Outcome, rec.Detail = outcomeFailed, "invalid result: "+oneLine(strings.Join(problems, "; "), 1000)
			return s.appendAttempt(ctx, n, *rec)
		}
		a.repaired = true
		fix := "The result is not valid:\n\n- " + strings.Join(problems, "\n- ") + "\n\nReturn the whole corrected result."
		var run agentRun
		if rec.Session != "" && s.canResume(rec.Profile) {
			run, err = runTurn(fix, rec.Session)
		}
		// A resume may fail before the harness produces any result or usage,
		// even when the adapter supports continuing sessions.
		if ctx.Err() == nil && run.result == nil && len(run.usage) == 0 && run.outcome != outcomeTimeout {
			rec.SessionUsage = nil
			run, err = runTurn(a.brief+"\n## Previous turn\n\n"+fix+"\n", "")
		}
		if err != nil {
			return fail(err)
		}
		if run.outcome != "" {
			rec.Outcome, rec.Detail = run.outcome, run.detail
			return s.appendAttempt(ctx, n, *rec)
		}
		a.candidate = run.result
	}
}

// validateGroom decodes a result for groom issue source and returns what is
// wrong with it. An error means a reference could not be checked.
func (s *Kindling) validateGroom(ctx context.Context, source int, raw json.RawMessage) (groomResult, []string, error) {
	var r groomResult
	if err := json.Unmarshal(raw, &r); err != nil {
		return r, []string{"the result does not match the schema: " + err.Error()}, nil
	}
	var problems []string
	bad := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	if r.Drafts == nil || r.Notes == nil {
		bad("drafts and notes are required, empty when there are none")
	}
	if len(r.Drafts) > s.cfg.Limits.GroomDrafts {
		bad("%d drafts; the limit is %d", len(r.Drafts), s.cfg.Limits.GroomDrafts)
		return r, problems, nil
	}
	checkProse(bad, "summary", r.Summary)

	refs := map[int]string{} // the problem with each external reference, or ""
	external := func(what string, n int) error {
		switch {
		case n <= 0:
			bad("%s: %d is not an issue number", what, n)
			return nil
		case n == source:
			bad("%s: #%d is the groom issue itself", what, n)
			return nil
		}
		problem, read := refs[n]
		if !read {
			var err error
			if _, problem, err = s.openIssueByNumber(ctx, n); err != nil {
				return err
			}
			refs[n] = problem
		}
		if problem != "" {
			bad("%s: %s", what, problem)
		}
		return nil
	}

	for k, d := range r.Drafts {
		what := fmt.Sprintf("draft %d", k+1)
		if strings.TrimSpace(d.Title) == "" || utf8.RuneCountInString(d.Title) > maxLine || strings.ContainsFunc(d.Title, unicode.IsControl) {
			bad("%s: title must be one line of 1 to %d characters", what, maxLine)
		}
		checkProse(bad, what+": body", d.Body)
		checkBody(bad, what, d.Body)
		if d.Kind != draftTask && d.Kind != draftDesign && d.Kind != draftSpike {
			bad("%s: kind %q is not task, design or spike", what, d.Kind)
		}
		if d.Areas == nil || d.After == nil || d.BlockedBy == nil || d.Blocks == nil {
			bad("%s: areas, after, blocked_by and blocks are required, empty when there are none", what)
		}
		for _, a := range d.Areas {
			name, ok := strings.CutPrefix(a, "area/")
			if !ok || name == "" || utf8.RuneCountInString(a) > maxLine || strings.ContainsFunc(a, unicode.IsControl) || strings.Contains(a, ",") {
				bad("%s: %q is not an area/* label", what, a)
			}
		}
		for _, a := range d.After {
			if a < 1 || a > k {
				bad("%s: after must name earlier drafts by position, not %d", what, a)
			}
		}
		for _, n := range slices.Concat(d.BlockedBy, d.Blocks) {
			if err := external(what, n); err != nil {
				return r, nil, err
			}
		}
	}
	noted := map[int]bool{}
	for k, note := range r.Notes {
		what := fmt.Sprintf("note %d", k+1)
		checkProse(bad, what+": body", note.Body)
		if noted[note.Issue] {
			bad("%s: #%d already has a note", what, note.Issue)
		}
		noted[note.Issue] = true
		if err := external(what, note.Issue); err != nil {
			return r, nil, err
		}
	}
	return r, problems, nil
}

func checkProse(bad func(string, ...any), what, text string) {
	control := func(c rune) bool { return unicode.IsControl(c) && c != '\n' && c != '\t' }
	if strings.TrimSpace(text) == "" || utf8.RuneCountInString(text) > maxProse || strings.ContainsFunc(text, control) {
		bad("%s must be 1 to %d characters with no control characters but newline and tab", what, maxProse)
	}
}

// checkBody requires what and why, then each heading of this repository's issue
// form with content under it.
func checkBody(bad func(string, ...any), what, body string) {
	var starts []int
	for _, h := range bodyHeadings {
		at := strings.Index("\n"+body, "\n"+h)
		if at < 0 {
			bad("%s: body lacks a line starting %s", what, h)
			return
		}
		starts = append(starts, at)
	}
	if strings.TrimSpace(body[:slices.Min(starts)]) == "" {
		bad("%s: body does not begin with what and why", what)
	}
	for k, h := range bodyHeadings {
		end := len(body)
		for _, other := range starts {
			if other > starts[k] {
				end = min(end, other)
			}
		}
		if strings.TrimSpace(body[starts[k]+len(h):end]) == "" {
			bad("%s: nothing follows %s", what, h)
		}
	}
}

// saveGroom writes the result to the groom issue in parts and returns its reference.
// Each part is upserted under its key, so a repeat adds none. The ledger entry
// written afterwards is what makes the result accepted.
func (s *Kindling) saveGroom(ctx context.Context, n int, started time.Time, r groomResult) (groomRef, error) {
	data, err := json.Marshal(r)
	if err != nil {
		return groomRef{}, err
	}
	count := (len(data) + partSize - 1) / partSize
	for k := range count {
		key, err := encodeMarker(kindPartKey, partKey{Started: started, Index: k + 1})
		if err != nil {
			return groomRef{}, err
		}
		marker, err := encodeMarker(kindPart, groomPart{
			Started: started, Index: k + 1, Count: count,
			Data: data[k*partSize : min((k+1)*partSize, len(data))],
		})
		if err != nil {
			return groomRef{}, err
		}
		body := fmt.Sprintf("**Kindling grooming result**, part %d of %d. Kindling files from it.\n\n%s\n%s\n", k+1, count, key, marker)
		if err := s.gh.UpsertComment(ctx, n, s.self, key, body); err != nil {
			return groomRef{}, err
		}
	}
	return groomRef{Parts: count, Digest: fmt.Sprintf("%x", sha256.Sum256(data))}, nil
}

// loadGroom verifies the saved bytes before decoding the accepted result.
func (s *Kindling) loadGroom(comments []github.Comment, a Attempt) (groomResult, error) {
	var r groomResult
	found, err := findMarkers[groomPart](comments, s.self, kindPart)
	if err != nil {
		return r, refusal("the saved grooming result cannot be read: " + err.Error())
	}
	if a.Groom.Parts < 1 || a.Groom.Parts > len(found) {
		return r, refusal("the saved grooming result has missing or invalid parts")
	}
	parts := make([][]byte, a.Groom.Parts)
	for _, p := range found {
		if !p.Started.Equal(a.Started) {
			continue
		}
		if p.Count != len(parts) || p.Index < 1 || p.Index > len(parts) || parts[p.Index-1] != nil {
			return r, refusal(fmt.Sprintf("the saved grooming result is inconsistent at part %d of %d", p.Index, p.Count))
		}
		parts[p.Index-1] = p.Data
	}
	var data []byte
	for k, p := range parts {
		if p == nil {
			return r, refusal(fmt.Sprintf("part %d of %d of the saved grooming result is missing", k+1, len(parts)))
		}
		data = append(data, p...)
	}
	if fmt.Sprintf("%x", sha256.Sum256(data)) != a.Groom.Digest {
		return r, refusal("the saved grooming result does not match its accepted digest")
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return r, refusal("the saved grooming result cannot be read: " + err.Error())
	}
	return r, nil
}

// refusal is a step of filing that no retry can carry out, which makes the
// source issue Action needed.
type refusal string

func (r refusal) Error() string { return string(r) }

// fileGroom files the accepted result, posts its notes and the closing comment,
// and closes the groom issue last. Every write finds its own earlier effect, so
// an interrupted pass is simply run again, and a closed issue ends it.
func (s *Kindling) fileGroom(ctx context.Context, o observed) error {
	n := o.issue.Number
	err := s.fileAccepted(ctx, o)
	var refused refusal
	if errors.As(err, &refused) {
		return s.handOver(ctx, o, fixedStatement(causeGroom, err.Error()))
	}
	if err != nil {
		return fmt.Errorf("file grooming of #%d: %w", n, err)
	}
	return nil
}

func (s *Kindling) fileAccepted(ctx context.Context, o observed) error {
	n := o.issue.Number
	comments, err := s.gh.Comments(ctx, n)
	if err != nil {
		return err
	}
	r, err := s.loadGroom(comments, *o.ledger.accepted())
	if err != nil {
		return err
	}
	batch := make([]filing, len(r.Drafts))
	for k, d := range r.Drafts {
		batch[k] = filing{
			from: origin{For: n, Index: k + 1}, note: fmt.Sprintf("_Opened by kindling from grooming #%d._", n),
			title: d.Title, body: d.Body, labels: s.draftLabels(d),
			after: d.After, blockedBy: d.BlockedBy, blocks: d.Blocks,
		}
	}
	filed, err := s.fileIssues(ctx, batch)
	if err != nil {
		return err
	}

	// Each note and the closing comment are upserted under a marker of their
	// own, which detects a repeat.
	for k, note := range r.Notes {
		marker, err := encodeMarker(kindNote, noteKey{For: n, Index: k + 1})
		if err != nil {
			return err
		}
		body := fmt.Sprintf("**Kindling grooming (#%d): this issue's scope differs from the design.**\n\n%s\n\n%s\n", n, neutralise(note.Body), marker)
		if err := s.gh.UpsertComment(ctx, note.Issue, s.self, marker, body); err != nil {
			if github.IsNotFound(err) {
				// A comment may have been removed while its issue still exists.
				_, issueErr := s.gh.Issue(ctx, note.Issue)
				if github.IsNotFound(issueErr) {
					return refusal(fmt.Sprintf("cannot post a grooming note: issue #%d is unavailable", note.Issue))
				}
			}
			return err
		}
	}
	marker, err := encodeMarker(kindClosing, noteKey{For: n})
	if err != nil {
		return err
	}
	var b strings.Builder
	b.WriteString("**Groomed.**")
	if len(filed) == 0 {
		b.WriteString(" No issue needed filing.\n")
	} else {
		b.WriteString(" Filed, in draft order:\n\n")
		for _, i := range filed {
			fmt.Fprintf(&b, "- #%d\n", i.Number)
		}
	}
	fmt.Fprintf(&b, "\n%s\n\n%s\n", neutralise(r.Summary), marker)
	if err := s.gh.UpsertComment(ctx, n, s.self, marker, b.String()); err != nil {
		return err
	}
	// Last: the open groom issue is what keeps its drafts from starting and what
	// brings an interrupted pass back. Closing a closed issue changes nothing.
	s.log.Info("groomed", "issue", n, "filed", len(filed))
	return s.gh.CloseIssue(ctx, n)
}

// draftLabels is the labels a draft is filed with. No draft is given the groom
// label or one that holds it.
func (s *Kindling) draftLabels(d groomDraft) []string {
	var labels []string
	switch d.Kind {
	case draftTask:
		labels = append([]string{labelTask}, s.cfg.Issues.Labels...)
	case draftDesign:
		labels = []string{s.cfg.Issues.DesignLabel}
	case draftSpike:
		labels = []string{labelSpike}
	}
	labels = append(labels, d.Areas...)
	var kept []string
	for _, l := range labels {
		if l != s.cfg.Issues.GroomLabel && l != labelActionNeeded && l != labelStuck && !slices.Contains(kept, l) {
			kept = append(kept, l)
		}
	}
	return kept
}

// filing is one issue to open and what it is linked to.
type filing struct {
	from        origin
	title, body string // model text
	note        string // kindling's line under the body
	labels      []string
	after       []int // one-based positions of earlier filings it waits on
	blockedBy   []int // open issues it waits on
	blocks      []int // open issues that wait on it
}

// link records that waiting is blocked by blocker. external marks the end that
// was already in the tracker, which must still be an open issue to be linked.
type link struct {
	waiting, blocker                 github.Issue
	waitingExternal, blockerExternal bool
}

// fileIssues opens the batch in order, links what it asks for and reads every
// link back, and returns the issues in batch order. It removes no link. An
// issue already filed under its origin, open or closed, and a link already
// recorded are left as they are, so it is safe to repeat. A refusal is a link
// that no retry can make.
func (s *Kindling) fileIssues(ctx context.Context, batch []filing) ([]github.Issue, error) {
	if len(batch) == 0 {
		return nil, nil
	}
	known, err := s.gh.Items(ctx, time.Time{})
	if err != nil {
		return nil, err
	}
	filed := make([]github.Issue, len(batch))
	for k, f := range batch {
		if filed[k], err = s.ensureOriginIssue(ctx, known, f.from, f.title, f.body, f.note, f.labels); err != nil {
			return nil, err
		}
	}

	external := map[int]github.Issue{}
	read := func(n int) (github.Issue, error) {
		if i, ok := external[n]; ok {
			return i, nil
		}
		i, err := s.gh.Issue(ctx, n)
		if github.IsNotFound(err) {
			return i, refusal(fmt.Sprintf("#%d, which a link names, does not exist", n))
		} else if err != nil {
			return i, err
		}
		external[n] = i
		return i, nil
	}
	var links []link
	for k, f := range batch {
		for _, a := range f.after {
			links = append(links, link{waiting: filed[k], blocker: filed[a-1]})
		}
		for _, n := range f.blockedBy {
			i, err := read(n)
			if err != nil {
				return nil, err
			}
			links = append(links, link{waiting: filed[k], blocker: i, blockerExternal: true})
		}
	}
	for k, f := range batch {
		for _, n := range f.blocks {
			i, err := read(n)
			if err != nil {
				return nil, err
			}
			links = append(links, link{waiting: i, blocker: filed[k], waitingExternal: true})
		}
	}

	prior := map[int64][]github.Issue{}
	for _, l := range links {
		if err := s.addLink(ctx, l, prior); err != nil {
			return nil, err
		}
		// GitHub may not show an earlier write to the next reachability walk.
		if l.blocker.State == "open" {
			prior[l.waiting.ID] = append(prior[l.waiting.ID], l.blocker)
		}
	}
	// An accepted write is not proof of a link.
	for _, l := range links {
		linked, err := s.linked(ctx, l)
		if err != nil {
			return nil, err
		}
		if !linked {
			return nil, fmt.Errorf("#%d is not yet recorded as blocked by #%d", l.waiting.Number, l.blocker.Number)
		}
	}
	return filed, nil
}

// linked reports whether GitHub records l. Issue IDs are compared, since a
// blocker may be another repository's issue with the same number.
func (s *Kindling) linked(ctx context.Context, l link) (bool, error) {
	blockers, err := s.gh.BlockedBy(ctx, l.waiting.Number)
	return slices.ContainsFunc(blockers, func(b github.Issue) bool { return b.ID == l.blocker.ID }), err
}

// addLink records l unless GitHub already does, which detects a repeat, and
// refuses a link that would close a cycle.
func (s *Kindling) addLink(ctx context.Context, l link, prior map[int64][]github.Issue) error {
	if linked, err := s.linked(ctx, l); err != nil || linked {
		return err
	}
	what := fmt.Sprintf("#%d cannot be recorded as blocked by #%d", l.waiting.Number, l.blocker.Number)
	for _, end := range []struct {
		issue    github.Issue
		external bool
	}{{l.waiting, l.waitingExternal}, {l.blocker, l.blockerExternal}} {
		if end.external && (end.issue.State != "open" || end.issue.PullRequest != nil) {
			return refusal(fmt.Sprintf("%s: #%d is not an open issue", what, end.issue.Number))
		}
	}
	cycle, err := s.reaches(ctx, l.blocker, l.waiting, prior)
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	if cycle {
		return refusal(fmt.Sprintf("%s: it would close a cycle, since #%d already waits on #%d", what, l.blocker.Number, l.waiting.Number))
	}
	return s.gh.AddBlockedBy(ctx, l.waiting.Number, l.blocker.ID)
}

// reaches walks the open blockers of from, including earlier batch links.
func (s *Kindling) reaches(ctx context.Context, from, target github.Issue, prior map[int64][]github.Issue) (bool, error) {
	byID := map[int64]github.Issue{from.ID: from}
	return issues.Reaches(from.ID, target.ID, func(id int64) ([]int64, error) {
		i := byID[id]
		if id != from.ID {
			here, err := s.gh.Issue(ctx, i.Number)
			if err != nil && !github.IsNotFound(err) {
				return nil, err
			}
			if err != nil || here.ID != id {
				return nil, refusal(fmt.Sprintf("cannot check the open blockers of #%d (issue ID %d) in this repository", i.Number, id))
			}
		}
		blockers, err := s.openBlockers(ctx, i.Number)
		if err != nil {
			return nil, err
		}
		var ids []int64
		for _, b := range slices.Concat(blockers, prior[id]) {
			ids = append(ids, b.ID)
			byID[b.ID] = b
		}
		return ids, nil
	})
}
