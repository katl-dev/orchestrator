package triage

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/control/brief"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/review"
)

type replacementEvidence interface {
	ScopeEvidence(context.Context, issue.Snapshot) (*ledger.ScopeEvidence, error)
	ReplacementDiff(context.Context, string, int, *ledger.ScopeEvidence) (string, error)
}

// WithReplacementEvidence gives restricted triage access to the read-only
// observations already used by diagnosis.
func (j *Job) WithReplacementEvidence(e replacementEvidence) *Job {
	j.replacement = e
	return j
}

func (j ordered) reviewedReplacement(ctx context.Context, o issue.Snapshot, work jobs.Work) (*ledger.ReplacementOffer, string, error) {
	d := j.ScopeDiagnosis
	cap := j.cfg().Limits.FiledDrafts
	if !j.Restricted || j.replacement == nil || d == nil || d.ScopeVerdict != ledger.ScopeDivide ||
		d.Scope == nil || d.Scope.Source.Target == "" || !o.MatchesDiagnosisScope(*d) || !d.Scope.Source.Reviewed ||
		cap < 2 || o.PR == nil || !o.PR.HeadIn(j.cfg().Repo) || o.Ledger.OfferedReviewedReplacement() {
		return nil, "", nil
	}
	if _, err := issues.DeriveFilingOrigin(issues.FileReviewedReplacementPart,
		issues.FilingOrigin{Generation: o.Generation, SplitDepth: o.SplitDepth}, j.DivisionAllowance); err != nil {
		return nil, "", nil
	}
	if !o.ReadablePlan() && !j.Direct {
		return nil, "", nil
	}
	latest := o.ScopeReview()
	if latest == nil || latest.CheckerStarted.IsZero() || latest.Carried != nil {
		return nil, "", nil
	}
	var findings []issues.ScopeFinding
	for _, f := range latest.Findings {
		if f.Severity == issue.SeverityBlocking && f.Disposition == "" {
			return nil, "", nil
		}
		if f.Disposition != review.Block {
			continue
		}
		id := latest.ScopeFindingID(f)
		if id == "" || f.Verified == nil {
			return nil, "", nil
		}
		findings = append(findings, issues.ScopeFinding{ID: id, Disposition: f.Disposition})
	}
	e, err := j.replacement.ScopeEvidence(ctx, o)
	if err != nil || e == nil || e.Base == "" {
		return nil, "", err
	}
	for _, r := range e.Rejections {
		if !r.Known || !slices.ContainsFunc(o.Reviews, func(review issue.Review) bool {
			return review.Started.Equal(r.Review) && !review.CheckerStarted.IsZero()
		}) {
			return nil, "", nil
		}
	}
	patch, err := j.replacement.ReplacementDiff(ctx, work.Dir(), o.Issue.Number, e)
	if patch == "" || err != nil {
		return nil, "", err
	}
	return &ledger.ReplacementOffer{
		Source:     e.Source,
		Repository: j.cfg().Repo,
		Base:       e.Base,
		Diagnosis:  d.ScopeReason,
		Findings:   findings,
		Allowance:  j.DivisionAllowance,
		FilingCap:  cap,
	}, patch, nil
}

func writeReplacementBrief(b *brief.Brief, o issue.Snapshot, offer *ledger.ReplacementOffer) {
	source := offer.Source
	b.Text("Reviewed replacement evidence for source revision %s, PR #%d, base %s (%s), head %s. Read the full admitted patch in /launch/diff.patch.",
		source.Issue, source.PR, source.Target, offer.Base, source.Head)
	b.Text("Scope diagnosis: %s", offer.Diagnosis)
	if o.ReadablePlan() {
		b.Text("Plan for the reviewed delivery:\n%s", o.Plan.Text)
	} else {
		b.Text("Direct assignment: deliver all of the admitted issue above.")
	}
	b.Text("Acceptance items in source order:")
	for _, item := range issues.AcceptanceItems(issue.StripMarkers(o.Issue.Body), issue.DoneWhenName) {
		b.Text("%d. %s", item.Number, item.Text)
	}
	b.Text("Checked reviews in this scope:")
	for _, r := range o.Reviews {
		if !r.PlanStarted.Equal(o.PlanScope()) || !r.MatchesRequirement(o.Ledger) || r.Carried != nil {
			continue
		}
		b.Text("Review %s of %s (checker %s):\n%s", r.Started.Format(time.RFC3339Nano), r.Head, r.CheckerStarted.Format(time.RFC3339Nano), issue.RenderReview(r))
		for _, f := range r.Findings {
			b.Text("Finding %s, final disposition %s: %s", r.ScopeFindingID(f), f.Disposition, f.Body)
		}
	}
	var ids []string
	for _, f := range offer.Findings {
		ids = append(ids, f.ID)
	}
	b.Text("Assign the current checked blockers exactly once: %s.", fmt.Sprint(ids))
}

// decodeReplacement refuses model-supplied fields outside the recorded
// replacement contract, even when the harness only returns plain JSON.
func decodeReplacement(data json.RawMessage, answer *ledger.Triage) error {
	var result struct {
		ledger.Triage
		FirstOnly json.RawMessage `json:"first_only"`
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&result); err != nil {
		return err
	}
	if string(result.FirstOnly) != "null" {
		return fmt.Errorf("first_only must be null for a reviewed replacement")
	}
	*answer = result.Triage
	return nil
}

func replacementSchema() json.RawMessage {
	schema := strings.Replace(string(Schema), `"moved_outcome"],`, `"moved_outcome", "parts", "criteria", "requirements", "findings", "first_only"],`, 1)
	return json.RawMessage(strings.Replace(schema, `"reason": {"type": "string"},`, `"reason": {"type": "string"},
    "first_only": {"type": "null"},
    "parts": {"type":["array","null"], "items":{"type":"object","additionalProperties":false,"required":["key","draft","outcome","design"],"properties":{
      "key":{"type":"string"},"outcome":{"type":"string"},"design":{"type":"string"},
      "draft":{"type":"object","additionalProperties":false,"required":["kind","title","body","defect","kindling_change","workflow"],"properties":{
        "kind":{"type":"string","enum":["task"]},"title":{"type":"string"},"body":{"type":"string"},
        "defect":{"type":"string","enum":["none","merged","fails_check"]},"kindling_change":{"type":"boolean"},
        "workflow":{"type":["object","null"],"additionalProperties":false,"required":["start","commands","progress","errors","end"],"properties":{
          "start":{"type":"string"},"commands":{"type":"string"},"progress":{"type":"string"},"errors":{"type":"string"},"end":{"type":"string"}
        }}
      }}
    }}},
    "criteria":{"type":["array","null"],"items":{"type":"object","additionalProperties":false,"required":["item","quote","part_key"],"properties":{"item":{"type":"integer"},"quote":{"type":"string"},"part_key":{"type":"string"}}}},
    "requirements":{"type":["array","null"],"items":{"type":"object","additionalProperties":false,"required":["quote","part_keys"],"properties":{"quote":{"type":"string"},"part_keys":{"type":"array","items":{"type":"string"}}}}},
    "findings":{"type":["array","null"],"items":{"type":"object","additionalProperties":false,"required":["finding_id","part_key","case"],"properties":{"finding_id":{"type":"string"},"part_key":{"type":"string"},"case":{"type":"string"}}}},
`, 1))
}
