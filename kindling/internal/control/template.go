package control

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
	"github.com/katl-dev/orchestrator/roles"
)

// kindlingPathMention marks a follow-up whose change touches kindling/. The
// templates have no field for it, so kindling reads the title and body, and the
// role supplements tell the agent to write the path in this form.
const kindlingPathMention = "kindling/"

func mentionsKindling(title, body string) bool {
	return strings.Contains(title, kindlingPathMention) || strings.Contains(body, kindlingPathMention)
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
	FollowUps []followUp              `json:"follow_ups"`
	Need      *templateNeed           `json:"need"`
	Met       *templateMet            `json:"met"`
	Workflow  *roles.OperatorWorkflow `json:"workflow"`
}

type templateMet struct {
	Account    string   `json:"account"`
	References []string `json:"references"`
}

// templateNeed mirrors the template's need group. Fields that apply to one kind
// of need are null for the others.
type templateNeed struct {
	Kind      string   `json:"kind"`
	Missing   string   `json:"missing"`
	Blocks    *string  `json:"blocks"`
	Why       *string  `json:"why"`
	Issue     *int     `json:"issue"`
	Commands  []string `json:"commands"`
	Tried     *string  `json:"tried"`
	State     *string  `json:"state"`
	Concluded *string  `json:"concluded"`
	Suggest   *string  `json:"suggest"`
	Category  *string  `json:"category"`
	Scope     *string  `json:"scope"`
	Steps     *string  `json:"steps"`
}

// followUp mirrors the template's follow_up group, which names other follow-ups
// by key where a draft names them by position.
type followUp struct {
	Key         string                  `json:"key"`
	Title       string                  `json:"title"`
	Body        string                  `json:"body"`
	Kind        string                  `json:"kind"`
	Areas       []string                `json:"areas"`
	Parent      *int                    `json:"parent"`
	ParentDraft *string                 `json:"parent_draft"`
	After       []string                `json:"after"`
	BlockedBy   []int                   `json:"blocked_by"`
	Blocks      []int                   `json:"blocks"`
	Workflow    *roles.OperatorWorkflow `json:"workflow"`
}

func deref[T any](p *T) (v T) {
	if p != nil {
		v = *p
	}
	return v
}

// validationProblems lists what the template's validator refuses, one line per
// problem, each led by its path in the result.
func validationProblems(err error) []string {
	var invalid *roles.Invalid
	if !errors.As(err, &invalid) {
		return []string{"$: " + err.Error()}
	}
	problems := make([]string, 0, len(invalid.Problems))
	for _, p := range invalid.Problems {
		problems = append(problems, p.Path+": "+p.Message)
	}
	return problems
}

// addRequiredProperty adds one required top-level property to a role's result
// schema for a particular Kindling launch.
func addRequiredProperty(schema json.RawMessage, name string, property json.RawMessage) (json.RawMessage, error) {
	var object, properties map[string]json.RawMessage
	var required []string
	if err := json.Unmarshal(schema, &object); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(object["properties"], &properties); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(object["required"], &required); err != nil {
		return nil, err
	}
	properties[name] = property
	var err error
	if object["properties"], err = json.Marshal(properties); err != nil {
		return nil, err
	}
	if object["required"], err = json.Marshal(append(required, name)); err != nil {
		return nil, err
	}
	return json.Marshal(object)
}

// splitProperty reads a Kindling extension if present and strips it before
// validation against the shared template.
func splitProperty(raw json.RawMessage, name string, dst any) (json.RawMessage, []string) {
	var result map[string]json.RawMessage
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, []string{"$: " + err.Error()}
	}
	if field, ok := result[name]; ok {
		if err := json.Unmarshal(field, dst); err != nil {
			return nil, []string{name + ": " + err.Error()}
		}
		delete(result, name)
	}
	rest, err := json.Marshal(result)
	if err != nil {
		return nil, []string{"$: " + err.Error()}
	}
	return rest, nil
}

const consolidatedField = "consolidated"

func withConsolidated(schema json.RawMessage) (json.RawMessage, error) {
	return addRequiredProperty(schema, consolidatedField, json.RawMessage(`{"type":"array","items":{"type":"string"},"description":"Identifiers from the brief of optional consolidations made in the change. An empty array when none."}`))
}

// decodeImplementer validates an implementer result against its template and
// translates it into the result type the rest of kindling reads. A non-empty
// list of problems means the result is refused and the list says why.
func decodeImplementer(t *roles.Template, raw json.RawMessage, inForce []issue.Draft) (implementerResult, []string) {
	var ids []*string
	raw, problems := splitProperty(raw, consolidatedField, &ids)
	if len(problems) > 0 {
		return implementerResult{}, problems
	}
	var consolidated []string
	for i, id := range ids {
		if id == nil {
			return implementerResult{}, []string{fmt.Sprintf("%s[%d]: expected a string", consolidatedField, i)}
		}
		consolidated = append(consolidated, *id)
	}
	if err := t.Validate(raw, roles.Context{}); err != nil {
		return implementerResult{}, validationProblems(err)
	}
	var in templateResult
	if err := json.Unmarshal(raw, &in); err != nil {
		return implementerResult{}, []string{"$: " + err.Error()}
	}
	if in.Status == "workflow" {
		// The shared template admits discovery. Kindling uses its ordinary
		// repair turn to continue with the discovered route in the brief.
		return implementerResult{}, []string{"status: Kindling requires complete delivery within the turn. " +
			"Continue the work using this route, explain it in the delivery summary and return null for the top-level workflow. " +
			"If blocked, stop with a typed need.\n\n" + in.Workflow.Markdown()}
	}
	out := implementerResult{Status: in.Status, Summary: deref(in.Summary), Decisions: in.Decisions, Consolidated: consolidated}
	if in.Commit != nil {
		out.CommitSubject, out.CommitBody = in.Commit.Subject, in.Commit.Body
	}
	if len(in.Risks) > 0 {
		out.Summary += "\n\nRisks:\n- " + strings.Join(in.Risks, "\n- ")
	}
	drafts, problems := translateFollowUps("follow_ups", in.FollowUps, inForce)
	if len(problems) > 0 {
		return implementerResult{}, problems
	}
	out.Drafts = drafts
	if in.Need != nil {
		out.Need = translateNeed(*in.Need)
	}
	if in.Met != nil {
		out.Met = metClaim{Account: in.Met.Account, Refs: in.Met.References}
	}
	return out, nil
}

type templateReview struct {
	Summary      string            `json:"summary"`
	Findings     []templateFinding `json:"findings"`
	OpenDecision *string           `json:"open_decision"`
}

type templateFinding struct {
	Question    reviewpolicy.Question    `json:"question"`
	At          issue.Location           `json:"at"`
	Origin      reviewpolicy.Origin      `json:"origin"`
	Trigger     reviewpolicy.Trigger     `json:"trigger"`
	Consequence reviewpolicy.Consequence `json:"consequence"`
	Effect      string                   `json:"effect"`
	OnMain      string                   `json:"on_main"`
	Elsewhere   []issue.Location         `json:"elsewhere"`
	Evidence    string                   `json:"evidence"`
	Edit        []issue.TemplateLineEdit `json:"edit"`
	Title       string                   `json:"title"`
	DoneWhen    string                   `json:"done_when"`
	Carries     *string                  `json:"carries"`
}

type finderFinding struct {
	templateFinding
	Facts reviewpolicy.Facts
}

type reviewerResult struct {
	Summary      string
	Findings     []finderFinding
	OpenDecision bool
}

func reviewContext(earlier *issue.Review) roles.Context {
	c := roles.Context{LaterRound: earlier != nil}
	if earlier != nil {
		c.EarlierFindings = len(earlier.Findings)
	}
	return c
}

var findingEditPath = regexp.MustCompile(`^(findings\[[0-9]+\]\.edit)(\[|\.|$)`)

func reviewerValidationProblems(err error) []string {
	problems := validationProblems(err)
	var invalid *roles.Invalid
	if !errors.As(err, &invalid) {
		return problems
	}
	seen := make(map[string]bool)
	for _, p := range invalid.Problems {
		match := findingEditPath.FindStringSubmatch(p.Path)
		if match == nil || seen[match[1]] {
			continue
		}
		seen[match[1]] = true
		problems = append(problems, match[1]+": Correct the edit or, if the finding is cosmetic, keep the finding and its cosmetic consequence with `edit: null`.")
	}
	return problems
}

// decodeReviewer validates the result and reads the facts the finder reported.
func decodeReviewer(t *roles.Template, raw json.RawMessage, c roles.Context) (reviewerResult, []string) {
	if err := t.Validate(raw, c); err != nil {
		return reviewerResult{}, reviewerValidationProblems(err)
	}
	var in templateReview
	if err := json.Unmarshal(raw, &in); err != nil {
		return reviewerResult{}, []string{"$: " + err.Error()}
	}
	out := reviewerResult{Summary: in.Summary, OpenDecision: in.OpenDecision != nil}
	if in.OpenDecision != nil {
		out.Summary += "\n\n" + *in.OpenDecision
	}
	for i, f := range in.Findings {
		facts := reviewpolicy.Facts{
			Question: f.Question, Origin: f.Origin, Trigger: f.Trigger,
			Consequence: f.Consequence,
		}
		for j, site := range f.Elsewhere {
			// The checker reads the cited sites. Here the cited line is
			// the only bound available.
			location, err := field.NewLocation(site.Path, site.Line, func(string) (int, bool) { return site.Line, true })
			if err != nil {
				return reviewerResult{}, []string{fmt.Sprintf("findings[%d].elsewhere[%d]: %v", i, j, err)}
			}
			facts.Elsewhere = append(facts.Elsewhere, location)
		}
		out.Findings = append(out.Findings, finderFinding{templateFinding: f, Facts: facts})
	}
	return out, nil
}

type templateCheck struct {
	Finding     string                   `json:"finding"`
	Holds       string                   `json:"holds"`
	Reason      string                   `json:"reason"`
	Origin      reviewpolicy.Origin      `json:"origin"`
	Trigger     reviewpolicy.Trigger     `json:"trigger"`
	Consequence reviewpolicy.Consequence `json:"consequence"`
	Confirmed   []issue.Location         `json:"confirmed"`
	Duplicate   *string                  `json:"duplicate"`
	Group       *string                  `json:"group"`
}

type findingCheck struct {
	reviewpolicy.Check
	Holds     bool
	Reason    string
	Duplicate string
	Group     string
}

// decodeChecker returns the validated checks in finder order.
func decodeChecker(t *roles.Template, raw json.RawMessage, c roles.Context) ([]findingCheck, []string) {
	if err := t.Validate(raw, c); err != nil {
		return nil, validationProblems(err)
	}
	var in struct {
		Checks []templateCheck `json:"checks"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, []string{"$: " + err.Error()}
	}
	checks := make([]findingCheck, len(c.Elsewhere))
	for _, entry := range in.Checks {
		number, _ := strconv.Atoi(entry.Finding) // validated as a finding number
		check := findingCheck{
			Check: reviewpolicy.Check{Origin: entry.Origin, Trigger: entry.Trigger, Consequence: entry.Consequence},
			Holds: entry.Holds == "yes", Reason: entry.Reason,
			Duplicate: deref(entry.Duplicate), Group: deref(entry.Group),
		}
		for _, site := range c.Elsewhere[number-1] {
			if slices.Contains(entry.Confirmed, issue.Location{Path: site.Path(), Line: site.Line()}) {
				check.Confirmed = append(check.Confirmed, site)
			}
		}
		checks[number-1] = check
	}
	return checks, nil
}

func decodeRequirementAnswer(template *roles.Template, raw json.RawMessage) (*issue.RequirementAnswer, []string) {
	if err := template.Validate(raw, roles.Context{}); err != nil {
		return nil, validationProblems(err)
	}
	var answer issue.RequirementAnswer
	if err := json.Unmarshal(raw, &answer); err != nil {
		return nil, []string{err.Error()}
	}
	return &answer, nil
}

// translateNeed maps the template's need onto the Need kindling stores and
// acts on, with the meanings its fields document.
func translateNeed(in templateNeed) issue.Need {
	n := issue.Need{
		Kind: in.Kind, Summary: in.Missing, Issue: deref(in.Issue), Tools: in.Commands,
		State: deref(in.State), Suggest: deref(in.Suggest), Category: deref(in.Category), Scope: deref(in.Scope), Do: deref(in.Steps),
	}
	switch in.Kind {
	case issue.NeedHandover:
		n.What, n.Why = deref(in.Tried), deref(in.Concluded)
	case issue.NeedEnvironment:
		// The template asks an environment need for nothing but the commands.
		n.What = in.Missing
		n.Why = "The development shell lacks " + strings.Join(in.Commands, ", ") + "."
	default:
		n.What, n.Why = deref(in.Blocks), deref(in.Why)
	}
	return n
}

// translateFollowUps turns follow-ups into drafts. A key in parent_draft or
// after becomes the one-based position of an earlier follow-up, and one that
// names no earlier follow-up is refused with its path under prefix. What a
// draft must satisfy to be filed is left to checkDrafts.
//
// Deliberate duplication: findingDraft in kindling/internal/control/review.go
// renders drafts from verified findings. This path preserves the author's
// draft text and metadata. Revisit if both sources need the same body layout
// or a third role produces drafts.
func translateFollowUps(prefix string, in []followUp, inForce []issue.Draft) ([]issue.Draft, []string) {
	var problems []string
	positions := map[string]int{}
	drafts := make([]issue.Draft, 0, len(in))
	for i, f := range in {
		earlier := func(path, key string) int {
			at, ok := positions[key]
			if !ok {
				problems = append(problems, fmt.Sprintf("%s[%d].%s: %q names no earlier follow-up", prefix, i, path, key))
			}
			return at
		}
		d := issue.Draft{
			Key: f.Key, Title: f.Title, Body: f.Body, Kind: f.Kind,
			Areas: nonNil(f.Areas), Parent: deref(f.Parent),
			After: []int{}, BlockedBy: nonNil(f.BlockedBy), Blocks: nonNil(f.Blocks),
			KindlingChange: mentionsKindling(f.Title, f.Body),
			Workflow:       f.Workflow,
		}
		// The template has no field for the classification. A follow-up returned
		// unchanged keeps what was recorded for its key, true or false, because a
		// fixer may have set it against the text. Any other follow-up is
		// classified from its current title and body alone.
		if i := slices.IndexFunc(inForce, func(k issue.Draft) bool {
			return k.Key == f.Key && k.Title == f.Title && k.Body == f.Body
		}); i >= 0 {
			d.KindlingChange = inForce[i].KindlingChange
		}
		if f.ParentDraft != nil {
			d.ParentDraft = earlier("parent_draft", *f.ParentDraft)
		}
		for j, key := range f.After {
			d.After = append(d.After, earlier(fmt.Sprintf("after[%d]", j), key))
		}
		if _, used := positions[f.Key]; !used {
			positions[f.Key] = i + 1
		}
		drafts = append(drafts, d)
	}
	if len(problems) > 0 {
		return nil, problems
	}
	return drafts, nil
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

// renderFollowUps is translateFollowUps reversed: the drafts in the form of the
// template's follow_up group, with each position named by its draft's key, so
// that a brief shows an agent what its result is to contain.
func renderFollowUps(drafts []issue.Draft) []map[string]any {
	keys := func(positions []int) []string {
		out := []string{}
		for _, p := range positions {
			out = append(out, drafts[p-1].Key)
		}
		return out
	}
	out := make([]map[string]any, 0, len(drafts))
	for _, d := range drafts {
		f := map[string]any{
			"key": d.Key, "title": d.Title, "body": d.Body, "kind": d.Kind,
			"areas": nonNil(d.Areas), "parent": nil, "parent_draft": nil,
			"after": keys(d.After), "blocked_by": nonNil(d.BlockedBy), "blocks": nonNil(d.Blocks),
			"workflow": d.Workflow,
		}
		if d.Parent != 0 {
			f["parent"] = d.Parent
		}
		if d.ParentDraft != 0 {
			f["parent_draft"] = drafts[d.ParentDraft-1].Key
		}
		out = append(out, f)
	}
	return out
}
