package control

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/katl-dev/orchestrator/roles"
)

type templateFollowUp struct {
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

type implementerTemplateResult struct {
	Status  string  `json:"status"`
	Summary *string `json:"summary"`
	Commit  *struct {
		Subject string `json:"subject"`
		Body    string `json:"body"`
	} `json:"commit"`
	Risks     []string           `json:"risks"`
	FollowUps []templateFollowUp `json:"follow_ups"`
	Need      *templateNeed      `json:"need"`
}

type templateFinding struct {
	At struct {
		Path string `json:"path"`
		Line int    `json:"line"`
	} `json:"at"`
	Severity string  `json:"severity"`
	Origin   string  `json:"origin"`
	Ground   *string `json:"ground"`
	Carries  *string `json:"carries"`
	Body     string  `json:"body"`
}

type reviewerTemplateResult struct {
	Verdict   string             `json:"verdict"`
	Summary   string             `json:"summary"`
	Findings  []templateFinding  `json:"findings"`
	FollowUps []templateFollowUp `json:"follow_ups"`
}

func decodeTemplate(t *roles.Template, raw json.RawMessage, c roles.Context, into any) []string {
	if err := t.Validate(raw, c); err != nil {
		var invalid *roles.Invalid
		if errors.As(err, &invalid) {
			problems := make([]string, 0, len(invalid.Problems))
			for _, p := range invalid.Problems {
				problems = append(problems, p.Path+": "+p.Message)
			}
			return problems
		}
		return []string{err.Error()}
	}
	if err := json.Unmarshal(raw, into); err != nil {
		return []string{err.Error()}
	}
	return nil
}

func draftsOf(path string, ups []templateFollowUp) ([]draft, []string) {
	var drafts []draft
	var problems []string
	earlier := make(map[string]int, len(ups))
	for i, up := range ups {
		position := func(field, key string) int {
			n, ok := earlier[key]
			if !ok {
				problems = append(problems, fmt.Sprintf("%s[%d].%s: %q is not the key of an earlier follow-up", path, i, field, key))
			}
			return n
		}
		d := draft{
			Key: up.Key, Title: up.Title, Body: up.Body, Kind: up.Kind,
			Areas: up.Areas, BlockedBy: up.BlockedBy, Blocks: up.Blocks,
			Accepts: up.Accepts != nil && *up.Accepts == "yes",
		}
		if up.Parent != nil {
			d.Parent = *up.Parent
		}
		if up.ParentDraft != nil {
			d.ParentDraft = position("parent_draft", *up.ParentDraft)
		}
		for j, key := range up.After {
			d.After = append(d.After, position(fmt.Sprintf("after[%d]", j), key))
		}
		drafts = append(drafts, d)
		earlier[up.Key] = i + 1
	}
	return drafts, problems
}

func (r implementerTemplateResult) kindling() (implementerResult, []string) {
	if r.Status == outcomeStopped {
		n := r.Need
		need := Need{Kind: n.Kind, Summary: n.Missing, Tools: n.Commands}
		if n.Issue != nil {
			need.Issue = *n.Issue
		}
		switch n.Kind {
		case needEnvironment:
			var problems []string
			for i, command := range n.Commands {
				if !toolName.MatchString(command) {
					problems = append(problems, fmt.Sprintf("need.commands[%d]: %q is not a command name", i, command))
				}
			}
			if len(problems) > 0 {
				return implementerResult{}, problems
			}
		case needHandover:
			need.What, need.Why, need.State, need.Suggest = *n.Tried, *n.Concluded, *n.State, *n.Suggest
		case needMaintainer:
			need.What, need.Why, need.Category, need.Do = *n.Blocks, *n.Why, *n.Category, *n.Steps
		case needPrerequisite, needDesign:
			need.What, need.Why = *n.Blocks, *n.Why
		}
		return implementerResult{Status: outcomeStopped, Need: need}, nil
	}
	summary := *r.Summary
	if len(r.Risks) != 0 {
		summary += "\n\n**Open risks**\n- " + strings.Join(r.Risks, "\n- ")
	}
	drafts, problems := draftsOf("follow_ups", r.FollowUps)
	return implementerResult{
		Status: "done", Summary: summary, CommitSubject: r.Commit.Subject, CommitBody: r.Commit.Body, Drafts: drafts,
	}, problems
}

func (r reviewerTemplateResult) kindling() (reviewerResult, []string) {
	findings := make([]Finding, 0, len(r.Findings)+len(r.FollowUps))
	for _, f := range r.Findings {
		found := Finding{Path: f.At.Path, Line: f.At.Line, Severity: f.Severity, Body: f.Body}
		if f.Ground != nil {
			found.Ground = *f.Ground
		}
		if f.Carries != nil {
			// Validation has checked the number against the earlier review.
			found.Carries, _ = strconv.Atoi(*f.Carries)
		}
		findings = append(findings, found)
	}
	drafts, problems := draftsOf("follow_ups", r.FollowUps)
	for _, d := range drafts {
		findings = append(findings, Finding{Severity: severityFollowUp, Draft: &d})
	}
	return reviewerResult{Verdict: r.Verdict, Summary: r.Summary, Findings: findings}, problems
}
