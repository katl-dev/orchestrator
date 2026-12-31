package author

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/roles"
)

type MetClaim struct {
	Account string   `json:"account"`
	Refs    []string `json:"refs"`
}

type ImplementerResult struct {
	roles.AuthorOwnership
	Status        string      `json:"status"`
	Summary       string      `json:"summary"`
	CommitSubject string      `json:"commit_subject"`
	CommitBody    string      `json:"commit_body"`
	Need          ledger.Need `json:"need"`
	// Drafts is what the drafting schema adds: the designer's issues, or the
	// follow-ups of an implementer or a fixer.
	Drafts       issue.DraftSet        `json:"drafts,omitempty"`
	Met          MetClaim              `json:"met,omitzero"`
	Decisions    []roles.DecisionGroup `json:"decisions,omitzero"`
	Consolidated []string              `json:"consolidated,omitempty"`
}

type InvestigatorResult struct {
	Status        string            `json:"status"` // done or stopped
	Answer        string            `json:"answer"` // answered or inconclusive
	Summary       string            `json:"summary"`
	CommitSubject string            `json:"commit_subject"`
	CommitBody    string            `json:"commit_body"`
	Followups     []ledger.Followup `json:"followups"`
	Need          ledger.Need       `json:"need"`
}

// templateResult mirrors the implementer template's result. Template.Validate
// has checked the document's shape before it is decoded into this type, so a
// null here is one the template allows.
type templateResult struct {
	Status  string  `json:"status"`
	Summary *string `json:"summary"`
	Commit  *struct {
		Subject string `json:"subject"`
		Body    string `json:"body"`
	} `json:"commit"`
	Risks     []string                `json:"risks"`
	Decisions []roles.DecisionGroup   `json:"decisions"`
	FollowUps []answers.FollowUp      `json:"follow_ups"`
	Need      *answers.Need           `json:"need"`
	Met       *templateMet            `json:"met"`
	Workflow  *roles.OperatorWorkflow `json:"workflow"`
}

type templateMet struct {
	Account    string   `json:"account"`
	References []string `json:"references"`
}

const consolidatedField = "consolidated"

// ImplementerSchema extends the shared template with Kindling's fields.
func ImplementerSchema(schema json.RawMessage) (json.RawMessage, error) {
	extended, err := answers.AddRequiredProperty(schema, consolidatedField, json.RawMessage(`{"type":"array","items":{"type":"string"},"description":"Identifiers from the brief of optional consolidations made in the change. An empty array when none."}`))
	if err != nil {
		return nil, err
	}
	return answers.WithOwnership(extended, true)
}

// DecodeImplementer validates an implementer result against its template and
// translates it into the result type the rest of kindling reads. A non-empty
// list of problems means the result is refused and the list says why.
func DecodeImplementer(t *roles.Template, raw json.RawMessage, inForce []issue.Draft) (ImplementerResult, []string) {
	var ids []*string
	raw, problems := answers.SplitProperty(raw, consolidatedField, &ids)
	if len(problems) > 0 {
		return ImplementerResult{}, problems
	}
	var consolidated []string
	for i, id := range ids {
		if id == nil {
			return ImplementerResult{}, []string{fmt.Sprintf("%s[%d]: expected a string", consolidatedField, i)}
		}
		consolidated = append(consolidated, *id)
	}
	account, raw, problems := answers.SplitOwnership(raw)
	if len(problems) > 0 {
		return ImplementerResult{}, problems
	}
	var header struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(raw, &header); err != nil {
		return ImplementerResult{}, []string{"$: " + err.Error()}
	}
	problems = accountProblems(account, header.Status)
	if err := t.Validate(raw, roles.Context{}); err != nil {
		problems = append(answers.Problems(err), problems...)
	}
	if len(problems) > 0 {
		return ImplementerResult{}, problems
	}
	var in templateResult
	if err := json.Unmarshal(raw, &in); err != nil {
		return ImplementerResult{}, []string{"$: " + err.Error()}
	}
	if in.Status == "workflow" {
		// The shared template admits discovery. Kindling uses its ordinary
		// repair turn to continue with the discovered route in the brief.
		return ImplementerResult{}, []string{"status: Kindling requires complete delivery within the turn. " +
			"Continue the work using this route, explain it in the delivery summary and return null for the top-level workflow. " +
			"If blocked, stop with a typed need.\n\n" + in.Workflow.Markdown()}
	}
	out := ImplementerResult{AuthorOwnership: account, Status: in.Status, Summary: answers.Deref(in.Summary), Decisions: in.Decisions, Consolidated: consolidated}
	if in.Commit != nil {
		out.CommitSubject, out.CommitBody = in.Commit.Subject, in.Commit.Body
	}
	if len(in.Risks) > 0 {
		out.Summary += "\n\nRisks:\n- " + strings.Join(in.Risks, "\n- ")
	}
	drafts, problems := answers.TranslateFollowUps("follow_ups", in.FollowUps, inForce)
	if len(problems) > 0 {
		return ImplementerResult{}, problems
	}
	out.Drafts = drafts
	if in.Need != nil {
		out.Need = answers.TranslateNeed(*in.Need)
	}
	if in.Met != nil {
		out.Met = MetClaim{Account: in.Met.Account, Refs: in.Met.References}
	}
	return out, nil
}
