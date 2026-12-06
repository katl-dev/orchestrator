package control

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// Kindling keeps what it must remember in comments it authors. The ledger of
// attempts is one comment on the issue, rewritten in place. Every plan is a
// comment of its own on the issue, and every review one on the pull
// request, so their history stays readable. The ledger identifies the active
// planning cycle. A restart rebuilds it from trusted comments by kindling's
// GitHub user.
//
// Reviews and legacy plans are posted last. A replacement plan comment is
// keyed by the decision and attempt, so it can be recovered before authoring.
const (
	kindLedger          = "ledger"
	kindReview          = "review"
	kindPlan            = "plan"
	kindPlanPublication = "planpublication"
	kindReplanClose     = "replanclose"
	kindBlocked         = "blocked"   // one comment saying which issue was linked as a blocker, or that kindling retries
	kindReplan          = "replan"    // in the issue body, for scheduling only
	kindOrigin          = "origin"    // in the body of an issue triage opened
	kindStatement       = "statement" // each comment saying what the maintainer must do
	kindReady           = "ready"     // a pull request comment asking the maintainer to merge
)

// ready marks the request to merge one change. Author is the Started of the
// attempt that wrote the head, which a rebase keeps, so a rebased head is not
// asked about again and a changed one is.
type ready struct {
	Author time.Time `json:"author"`
	Replan time.Time `json:"replan,omitzero"`
	Head   string    `json:"head,omitempty"` // the reviewed head when no author wrote it
}

// labelActionNeeded is the one terminal state: kindling adds it and only the
// maintainer removes it.
const labelActionNeeded = "kindling/action-needed"

// labelMaintainerMerge shows on a pull request that it changes kindling, so
// only the maintainer merges it. Kindling writes it from the changed paths and
// never decides anything from it.
const labelMaintainerMerge = "kindling/maintainer-merge"

// labelStuck is retired. Kindling reads it only to upgrade an issue that still
// carries it.
const labelStuck = "kindling/stuck"

func markerPrefix(kind string) string { return "<!-- kindling:" + kind + " " }

var markerRE = regexp.MustCompile(`<!-- kindling:([a-z]+) ([A-Za-z0-9+/=]+) -->`)

// stripMarkers removes kindling's markers from text a model will read.
func stripMarkers(text string) string {
	return strings.TrimSpace(markerRE.ReplaceAllString(text, ""))
}

// encodeMarker hides data in an HTML comment. Base64 keeps "--" and anything
// else a model wrote from ending the comment early.
func encodeMarker(kind string, v any) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return markerPrefix(kind) + base64.StdEncoding.EncodeToString(b) + " -->", nil
}

// findMarkers decodes every marker of kind in comments by author, oldest first.
func findMarkers[T any](comments []github.Comment, author, kind string) ([]T, error) {
	var found []T
	for _, c := range comments {
		if c.User.Login != author {
			continue
		}
		for _, m := range markerRE.FindAllStringSubmatch(c.Body, -1) {
			if m[1] != kind {
				continue
			}
			b, err := base64.StdEncoding.DecodeString(m[2])
			if err != nil {
				return nil, fmt.Errorf("comment %d: %w", c.ID, err)
			}
			var v T
			if err := json.Unmarshal(b, &v); err != nil {
				return nil, fmt.Errorf("comment %d: %w", c.ID, err)
			}
			found = append(found, v)
		}
	}
	return found, nil
}

// findMarker decodes the latest marker of kind in a comment by author.
func findMarker[T any](comments []github.Comment, author, kind string) (*T, error) {
	found, err := findMarkers[T](comments, author, kind)
	if err != nil || len(found) == 0 {
		return nil, err
	}
	return &found[len(found)-1], nil
}

// Outcomes of an attempt. An escalated entry is not an attempt: it records that
// the issue is Action needed, and the released entry after it that the
// maintainer removed the label. Limits count only what follows a release. A
// stuck entry is the retired form of a hold, read for old ledgers.
const (
	outcomeDone          = "done"           // author: checks passed and the change was pushed
	outcomeNoChanges     = "no_changes"     // author: reported done but changed nothing
	outcomeChecksFailed  = "checks_failed"  // author: round limit reached with failing checks
	outcomeNoProgress    = "no_progress"    // author: the same failure twice in a row
	outcomeBlocked       = "blocked"        // author or planner: asked the maintainer a question
	outcomeFailed        = "failed"         // the harness failed or gave no valid result
	outcomeTimeout       = "timeout"        // the runtime limit stopped it
	outcomeApprove       = "approve"        // reviewer
	outcomeChanges       = "changes"        // reviewer
	outcomeDesign        = "design"         // reviewer: the fix needs a decision; the issue goes to triage
	outcomePlanned       = "planned"        // planner: wrote a plan
	outcomeNotMechanical = "not_mechanical" // resolver: the conflict needs the implementer's judgment
	outcomeHolds         = "holds"          // rechecker: the review of the rebased-from head still applies
	outcomeStale         = "stale"          // rechecker: the rebase changed what was reviewed
	outcomeStuck         = "stuck"          // not an attempt; see above
	outcomeEscalated     = "escalated"      // not an attempt; see above
	outcomeReleased      = "released"       // not an attempt; see above
	outcomeTriaged       = "triaged"        // triager: decided what unblocks the issue; not yet carried out
	outcomeDeferred      = "deferred"       // not an attempt: kindling carried out a triage; grants a fresh allowance
	outcomeRebased       = "rebased"        // not an attempt: kindling rebased From onto the base without conflicts
)

// Attempt is one ledger line.
type Attempt struct {
	Role    string    `json:"role"`
	Profile string    `json:"profile"`
	Session string    `json:"session,omitempty"`
	Outcome string    `json:"outcome"`
	Detail  string    `json:"detail,omitempty"` // question, failure or deferral reason
	Rounds  int       `json:"rounds,omitempty"`
	Plan    bool      `json:"plan,omitempty"` // reviewer: reviewed a plan, not a head, in an earlier ledger
	Head    string    `json:"head,omitempty"` // commit pushed or reviewed
	From    string    `json:"from,omitempty"` // rebased or mechanical: the head it rewrote
	EnvID   string    `json:"env,omitempty"`
	Cost    float64   `json:"cost"`
	Started time.Time `json:"started"`
	// SessionUsage is the session's cumulative usage per model when the
	// attempt ended: the baseline for pricing a later resume of it.
	SessionUsage []agent.Usage `json:"session_usage,omitempty"`
	OtherModels  []string      `json:"other_models,omitempty"` // models used besides the profile's
	Replan       time.Time     `json:"replan,omitzero"`
	ReplanTarget *replanTarget `json:"replan_target,omitempty"`
	PRUpdated    bool          `json:"pr_updated,omitempty"`
	Triage       *Triage       `json:"triage,omitempty"` // triager: the decision
	// Final marks a stuck entry that triage has no further say in.
	Final     bool       `json:"final,omitempty"`
	Statement *Statement `json:"statement,omitempty"` // escalated: what the maintainer was told
}

// Statement is what the maintainer is told when an issue becomes Action
// needed. A hold the maintainer applied by hand has only Cause and Raised.
type Statement struct {
	Summary  string    `json:"summary"`  // one line: what is missing
	Blocks   string    `json:"blocks"`   // what cannot proceed and what was tried
	Why      string    `json:"why"`      // why the orchestrator cannot resolve it
	Do       string    `json:"do"`       // the steps
	Category string    `json:"category"` // access, spend, requirement, outside or installation
	Cause    string    `json:"cause"`    // one of the cause constants
	Raised   time.Time `json:"raised"`   // Started of the ledger entry that raised it: the comment's key
	URL      string    `json:"url"`      // the statement comment
}

const (
	causeNeed    = "need"
	causeTriage  = "triage"
	causeHarness = "harness"
	causeBudget  = "budget"
	causeUpgrade = "upgrade"
	causeManual  = "manual"
	// causeIndependence: no profile may judge a head under the family rule.
	causeIndependence = "independence"
)

const categoryInstallation = "installation"

// Triage is the triager's decision on how a blocked issue proceeds.
type Triage struct {
	Action        string `json:"action"` // one of the triage constants
	Reason        string `json:"reason"` // what blocks the issue
	Issue         int    `json:"issue"`  // triageExisting: the open issue that blocks it
	Title         string `json:"title"`  // triageTask and triageDesign: the issue to open
	Body          string `json:"body"`
	Guidance      string `json:"guidance,omitempty"`
	RevisedBody   string `json:"revised_body,omitempty"`
	PRDisposition string `json:"pr_disposition,omitempty"`
}

type replanTarget struct {
	PR            int       `json:"pr,omitempty"`
	Head          string    `json:"head,omitempty"`
	Predecessor   time.Time `json:"predecessor,omitzero"`
	BodyHash      string    `json:"body_hash"`
	OriginMarkers []string  `json:"origin_markers,omitempty"`
}

func (t Triage) replans() bool {
	return t.Action == triageChangePlan || t.Action == triageRedoPlan || t.Action == triageSplit
}

const (
	triageRetry      = "retry"    // nothing blocks it any more
	triageExisting   = "existing" // an open issue resolves it
	triageTask       = "task"     // a new task resolves it
	triageDesign     = "design"   // a new design issue resolves it
	triageChangePlan = "change_plan"
	triageRedoPlan   = "redo_plan"
	triageSplit      = "split"
	dispositionKeep  = "keep"
	dispositionClose = "close"
	triageMaintainer = "maintainer" // only the maintainer can
)

// triages counts the triager's attempts since the maintainer last released the
// issue, which deferrals do not reset, so triage cannot loop.
func (l Ledger) triages() int {
	n := 0
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		a := l.Attempts[i]
		if a.Outcome == outcomeReleased || a.Outcome == outcomeStuck && a.Final {
			break
		}
		if a.Role == config.RoleTriager {
			n++
		}
	}
	return n
}

type Ledger struct {
	Attempts []Attempt `json:"attempts"`
	// Writers holds, by commit, the profile whose model wrote each head
	// kindling pushed. It is recorded before the push, so that no such head is
	// ever visible without its writer.
	Writers map[string]string `json:"writers,omitempty"`
}

// writes reports whether role's attempts change the worktree, and so can be
// the writer of a head.
func writes(role string) bool {
	switch role {
	case config.RoleImplementer, config.RoleDesigner, config.RoleResolver, config.RoleFixer:
		return true
	}
	return false
}

// pendingReplan finds the latest decision until its deferral is recorded.
// A maintainer release may follow a refusal with part of the decision applied.
func (l Ledger) pendingReplan() *Attempt {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		a := &l.Attempts[i]
		if a.Outcome == outcomeDeferred {
			return nil
		}
		if a.Role == config.RoleTriager {
			if a.Outcome == outcomeTriaged && a.Triage != nil && a.Triage.replans() {
				return a
			}
			return nil
		}
	}
	return nil
}

// replan returns the latest applied decision and the history of its cycle.
// Allowance boundaries inside that history do not supersede the plan.
func (l Ledger) replan() (*Attempt, Ledger) {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		a := l.Attempts[i]
		if a.Outcome != outcomeDeferred || a.Replan.IsZero() {
			continue
		}
		for j := i - 1; j >= 0; j-- {
			t := &l.Attempts[j]
			if t.Started.Equal(a.Replan) && t.Role == config.RoleTriager && t.Outcome == outcomeTriaged &&
				t.Triage != nil && t.Triage.replans() && t.ReplanTarget != nil {
				return t, Ledger{Attempts: l.Attempts[i+1:]}
			}
		}
	}
	return nil, Ledger{}
}

// current returns the attempts since the issue's allowance was last granted
// afresh: by a release, a deferral or an old hold.
func (l Ledger) current() []Attempt {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		if o := l.Attempts[i].Outcome; o == outcomeReleased || o == outcomeStuck || o == outcomeDeferred {
			return l.Attempts[i+1:]
		}
	}
	return l.Attempts
}

func (l Ledger) last() *Attempt {
	if len(l.Attempts) == 0 {
		return nil
	}
	return &l.Attempts[len(l.Attempts)-1]
}

// derivedReason matches the reasons the retired hold was applied with that
// triage may now decide. A hand-applied label was recorded as "labelled
// kindling/stuck", and repeated harness failures need the maintainer.
var derivedReason = regexp.MustCompile(`^(the (implementer|designer|planner|architect) asks: |\d+ (implementer|designer|planner) attempts; |(the review asks for a design|\d+ reviews asked for changes|the last plan was not recorded|the plan review asked for changes|PR #\d+ [^\n]*) after \d+ (implementer|designer|planner|architect) attempts$)`)

// derivedHold reports whether the ledger ends with an old hold that kindling
// applied itself and triage may decide, followed by nothing but triage of it.
// Anything else leaves the hold the maintainer's.
func (l Ledger) derivedHold() bool {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		if a := l.Attempts[i]; a.Role != config.RoleTriager {
			return a.Outcome == outcomeStuck && !a.Final && derivedReason.MatchString(a.Detail)
		}
	}
	return false
}

// escalated reports whether the ledger ends with a recorded hold.
func (l Ledger) escalated() bool {
	last := l.last()
	return last != nil && last.Outcome == outcomeEscalated
}

func (l Ledger) totalSpend() float64 {
	var s float64
	for _, a := range l.Attempts {
		s += a.Cost
	}
	return s
}

// trailingHarnessFailures counts the attempts at the end of the ledger that
// failed to run or timed out.
func (l Ledger) trailingHarnessFailures() int {
	cur := l.current()
	n := 0
	for i := len(cur) - 1; i >= 0 && (cur[i].Outcome == outcomeFailed || cur[i].Outcome == outcomeTimeout); i-- {
		n++
	}
	return n
}

// roleArchitect is what earlier ledgers recorded the planner as.
const roleArchitect = "architect"

// authored reports whether a was run by role. A design issue's designer attempts
// were once recorded as the implementer's, and the planner's as the architect's,
// so those entries still count.
func authored(a Attempt, role string) bool {
	return a.Role == role ||
		role == config.RoleDesigner && a.Role == config.RoleImplementer ||
		role == config.RolePlanner && a.Role == roleArchitect
}

// currentAttempts counts the attempts in role since the issue was last stuck.
func (l Ledger) currentAttempts(role string) int {
	n := 0
	for _, a := range l.current() {
		if authored(a, role) {
			n++
		}
	}
	return n
}

// rejections returns the verdicts of the reviews of heads that rejected them
// since the last plan, or since the issue was last stuck, oldest first. A review
// of a plan, which earlier ledgers hold, is not a rejection of a head.
func (l Ledger) rejections() []string {
	var verdicts []string
	for _, a := range l.current() {
		switch {
		case authored(a, config.RolePlanner):
			verdicts = nil
		case a.Role == config.RoleReviewer && !a.Plan && (a.Outcome == outcomeChanges || a.Outcome == outcomeDesign):
			verdicts = append(verdicts, a.Outcome)
		}
	}
	return verdicts
}

// fixerFailed reports whether the fixer was run on head since the issue was last
// stuck and did not produce a head that passed the checks.
func (l Ledger) fixerFailed(head string) bool {
	for _, a := range l.current() {
		if a.Role == config.RoleFixer && a.From == head && a.Outcome != outcomeDone {
			return true
		}
	}
	return false
}

// resolverGaveUp reports whether the resolver tried to rebase head and did not
// produce a head that passed the checks.
func (l Ledger) resolverGaveUp(head string) bool {
	for _, a := range l.current() {
		if a.Role == config.RoleResolver && a.From == head && a.Outcome != outcomeDone {
			return true
		}
	}
	return false
}

// lastPlanned returns the planner attempt that wrote the latest plan.
func (l Ledger) lastPlanned() *Attempt {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		if a := &l.Attempts[i]; authored(*a, config.RolePlanner) && a.Outcome == outcomePlanned {
			return a
		}
	}
	return nil
}

// lastAuthor returns the latest attempt of the authoring role since the issue
// was last stuck.
func (l Ledger) lastAuthor(role string) *Attempt {
	cur := l.current()
	for i := len(cur) - 1; i >= 0; i-- {
		if authored(cur[i], role) {
			return &cur[i]
		}
	}
	return nil
}

// rewrote reports whether the attempt pushed Head as a rebase of From: by
// kindling, or by the resolver or fixer, which change how the PR applies but
// not what it does. The implementer's own resolution of a conflict is a new
// change and records no From.
func (a Attempt) rewrote() bool {
	return a.From != "" && a.Head != "" && (a.Outcome == outcomeRebased || a.Outcome == outcomeDone)
}

// rebasedTo reports whether head is a pull request rebased onto its base.
func (l Ledger) rebasedTo(head string) bool {
	for _, a := range l.Attempts {
		if a.rewrote() && a.Head == head {
			return true
		}
	}
	return false
}

// rewriteOf reports whether head was produced from reviewed by one or more
// rebases that did not change what the PR does.
func (l Ledger) rewriteOf(head, reviewed string) bool {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		if a := l.Attempts[i]; a.Head == head && a.rewrote() && a.From != head {
			return a.From == reviewed || l.rewriteOf(a.From, reviewed)
		}
	}
	return false
}

// recheckRefused reports whether a recheck of head since the issue was last
// stuck ended without finding that the review still holds.
func (l Ledger) recheckRefused(head string) bool {
	for _, a := range l.current() {
		if a.Role == config.RoleRechecker && a.Head == head && a.Outcome != outcomeHolds {
			return true
		}
	}
	return false
}

// author returns the attempt of the authoring role that wrote head, or nil. A
// rebase changes the head but not the change, so the author of a rebased head
// is the author of the head it was rebased from.
func (l Ledger) author(head, role string) *Attempt {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		a := &l.Attempts[i]
		if a.Head != head {
			continue
		}
		switch {
		case authored(*a, role) && a.Outcome == outcomeDone:
			return a
		case a.rewrote() && a.From != head:
			return l.author(a.From, role)
		}
	}
	return nil
}

// writer returns the profile whose model wrote head, or nil when none did, as
// for the maintainer's push or a rebase without a model. Unlike author, it does
// not follow rewrites: a resolver or fixer that produced head is its writer,
// and the roles that judge head must differ in family from it. A head with no
// record in Writers is read from the attempt entries.
func (l Ledger) writer(head string) *string {
	if p, ok := l.Writers[head]; ok {
		return &p
	}
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		if a := l.Attempts[i]; a.Head == head && a.Outcome == outcomeDone && writes(a.Role) {
			return &a.Profile
		}
	}
	return nil
}

// lastProfile returns the profile of the role's latest attempt, or empty.
func (l Ledger) lastProfile(role string) string {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		if l.Attempts[i].Role == role {
			return l.Attempts[i].Profile
		}
	}
	return ""
}

// authorStarted identifies the attempt that wrote head's change; it is zero
// when the ledger records none.
func (l Ledger) authorStarted(head, role string) time.Time {
	if a := l.author(head, role); a != nil {
		return a.Started
	}
	return time.Time{}
}

// sessionBaseline returns a session's cumulative usage when it last ended.
func (l Ledger) sessionBaseline(session string) []agent.Usage {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		if l.Attempts[i].Session == session {
			return l.Attempts[i].SessionUsage
		}
	}
	return nil
}

func renderLedger(l Ledger) (string, error) {
	marker, err := encodeMarker(kindLedger, l)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString("**Kindling ledger.** One line per attempt; kindling rewrites this comment.\n\n")
	b.WriteString("| Started | Role | Profile | Outcome | Need | Rounds | Cost |\n| --- | --- | --- | --- | --- | --- | --- |\n")
	for _, a := range l.Attempts {
		role := a.Role
		if a.Plan {
			role += " (plan)"
		}
		need := ""
		if a.Outcome == outcomeEscalated && a.Statement != nil && a.Statement.URL != "" {
			need = "[statement](" + a.Statement.URL + ")"
		}
		fmt.Fprintf(&b, "| %s | %s | `%s` | %s | %s | %d | $%.2f |\n",
			a.Started.UTC().Format("2006-01-02 15:04"), role, a.Profile, neutralise(a.Outcome), need, a.Rounds, a.Cost)
	}
	fmt.Fprintf(&b, "\nTotal: $%.2f\n\n%s\n", l.totalSpend(), marker)
	return b.String(), nil
}

// Review is the latest review of a pull request.
type Review struct {
	Replan   time.Time `json:"replan,omitzero"`
	Head     string    `json:"head"`
	Verdict  string    `json:"verdict"` // approve or changes
	Summary  string    `json:"summary"`
	Findings []Finding `json:"findings"`
	Profile  string    `json:"profile"`
}

type Finding struct {
	Path     string `json:"path"`
	Line     int    `json:"line"`
	Severity string `json:"severity"` // blocking or nit
	Body     string `json:"body"`
}

func reviewsForCycle(comments []github.Comment, author string, cycle time.Time) ([]Review, error) {
	reviews, err := findMarkers[Review](comments, author, kindReview)
	return slices.DeleteFunc(reviews, func(r Review) bool { return !r.Replan.Equal(cycle) }), err
}

func renderReview(r Review) (string, error) {
	marker, err := encodeMarker(kindReview, r)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "**Kindling review** of %s by `%s`: **%s**\n\n%s\n", shortSHA(r.Head), r.Profile, r.Verdict, neutralise(r.Summary))
	writeFindings(&b, r.Findings)
	fmt.Fprintf(&b, "\n\n%s\n", marker)
	return b.String(), nil
}

var (
	mentionRE = regexp.MustCompile(`@([A-Za-z0-9])`)
	closingRE = regexp.MustCompile(`(?i)\b(close[sd]?|fix(e[sd])?|resolve[sd]?)(\s*:?\s+)(\S*#\d)`)
)

// neutralise makes model-written text inert before it is posted: it cannot
// notify anyone, close an issue or imitate a kindling marker.
func neutralise(s string) string {
	s = strings.ReplaceAll(s, "<!--", "&lt;!--")
	s = mentionRE.ReplaceAllString(s, "@\u200b$1")
	return closingRE.ReplaceAllString(s, "$1$3\u200b$4")
}

func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		s = s[:n] + "…"
	}
	return s
}

func shortSHA(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

func writeFindings(b *strings.Builder, findings []Finding) {
	for _, f := range findings {
		fmt.Fprintf(b, "\n- **%s**", f.Severity)
		if f.Path != "" {
			fmt.Fprintf(b, " `%s:%d`", f.Path, f.Line)
		}
		fmt.Fprintf(b, ": %s", neutralise(oneLine(f.Body, 2000)))
	}
}

// Plan is the planner's plan for an issue. Started identifies the planner
// attempt that wrote it. Replacement plans also carry the triage identity
// and the attempt metadata used to reconcile publication with the ledger.
type Plan struct {
	Replan  time.Time `json:"replan,omitzero"`
	Attempt *Attempt  `json:"attempt,omitempty"`
	Started time.Time `json:"started"`
	Profile string    `json:"profile"`
	Text    string    `json:"text"`
}

func renderPlan(p Plan) (string, error) {
	marker, err := encodeMarker(kindPlan, p)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "**Kindling plan** by `%s`\n\n%s\n\n%s\n", p.Profile, neutralise(p.Text), marker)
	if !p.Replan.IsZero() {
		key, err := p.publicationMarker()
		if err != nil {
			return "", err
		}
		fmt.Fprintln(&b, key)
	}
	return b.String(), nil
}

// publicationMarker identifies one recoverable result independently of its prose.
func (p Plan) publicationMarker() (string, error) {
	return encodeMarker(kindPlanPublication, struct{ Decision, Started time.Time }{p.Replan, p.Started})
}

// readLedger returns the issue's ledger, empty when kindling has recorded
// nothing yet.
func readLedger(comments []github.Comment, author string) (Ledger, error) {
	l, err := findMarker[Ledger](comments, author, kindLedger)
	if err != nil || l == nil {
		return Ledger{}, err
	}
	return *l, nil
}

// latestPlan returns the latest plan matching the supplied criteria.
func latestPlan(comments []github.Comment, author string, matches ...func(Plan) bool) (*Plan, error) {
	plans, err := findMarkers[Plan](comments, author, kindPlan)
	if err != nil {
		return nil, err
	}
	for i := len(plans) - 1; i >= 0; i-- {
		p := plans[i]
		if !slices.ContainsFunc(matches, func(match func(Plan) bool) bool { return !match(p) }) {
			return &p, nil
		}
	}
	return nil, nil
}
