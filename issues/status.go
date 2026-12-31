package issues

import (
	"cmp"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/measures"
)

// NotWorked says why the orchestrator does not work a blocker.
// The empty value means the orchestrator works it.
type NotWorked string

const (
	NotWorkedSkipped      NotWorked = "skipped"
	NotWorkedActionNeeded NotWorked = "action-needed"
	NotWorkedNotAdmitted  NotWorked = "not-admitted"
	NotWorkedIdle         NotWorked = "blocks-nothing-selected"
)

// Blocker describes an open blocker of the issue.
type Blocker struct {
	Number    int
	Title     string // neutralised Markdown on one line
	Linked    string // neutralised Markdown explaining why the control loop linked it, empty otherwise
	NotWorked NotWorked
}

// Attempt is one row of the issue's attempts table.
type Attempt struct {
	measures.Attempt
	Link             string // HTTPS URL of the statement for a validated typed stop
	StatementPending bool
	Spend            float64
	Share            float64
	Pricing          []measures.Reason
}

const StatusKind = "status"

// Status is the derived state shown in an issue's status comment.
type Status struct {
	Prefix   string    // the orchestrator's tool prefix
	Key      string    // the step ID of the status comment's keyed record
	Blockers []Blocker // open blockers
	InCycle  bool
	Attempts []Attempt // oldest first
}

var needKind = regexp.MustCompile(`^[a-z][a-z-]*$`)

var statementLinkEscapes = strings.NewReplacer(`\`, `\\`, "(", `\(`, ")", `\)`, "|", `\|`)

// RenderStatus renders the issue's status comment and the marker that a repeat
// can use to find it.
func RenderStatus(s Status) (string, error) {
	if s.Prefix == "" || s.Key == "" {
		return "", fmt.Errorf("status marker requires a prefix and key")
	}

	var body strings.Builder
	body.WriteString("**Status.**\n\n")
	if len(s.Blockers) == 0 {
		body.WriteString("This issue waits on no open blocker.\n")
	} else {
		body.WriteString("This issue waits on these open blockers.\n\n")
	}
	blockers := slices.Clone(s.Blockers)
	slices.SortFunc(blockers, func(a, b Blocker) int {
		return cmp.Compare(a.Number, b.Number)
	})
	for _, blocker := range blockers {
		fmt.Fprintf(&body, "- #%d %s", blocker.Number, blocker.Title)
		switch blocker.NotWorked {
		case "":
		case NotWorkedSkipped:
			body.WriteString(" The orchestrator skips this blocker.")
		case NotWorkedActionNeeded:
			body.WriteString(" This blocker needs maintainer action before work resumes.")
		case NotWorkedNotAdmitted:
			body.WriteString(" This blocker has yet to be admitted.")
		case NotWorkedIdle:
			body.WriteString(" This spike or design issue blocks nothing selected.")
		default:
			return "", fmt.Errorf("blocker #%d has unknown reason %q", blocker.Number, blocker.NotWorked)
		}
		body.WriteByte('\n')
		if blocker.Linked != "" {
			body.WriteString("\n  The control loop linked it for this reason.\n")
			for _, line := range strings.Split(blocker.Linked, "\n") {
				fmt.Fprintf(&body, "  %s\n", line)
			}
		}
	}
	if s.InCycle {
		body.WriteString("\nThis issue is in a dependency cycle and waits until a link in the cycle is removed.\n")
	}

	body.WriteString("\n**Attempts.**\n\n")
	if len(s.Attempts) == 0 {
		body.WriteString("This issue has no attempts.\n")
	} else {
		body.WriteString("| Generation | Role | Profile | State | Outcome | Need | Granted (UTC) | Ended (UTC) | Tokens | Rates (USD per million) | Issue share (USD) | Spend (USD) |\n")
		body.WriteString("| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |\n")
	}
	for i, attempt := range s.Attempts {
		var need string
		switch attempt.Outcome {
		case "", measures.OutcomeDone, measures.OutcomeFailed:
			if attempt.Need != "" || attempt.Link != "" || attempt.StatementPending {
				return "", fmt.Errorf("attempt %d has a need or link with outcome %q", i+1, attempt.Outcome)
			}
		case measures.OutcomeStopped:
			if attempt.Need == "" && attempt.Link == "" && !attempt.StatementPending {
				break // A runner or validation failure can stop without a typed need.
			}
			if !needKind.MatchString(attempt.Need) {
				return "", fmt.Errorf("attempt %d has invalid need kind %q", i+1, attempt.Need)
			}
			if attempt.StatementPending && attempt.Link == "" {
				need = fmt.Sprintf("`%s` (statement pending)", attempt.Need)
				break
			}
			link, err := url.Parse(attempt.Link)
			if err != nil || link.Scheme != "https" || link.Hostname() == "" || strings.ContainsFunc(attempt.Link, unicode.IsSpace) {
				return "", fmt.Errorf("attempt %d needs an absolute HTTPS link without whitespace", i+1)
			}
			need = fmt.Sprintf("`%s` [statement](%s)", attempt.Need, statementLinkEscapes.Replace(attempt.Link))
		default:
			return "", fmt.Errorf("attempt %d has unknown outcome %q", i+1, attempt.Outcome)
		}
		tokens, rates := attemptUsage(attempt)
		share, spend := attemptSpend(attempt)
		fmt.Fprintf(&body, "| %d | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s |\n",
			attempt.Generation, tableText(attempt.Role), tableText(attempt.Profile), attempt.State, attempt.Outcome, need,
			statusTime(attempt.Granted), statusTime(attempt.Ended), tokens, rates, share, spend)
	}

	body.WriteByte('\n')
	body.WriteString(Marker(s.Prefix, StatusKind, s.Key))
	return body.String(), nil
}

func statusTime(t time.Time) string {
	if t.IsZero() {
		return "—"
	}
	return t.UTC().Format(time.RFC3339)
}

func tableText(value string) string {
	return strings.ReplaceAll(field.Neutralise(strings.Join(strings.Fields(value), " ")), "|", `\|`)
}

func attemptUsage(a Attempt) (string, string) {
	var tokens, rates []string
	for _, model := range slices.Sorted(maps.Keys(a.Usage)) {
		t := a.Usage[model]
		tokens = append(tokens, fmt.Sprintf("%s: in %d, out %d, read %d, write short %d, long %d, unstated %d",
			tableText(model), t.Input, t.Output, t.CacheRead, t.CacheWriteShort, t.CacheWriteLong, t.CacheWriteUnstated))
		if _, priced := a.Rates[model]; !priced {
			rates = append(rates, tableText(model)+": unpriced")
		}
	}
	for _, model := range slices.Sorted(maps.Keys(a.Rates)) {
		p := a.Rates[model]
		rates = append(rates, fmt.Sprintf("%s: in %g, out %g, read %g, write short %g, long %g",
			tableText(model), p.Input, p.Output, p.CacheRead, p.CacheWrite, p.CacheWriteLong))
	}
	return strings.Join(tokens, "<br>"), strings.Join(rates, "<br>")
}

func attemptSpend(a Attempt) (string, string) {
	if a.UsageSequence == 0 {
		if a.State == measures.StateOpen {
			return "pending", "pending"
		}
		return "unknown", "unknown"
	}
	if slices.Contains(a.Pricing, measures.ReasonUnpriced) {
		if !hasPricedUsage(a) {
			return "unpriced", "unpriced"
		}
		return fmt.Sprintf("%g + unpriced", a.Share), fmt.Sprintf("%g + unpriced", a.Spend)
	}
	if slices.Contains(a.Pricing, measures.ReasonPartial) {
		return fmt.Sprintf("%g so far", a.Share), fmt.Sprintf("%g so far", a.Spend)
	}
	return fmt.Sprintf("%g", a.Share), fmt.Sprintf("%g", a.Spend)
}

func hasPricedUsage(a Attempt) bool {
	for model := range a.Usage {
		if _, ok := a.Rates[model]; ok {
			return true
		}
	}
	return false
}
