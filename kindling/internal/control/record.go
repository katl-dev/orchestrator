package control

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// labelActionNeeded is the one terminal state: kindling adds it and only the
// maintainer removes it.
const labelActionNeeded = "kindling/action-needed"

// labelNoPlan sends an implementer issue to the implementer without a plan,
// unless it also carries the risk label. Labels are the only input to that
// decision.
const labelNoPlan = "kindling/no-plan"

// labelMaintainerMerge shows on a pull request that it changes kindling, so
// it merges only once the maintainer approves it. Kindling writes it from the
// changed paths and never decides anything from it.
const labelMaintainerMerge = "kindling/maintainer-merge"

var markerRE = regexp.MustCompile(`<!-- kindling:([a-z]+) (key:[A-Za-z0-9_.:-]+|[A-Za-z0-9+/=]+) -->`)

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
	return issue.MarkerPrefix(kind) + base64.StdEncoding.EncodeToString(b) + " -->", nil
}

// trustedMarkers returns the marker and its address in comment order.
func trustedMarkers(comments []github.Comment, trusted func(login string) bool, kind string, visit func(string, github.Comment)) {
	for _, c := range comments {
		if !trusted(c.User.Login) {
			continue
		}
		for _, m := range markerRE.FindAllStringSubmatch(c.Body, -1) {
			if m[1] == kind {
				visit(m[2], c)
			}
		}
	}
}

func decodeMarker[T any](token string, c github.Comment) (T, error) {
	var v T
	b, err := base64.StdEncoding.DecodeString(token)
	if err == nil {
		err = json.Unmarshal(b, &v)
	}
	if err != nil {
		return v, fmt.Errorf("comment %d: %w", c.ID, err)
	}
	return v, nil
}

// findMarker decodes a maintainer's closing input or a filed issue's origin.
func findMarker[T any](comments []github.Comment, trusted func(login string) bool, kind string) (*T, error) {
	var result *T
	var resultErr error
	trustedMarkers(comments, trusted, kind, func(token string, c github.Comment) {
		if strings.HasPrefix(token, "key:") {
			return
		}
		v, err := decodeMarker[T](token, c)
		if err != nil && resultErr == nil {
			resultErr = err
		}
		result = &v
	})
	return result, resultErr
}

// ownsPath reports causes that already name the step only the maintainer can
// take. No diagnosis or ceiling recovery overrules them. Add new causes that
// only the maintainer can act on here. Each caller handles harness failures itself.
func ownsPath(cause string) bool {
	switch cause {
	case issue.CauseNeed, issue.CauseParent, issue.CauseUnassignedDrafts, issue.CauseSpend, issue.CauseCeiling, issue.CauseDesignReview:
		return true
	default:
		return false
	}
}

var statementCategories = []string{"access", "spend", issue.CategoryRequirement, "outside", issue.CategoryInstallation}

const (
	defectNone       = "none"        // the issue is not a fix for a defect in merged code
	defectMerged     = "merged"      // the issue fixes a defect in merged code
	defectFailsCheck = "fails_check" // a defect in merged code that fails a check on the default branch or the checks of several pull requests
)

func attemptAllowance(l issue.Ledger, role string, base int, openBlockers []int) int {
	if l.CeilingRemainder() != nil {
		if role == config.RolePlanner {
			return 1
		}
		return 2
	}
	credited := map[time.Time]bool{}
	for _, a := range l.SinceRelease() {
		if a.Outcome == issue.OutcomeDeferred && a.CeilingDiagnosis == nil && role != config.RolePlanner {
			blockers := a.RecordedBlockers()
			switch {
			case len(blockers) == 0:
				base++
			case !slices.ContainsFunc(blockers, func(n int) bool { return slices.Contains(openBlockers, n) }):
				base += 2
			}
		}
		if a.Replan == nil || credited[a.Replan.TriageStarted] {
			continue
		}
		credited[a.Replan.TriageStarted] = true
		switch role {
		case config.RolePlanner:
			base++
		case config.RoleImplementer:
			base++
			if len(a.RecordedBlockers()) > 0 {
				base++
			}
		}
	}
	return base
}

// readsReferences reports which roles are instructed to read another repository.
// Judging roles read the repository under review and their brief.
func readsReferences(role string) bool {
	return config.Declared(role).ReadsReferences
}

// refusedDecision records a decision that kindling could not carry out.
func refusedDecision(problem string) issue.Attempt {
	return issue.Attempt{Role: issue.RoleKindling, Outcome: issue.OutcomeRefused, Detail: problem, Started: time.Now()}
}

func renderPlan(p issue.Plan) string {
	var b strings.Builder
	fmt.Fprintf(&b, "**Kindling plan** by `%s`\n\n%s", p.Profile, issue.Neutralise(p.Text))
	return b.String()
}
