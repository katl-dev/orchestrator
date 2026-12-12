package control

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/katl-dev/orchestrator/field"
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
	Risks     []string      `json:"risks"`
	FollowUps []followUp    `json:"follow_ups"`
	Need      *templateNeed `json:"need"`
	Met       *templateMet  `json:"met"`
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
	Steps     *string  `json:"steps"`
}

// followUp mirrors the template's follow_up group, which names other follow-ups
// by key where a draft names them by position.
type followUp struct {
	Key         string   `json:"key"`
	Title       string   `json:"title"`
	Body        string   `json:"body"`
	Kind        string   `json:"kind"`
	Areas       []string `json:"areas"`
	Parent      *int     `json:"parent"`
	ParentDraft *string  `json:"parent_draft"`
	Accepts     *string  `json:"accepts"`
	After       []string `json:"after"`
	BlockedBy   []int    `json:"blocked_by"`
	Blocks      []int    `json:"blocks"`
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

// decodeImplementer validates an implementer result against its template and
// translates it into the result type the rest of kindling reads. A non-empty
// list of problems means the result is refused and the list says why.
func decodeImplementer(t *roles.Template, raw json.RawMessage, inForce []draft) (implementerResult, []string) {
	if err := t.Validate(raw, roles.Context{}); err != nil {
		return implementerResult{}, validationProblems(err)
	}
	var in templateResult
	if err := json.Unmarshal(raw, &in); err != nil {
		return implementerResult{}, []string{"$: " + err.Error()}
	}
	out := implementerResult{Status: in.Status, Summary: deref(in.Summary)}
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
	FollowUps    []followUp        `json:"follow_ups"`
}

type templateFinding struct {
	Question    reviewpolicy.Question    `json:"question"`
	At          Location                 `json:"at"`
	Origin      reviewpolicy.Origin      `json:"origin"`
	Trigger     reviewpolicy.Trigger     `json:"trigger"`
	Consequence reviewpolicy.Consequence `json:"consequence"`
	Effect      string                   `json:"effect"`
	OnMain      string                   `json:"on_main"`
	Elsewhere   []Location               `json:"elsewhere"`
	Evidence    string                   `json:"evidence"`
	Edit        []templateLineEdit       `json:"edit"`
	Title       string                   `json:"title"`
	DoneWhen    string                   `json:"done_when"`
	Carries     *string                  `json:"carries"`
}

type templateLineEdit struct {
	At      Location `json:"at"`
	Text    *string  `json:"text"`
	Replace []string `json:"replace"`
}

// decodeReviewer validates the result before translating it into the findings
// kindling settles, records and files at merge.
func decodeReviewer(t *roles.Template, raw json.RawMessage, earlier *Review) (reviewerResult, []string) {
	c := roles.Context{LaterRound: earlier != nil}
	var inForce []draft
	if earlier != nil {
		c.EarlierFindings = len(earlier.Findings)
		inForce = followUpDrafts(earlier.Findings)
	}
	if err := t.Validate(raw, c); err != nil {
		return reviewerResult{}, validationProblems(err)
	}
	var in templateReview
	if err := json.Unmarshal(raw, &in); err != nil {
		return reviewerResult{}, []string{"$: " + err.Error()}
	}
	drafts, problems := translateFollowUps("follow_ups", in.FollowUps, inForce)
	if len(problems) > 0 {
		return reviewerResult{}, problems
	}
	out := reviewerResult{Summary: in.Summary, Findings: make([]Finding, 0, len(in.Findings)+len(drafts))}
	if in.OpenDecision != nil {
		out.Summary += "\n\n" + *in.OpenDecision
	}
	dispositions := make([]reviewpolicy.Disposition, 0, len(in.Findings))
	for i, f := range in.Findings {
		facts := reviewpolicy.Facts{
			Question: f.Question, Origin: f.Origin, Trigger: f.Trigger,
			Consequence: f.Consequence, HasEdit: len(f.Edit) > 0,
		}
		for j, site := range f.Elsewhere {
			// Kindling classifies the reported sites without checking them
			// against main. The cited line is the only bound available here.
			location, err := field.NewLocation(site.Path, site.Line, func(string) (int, bool) { return site.Line, true })
			if err != nil {
				return reviewerResult{}, []string{fmt.Sprintf("findings[%d].elsewhere[%d]: %v", i, j, err)}
			}
			facts.Elsewhere = append(facts.Elsewhere, location)
		}
		disposition := reviewpolicy.Decide(facts).Disposition
		dispositions = append(dispositions, disposition)
		severity, ground := severityNit, ""
		if disposition == reviewpolicy.Block {
			severity = severityBlocking
			switch f.Question {
			case reviewpolicy.DoneWhen:
				ground = groundDoneWhen
			case reviewpolicy.Rule:
				ground = groundRule
			default:
				ground = groundRegression
			}
		}
		var carries int
		if f.Carries != nil {
			// Validation checked that this names an earlier finding.
			carries, _ = strconv.Atoi(*f.Carries)
		}
		out.Findings = append(out.Findings, Finding{
			Location: f.At, Severity: severity, Ground: ground, Carries: carries, Body: f.Effect + "\n\n" + f.Evidence,
		})
	}
	out.Verdict = string(reviewpolicy.VerdictOf(dispositions, in.OpenDecision != nil))
	for _, d := range drafts {
		out.Findings = append(out.Findings, Finding{Severity: severityFollowUp, Body: d.Title, Draft: &d})
	}
	return out, nil
}

// translateNeed maps the template's need onto the Need kindling stores and
// acts on, with the meanings its fields document.
func translateNeed(in templateNeed) Need {
	n := Need{
		Kind: in.Kind, Summary: in.Missing, Issue: deref(in.Issue), Tools: in.Commands,
		State: deref(in.State), Suggest: deref(in.Suggest), Category: deref(in.Category), Do: deref(in.Steps),
	}
	switch in.Kind {
	case needHandover:
		n.What, n.Why = deref(in.Tried), deref(in.Concluded)
	case needEnvironment:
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
func translateFollowUps(prefix string, in []followUp, inForce []draft) ([]draft, []string) {
	var problems []string
	positions := map[string]int{}
	drafts := make([]draft, 0, len(in))
	for i, f := range in {
		earlier := func(path, key string) int {
			at, ok := positions[key]
			if !ok {
				problems = append(problems, fmt.Sprintf("%s[%d].%s: %q names no earlier follow-up", prefix, i, path, key))
			}
			return at
		}
		d := draft{
			Key: f.Key, Title: f.Title, Body: f.Body, Kind: f.Kind,
			Areas: nonNil(f.Areas), Parent: deref(f.Parent), Accepts: deref(f.Accepts) == "yes",
			After: []int{}, BlockedBy: nonNil(f.BlockedBy), Blocks: nonNil(f.Blocks),
			KindlingChange: mentionsKindling(f.Title, f.Body),
		}
		// The template has no field for the classification. A follow-up returned
		// unchanged keeps what was recorded for its key, true or false, because a
		// fixer may have set it against the text. Any other follow-up is
		// classified from its current title and body alone.
		if i := slices.IndexFunc(inForce, func(k draft) bool {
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
func renderFollowUps(drafts []draft) []map[string]any {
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
			"areas": nonNil(d.Areas), "parent": nil, "parent_draft": nil, "accepts": nil,
			"after": keys(d.After), "blocked_by": nonNil(d.BlockedBy), "blocks": nonNil(d.Blocks),
		}
		if d.Parent != 0 {
			f["parent"] = d.Parent
		}
		if d.ParentDraft != 0 {
			f["parent_draft"] = drafts[d.ParentDraft-1].Key
		}
		if d.Kind == draftTask {
			f["accepts"] = "no"
			if d.Accepts {
				f["accepts"] = "yes"
			}
		}
		out = append(out, f)
	}
	return out
}
