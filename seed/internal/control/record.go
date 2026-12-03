package control

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/seed/internal/agent"
	"github.com/katl-dev/orchestrator/seed/internal/config"
	"github.com/katl-dev/orchestrator/seed/internal/github"
)

// The seed keeps what it must remember in comments it authors, one per kind,
// rewritten in place: a ledger of attempts on the issue and the latest review
// on the pull request. A restart rebuilds everything from them. A marker is
// trusted only in a comment the seed's own gh user wrote.
const (
	kindLedger = "ledger"
	kindReview = "review"
)

func markerPrefix(kind string) string { return "<!-- seed:" + kind + " " }

var markerRE = regexp.MustCompile(`<!-- seed:([a-z]+) ([A-Za-z0-9+/=]+) -->`)

// encodeMarker hides data in an HTML comment. Base64 keeps "--" and anything
// else a model wrote from ending the comment early.
func encodeMarker(kind string, v any) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return markerPrefix(kind) + base64.StdEncoding.EncodeToString(b) + " -->", nil
}

// findMarker decodes the first marker of kind in a comment by author.
func findMarker(comments []github.Comment, author, kind string, v any) (bool, error) {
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
				return false, fmt.Errorf("comment %d: %w", c.ID, err)
			}
			if err := json.Unmarshal(b, v); err != nil {
				return false, fmt.Errorf("comment %d: %w", c.ID, err)
			}
			return true, nil
		}
	}
	return false, nil
}

// Outcomes of an attempt. A stuck entry is not an attempt: it records that the
// seed handed the issue to the maintainer, and limits count only what follows
// the last one, so removing the stuck label grants a fresh allowance.
const (
	outcomeDone         = "done"          // implementer: checks passed and the change was pushed
	outcomeNoChanges    = "no_changes"    // implementer: reported done but changed nothing
	outcomeChecksFailed = "checks_failed" // implementer: round limit reached with failing checks
	outcomeNoProgress   = "no_progress"   // implementer: the same failure twice in a row
	outcomeBlocked      = "blocked"       // implementer: asked the maintainer a question
	outcomeFailed       = "failed"        // the harness failed or gave no valid result
	outcomeTimeout      = "timeout"       // the runtime limit stopped it
	outcomeSpendLimit   = "spend_limit"   // the issue's spend cap stopped it
	outcomeApprove      = "approve"       // reviewer
	outcomeChanges      = "changes"       // reviewer
	outcomeStuck        = "stuck"         // not an attempt; see above
	outcomeRebased      = "rebased"       // not an attempt: the seed rebased From onto the base without conflicts
)

// Attempt is one ledger line.
type Attempt struct {
	Role    string    `json:"role"`
	Profile string    `json:"profile"`
	Session string    `json:"session,omitempty"`
	Outcome string    `json:"outcome"`
	Detail  string    `json:"detail,omitempty"` // question, failure or stuck reason
	Rounds  int       `json:"rounds,omitempty"`
	Head    string    `json:"head,omitempty"` // commit pushed or reviewed
	From    string    `json:"from,omitempty"` // rebased: the head before the rebase
	EnvID   string    `json:"env,omitempty"`
	Cost    float64   `json:"cost"`
	Started time.Time `json:"started"`
	// SessionUsage is the session's cumulative usage per model when the
	// attempt ended: the baseline for pricing a later resume of it.
	SessionUsage []agent.Usage `json:"session_usage,omitempty"`
	OtherModels  []string      `json:"other_models,omitempty"` // models used besides the profile's
}

type Ledger struct {
	Attempts []Attempt `json:"attempts"`
}

// current returns the attempts since the issue was last stuck.
func (l Ledger) current() []Attempt {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		if l.Attempts[i].Outcome == outcomeStuck {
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

func (l Ledger) currentSpend() float64 {
	var s float64
	for _, a := range l.current() {
		s += a.Cost
	}
	return s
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

func (l Ledger) currentImplementerAttempts() int {
	n := 0
	for _, a := range l.current() {
		if a.Role == config.RoleImplementer {
			n++
		}
	}
	return n
}

// lastImplementer returns the latest implementer attempt since the issue was
// last stuck.
func (l Ledger) lastImplementer() *Attempt {
	cur := l.current()
	for i := len(cur) - 1; i >= 0; i-- {
		if cur[i].Role == config.RoleImplementer {
			return &cur[i]
		}
	}
	return nil
}

// author returns the attempt that pushed head, or nil.
// rebasedTo reports whether the seed produced head by rebasing a pull request.
func (l Ledger) rebasedTo(head string) bool {
	for _, a := range l.Attempts {
		if a.Outcome == outcomeRebased && a.Head == head {
			return true
		}
	}
	return false
}

// A clean rebase changes the head but not the change, so the author of a
// rebased head is the author of the head it was rebased from.
func (l Ledger) author(head string) *Attempt {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		a := &l.Attempts[i]
		if a.Head != head {
			continue
		}
		switch {
		case a.Role == config.RoleImplementer && a.Outcome == outcomeDone:
			return a
		case a.Outcome == outcomeRebased && a.From != head:
			return l.author(a.From)
		}
	}
	return nil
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
	b.WriteString("**Seed ledger.** One line per attempt; the seed rewrites this comment.\n\n")
	b.WriteString("| Started | Role | Profile | Outcome | Rounds | Cost |\n| --- | --- | --- | --- | --- | --- |\n")
	for _, a := range l.Attempts {
		outcome := a.Outcome
		if a.Detail != "" {
			outcome += ": " + oneLine(a.Detail, 120)
		}
		fmt.Fprintf(&b, "| %s | %s | `%s` | %s | %d | $%.2f |\n",
			a.Started.UTC().Format("2006-01-02 15:04"), a.Role, a.Profile, neutralise(outcome), a.Rounds, a.Cost)
	}
	fmt.Fprintf(&b, "\nTotal: $%.2f\n\n%s\n", l.totalSpend(), marker)
	return b.String(), nil
}

// Review is the latest review of a pull request.
type Review struct {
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

func renderReview(r Review) (string, error) {
	marker, err := encodeMarker(kindReview, r)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "**Seed review** of %s by `%s`: **%s**\n\n%s\n", shortSHA(r.Head), r.Profile, r.Verdict, neutralise(r.Summary))
	for _, f := range r.Findings {
		fmt.Fprintf(&b, "\n- **%s** `%s:%d`: %s", f.Severity, f.Path, f.Line, neutralise(oneLine(f.Body, 2000)))
	}
	fmt.Fprintf(&b, "\n\n%s\n", marker)
	return b.String(), nil
}

var (
	mentionRE = regexp.MustCompile(`@([A-Za-z0-9])`)
	closingRE = regexp.MustCompile(`(?i)\b(close[sd]?|fix(e[sd])?|resolve[sd]?)(\s*:?\s+)(\S*#\d)`)
)

// neutralise makes model-written text inert before it is posted: it cannot
// notify anyone, close an issue or imitate a seed marker.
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
