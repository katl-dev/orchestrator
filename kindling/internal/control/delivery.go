package control

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/sandbox"
)

// draftItemSchema is the schema of one draft, shared by every result that
// carries drafts so that they cannot drift.
const draftItemSchema = `{
          "type": "object",
          "additionalProperties": false,
          "required": ["key", "title", "body", "kind", "areas", "parent", "parent_draft", "accepts", "after", "blocked_by", "blocks", "kindling_change"],
          "properties": {
            "key": {"type": "string"},
            "title": {"type": "string"},
            "body": {"type": "string"},
            "kind": {"type": "string", "enum": [KINDS]},
            "areas": {"type": "array", "items": {"type": "string"}},
            "parent": {"type": "integer"},
            "parent_draft": {"type": "integer"},
            "accepts": {"type": "boolean"},
            "after": {"type": "array", "items": {"type": "integer"}},
            "blocked_by": {"type": "array", "items": {"type": "integer"}},
            "blocks": {"type": "array", "items": {"type": "integer"}},
            "kindling_change": {"type": "boolean"}
          }
        }`

const needSchema = `{
	"type": "object",
	"additionalProperties": false,
	"required": ["kind", "summary", "what", "why", "issue", "tools", "state", "suggest", "category", "do"],
	"properties": {
		"kind": {"type": "string", "enum": ["", "` + needEnvironment + `", "` + needHandover + `", "` + needPrerequisite + `", "` + needDesign + `", "` + needMaintainer + `"]},
		"summary": {"type": "string"},
		"what": {"type": "string"},
		"why": {"type": "string"},
		"issue": {"type": "integer"},
		"tools": {"type": "array", "items": {"type": "string"}},
		"state": {"type": "string"},
		"suggest": {"type": "string"},
		"category": {"type": "string"},
		"do": {"type": "string"}
	}
}`

const metProperty = `"met": {"type": "object", "additionalProperties": false, "required": ["account", "refs"], "properties": {"account": {"type": "string"}, "refs": {"type": "array", "items": {"type": "string"}}}}`

const locationSchema = `{
  "type": "object",
  "additionalProperties": false,
  "required": ["path", "line"],
  "properties": {"path": {"type": "string"}, "line": {"type": "integer"}}
}`

const rangeSchema = `{
  "type": "object",
  "additionalProperties": false,
  "required": ["path", "line", "lines"],
  "properties": {"path": {"type": "string"}, "line": {"type": "integer"}, "lines": {"type": "integer"}}
}`

var scoutSchema = json.RawMessage(strings.NewReplacer("RANGE_ITEM", rangeSchema, "LOCATION_ITEM", locationSchema).Replace(`{
  "type": "object",
  "additionalProperties": false,
  "required": ["searched", "candidates"],
  "properties": {
    "searched": {"type": "array", "items": {"type": "string"}},
    "candidates": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["added", "does", "sites", "designs"],
        "properties": {
          "added": RANGE_ITEM,
          "does": {"type": "string"},
          "sites": {
            "type": "array",
            "items": {
              "type": "object",
              "additionalProperties": false,
              "required": ["at", "does", "used", "callers", "differs"],
              "properties": {
                "at": RANGE_ITEM,
                "does": {"type": "string"},
                "used": {"type": "string"},
                "callers": {"type": "array", "items": LOCATION_ITEM},
                "differs": {"type": "string"}
              }
            }
          },
          "designs": {"type": "array", "items": LOCATION_ITEM}
        }
      }
    }
  }
}`))

var architectureSchema = json.RawMessage(strings.ReplaceAll(`{
  "type": "object",
  "additionalProperties": false,
  "required": ["status", "more", "summary", "instances"],
  "properties": {
    "status": {"type": "string", "enum": ["judged", "more"]},
    "more": {"type": "string"},
    "summary": {"type": "string"},
    "instances": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["what", "added", "existing", "relation", "risk", "divergence", "cost", "decision", "reason", "revisit"],
        "properties": {
          "what": {"type": "string"},
          "added": LOCATION_ITEM,
          "existing": {"type": "array", "items": LOCATION_ITEM},
          "relation": {"type": "string", "enum": ["duplicate", "similar"]},
          "risk": {"type": "string", "enum": ["none", "latent", "present"]},
          "divergence": {"type": "string"},
          "cost": {"type": "string"},
          "decision": {"type": "string", "enum": ["leave", "consolidate", "issue"]},
          "reason": {"type": "string"},
          "revisit": {"type": "string"}
        }
      }
    }
  }
}`, "LOCATION_ITEM", locationSchema))

// Result schemas. Every property is required and no other is allowed, which is
// what the strictest structured-output mode among the harnesses demands.
var (
	// resolverSchema is the result of a role that only resolves markers.
	resolverSchema = json.RawMessage(`{
  "type": "object",
  "additionalProperties": false,
  "required": ["status", "summary", "commit_subject", "commit_body", "need"],
  "properties": {
    "status": {"type": "string", "enum": ["done", "stopped"]},
    "summary": {"type": "string"},
    "commit_subject": {"type": "string"},
    "commit_body": {"type": "string"},
    "need": ` + needSchema + `
  }
}`)
	// draftingSchema is the result of the designer and the fixer, and of the
	// implementer's handover turn. The implementer's own result derives from its
	// role template.
	draftingSchema = json.RawMessage(strings.ReplaceAll(`{
  "type": "object",
  "additionalProperties": false,
  "required": ["status", "summary", "commit_subject", "commit_body", "need", "drafts"],
  "properties": {
    "status": {"type": "string", "enum": ["done", "stopped"]},
    "summary": {"type": "string"},
    "commit_subject": {"type": "string"},
    "commit_body": {"type": "string"},
    "need": `+needSchema+`,
    "drafts": {
      "type": "array",
      "items": DRAFT_ITEM
    }
  }
}`, "DRAFT_ITEM", draftItem(`"task", "design", "spike", "epic"`)))
	investigatorSchema = json.RawMessage(`{
  "type": "object",
  "additionalProperties": false,
  "required": ["status", "answer", "summary", "commit_subject", "commit_body", "followups", "need"],
  "properties": {
    "status": {"type": "string", "enum": ["done", "stopped"]},
    "answer": {"type": "string", "enum": ["answered", "inconclusive", ""]},
    "summary": {"type": "string"},
    "commit_subject": {"type": "string"},
    "commit_body": {"type": "string"},
    "followups": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["key", "kind", "title", "body", "blocks", "after"],
        "properties": {
          "key": {"type": "string"},
          "kind": {"type": "string", "enum": ["task", "design", "spike"]},
          "title": {"type": "string"},
          "body": {"type": "string"},
          "blocks": {"type": "array", "items": {"type": "integer"}},
          "after": {"type": "array", "items": {"type": "integer"}}
        }
      }
    },
    "need": ` + needSchema + `
  }
}`)
	reviewerSchema = json.RawMessage(strings.ReplaceAll(`{
  "type": "object",
  "additionalProperties": false,
  "required": ["verdict", "summary", "findings"],
  "properties": {
    "verdict": {"type": "string", "enum": ["approve", "changes", "design"]},
    "summary": {"type": "string"},
    "findings": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["path", "line", "severity", "ground", "carries", "body", "draft"],
        "properties": {
          "path": {"type": "string"},
          "line": {"type": "integer"},
          "severity": {"type": "string", "enum": ["blocking", "nit", "follow-up", "structure"]},
          "ground": {"type": "string", "enum": ["done_when", "regression", "rule", "none"]},
          "carries": {"type": "integer"},
          "body": {"type": "string"},
          "draft": DRAFT_ITEM
        }
      }
    }
  }
}`, "DRAFT_ITEM", draftItem(`"task", "design", "spike", ""`)))

	plannerSchema = json.RawMessage(strings.ReplaceAll(`{
  "type": "object",
  "additionalProperties": false,
  "required": ["status", "plan", "need", "risk", "met"],
  "properties": {
    "status": {"type": "string", "enum": ["plan", "stopped", "met"]},
    "plan": {"type": "string"},
    MET_PROPERTY,
    "risk": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["category", "reason"],
        "properties": {
          "category": {"type": "string", "enum": ["boot", "disk", "update", "security", "trust"]},
          "reason": {"type": "string"}
        }
      }
    },
    "need": `+needSchema+`
  }
}`, "MET_PROPERTY", metProperty))

	recheckerSchema = json.RawMessage(`{
  "type": "object",
  "additionalProperties": false,
  "required": ["verdict", "summary"],
  "properties": {
    "verdict": {"type": "string", "enum": ["holds", "stale"]},
    "summary": {"type": "string"}
  }
}`)

	triagerSchema = json.RawMessage(strings.ReplaceAll(`{
  "type": "object",
  "additionalProperties": false,
  "required": ["action", "reason", "issue", "title", "body", "blocked_by", "defect", "guidance", "replacement_body", "pr_disposition", "evidence", "kindling_change", "summary", "why", "do", "category"],
  "properties": {
    "action": {"type": "string", "enum": ["retry", "existing", "task", "design", "maintainer", "change", "redo", "split", "close_issue"]},
    "reason": {"type": "string"},
    "summary": {"type": "string"},
    "why": {"type": "string"},
    "do": {"type": "string"},
    "category": {"type": "string", "enum": [STATEMENT_CATEGORIES]},
    "evidence": {"type": "string"},
    "issue": {"type": "integer", "description": "Set to 0."},
    "title": {"type": "string"},
    "body": {"type": "string"},
    "blocked_by": {"type": "array", "items": {"type": "integer"}, "description": "All open prerequisites of the source issue for existing, or of the filed issue for task, design or split. Use an empty list for other actions."},
    "defect": {"type": "string", "enum": ["none", "merged", "fails_check"]},
    "guidance": {"type": "string"},
    "replacement_body": {"type": "string"},
    "pr_disposition": {"type": "string", "enum": ["", "keep", "close"]},
    "kindling_change": {"type": "boolean"}
  }
}`, "STATEMENT_CATEGORIES", `"", "`+strings.Join(statementCategories, `", "`)+`"`))
)

type recheckerResult struct {
	Verdict string `json:"verdict"`
	Summary string `json:"summary"`
}

type plannerResult struct {
	Status string     `json:"status"`
	Plan   string     `json:"plan"`
	Need   Need       `json:"need"`
	Risk   []riskMark `json:"risk"`
	Met    metClaim   `json:"met"`
}

type metClaim struct {
	Account string   `json:"account"`
	Refs    []string `json:"refs"`
}

type implementerResult struct {
	Status        string `json:"status"`
	Summary       string `json:"summary"`
	CommitSubject string `json:"commit_subject"`
	CommitBody    string `json:"commit_body"`
	Need          Need   `json:"need"`
	// Drafts is what the drafting schema adds: the designer's issues, or the
	// follow-ups of an implementer or a fixer.
	Drafts []draft  `json:"drafts,omitempty"`
	Met    metClaim `json:"met,omitzero"`
}

var toolName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]*$`)

func validateNeed(role string, n Need) []string {
	var problems []string
	for _, field := range []struct {
		name, value string
		limit       int
	}{
		{"summary", n.Summary, 120},
		{"what", n.What, 4000},
		{"why", n.Why, 4000},
	} {
		if strings.TrimSpace(field.value) == "" || utf8.RuneCountInString(field.value) > field.limit {
			problems = append(problems, fmt.Sprintf("%s must contain 1 to %d characters", field.name, field.limit))
		}
	}
	if strings.ContainsAny(n.Summary, "\r\n") {
		problems = append(problems, "summary must be one line")
	}
	if (n.Kind == needEnvironment || n.Kind == needHandover) &&
		role != config.RoleImplementer && role != config.RoleDesigner && role != config.RoleFixer {
		problems = append(problems, fmt.Sprintf("the %s cannot request %s", role, n.Kind))
	}
	switch n.Kind {
	case needEnvironment:
		if len(n.Tools) == 0 {
			problems = append(problems, "environment needs at least one tool")
		}
		for _, name := range n.Tools {
			if !toolName.MatchString(name) {
				problems = append(problems, fmt.Sprintf("%q is not a command name", name))
			}
		}
	case needHandover:
		if strings.TrimSpace(n.State) == "" {
			problems = append(problems, "handover needs the worktree state")
		}
		switch n.Suggest {
		case "retry", "design", "split":
		default:
			problems = append(problems, "handover must suggest retry, design or split")
		}
	case needMaintainer:
		if !slices.Contains(statementCategories, n.Category) {
			problems = append(problems, "maintainer needs a valid category")
		}
		if strings.TrimSpace(n.Do) == "" {
			problems = append(problems, "maintainer needs steps in do")
		}
	case needPrerequisite, needDesign:
	default:
		problems = append(problems, fmt.Sprintf("unknown need kind %q", n.Kind))
	}
	return problems
}

type investigatorResult struct {
	Status        string     `json:"status"` // done or stopped
	Answer        string     `json:"answer"` // answered or inconclusive
	Summary       string     `json:"summary"`
	CommitSubject string     `json:"commit_subject"`
	CommitBody    string     `json:"commit_body"`
	Followups     []Followup `json:"followups"`
	Need          Need       `json:"need"`
}

type Followup struct {
	Key    string `json:"key"`    // a slug that stays the same when the Investigator runs again
	Kind   string `json:"kind"`   // task, design or spike
	Title  string `json:"title"`  // one line, at most 120 characters
	Body   string `json:"body"`   // at most 4,000 characters, containing the required line
	Blocks []int  `json:"blocks"` // dependants of the spike that must wait for it
	After  []int  `json:"after"`  // one-based positions of earlier follow-ups that must land first
}

func validateFollowups(spawned bool, dependants []int, f []Followup) []string {
	var problems []string
	if len(f) > 5 {
		problems = append(problems, "at most five follow-ups are allowed")
	}
	for i, entry := range f {
		problem := func(detail string) {
			problems = append(problems, fmt.Sprintf("follow-up %d (%q): %s", i+1, entry.Key, detail))
		}
		switch entry.Kind {
		case draftTask, draftDesign:
		case draftSpike:
			if spawned {
				problem("a filed spike cannot ask for another spike")
			}
		default:
			problem("kind must be task, design or spike")
		}
		if strings.TrimSpace(entry.Title) == "" || strings.ContainsFunc(entry.Title, unicode.IsControl) || utf8.RuneCountInString(entry.Title) > 120 {
			problem("title must be one non-empty line of at most 120 characters")
		}
		if utf8.RuneCountInString(entry.Body) > 4000 || !hasDoneWhen(entry.Body) {
			problem("body must be at most 4,000 characters and contain a " + doneWhenHeading + " line")
		}
		for _, n := range entry.Blocks {
			if !slices.Contains(dependants, n) {
				problem(fmt.Sprintf("#%d is outside the brief's dependants", n))
			}
		}
		for _, n := range entry.After {
			if n < 1 || n > i {
				problem(fmt.Sprintf("after position %d must name an earlier follow-up", n))
			}
		}
	}
	return problems
}

func followupDraft(f Followup, areas []string, blocks []int) draft {
	return draft{Key: f.Key, Title: f.Title, Body: f.Body, Kind: f.Kind, Areas: areas, Blocks: blocks, After: slices.Clone(f.After)}
}

type reviewerResult struct {
	Verdict  string    `json:"verdict"`
	Summary  string    `json:"summary"`
	Findings []Finding `json:"findings"`
}

// agentRun is one harness process, already classified.
type agentRun struct {
	outcome      string // "" when it ended with a valid result, else failed or timeout
	detail       string
	session      string // reported by the harness
	resume       string // session requested for this run, if any
	result       json.RawMessage
	sessionUsage []agent.Usage // cumulative for the session
	usage        []modelUsage  // priced deltas for this run
	cost         float64       // of this run alone
	other        []string      // models used besides the profile's
	turns        []executionEvidence
}

// addRun accumulates the runs billed to one ledger line. Its baseline follows
// the latest session, while its usage and cost include every run on the line.
func (a *Attempt) addRun(run agentRun) {
	a.Turns = append(a.Turns, run.turns...)
	a.Session, a.SessionUsage = run.session, run.sessionUsage
	if a.Session == "" {
		a.Session = run.resume
	}
	a.Cost += run.cost
	for _, model := range run.other {
		if !slices.Contains(a.OtherModels, model) {
			a.OtherModels = append(a.OtherModels, model)
		}
	}
	for _, u := range run.usage {
		i := slices.IndexFunc(a.Usage, func(entry modelUsage) bool { return entry.Tokens.Model == u.Tokens.Model })
		if i < 0 {
			a.Usage = append(a.Usage, u)
			continue
		}
		// The configuration is fixed across all runs of this attempt.
		addTokens(&a.Usage[i].Tokens, u.Tokens)
	}
}

var errSlotInterrupted = errors.New("slot needed by " + labelP0)

// agentTurn carries the full brief for a fresh session when text relies on
// context from a resumed session.
type agentTurn struct {
	text, resume, freshBrief string
	timeout                  time.Duration
}

// runAgent retries a launch interrupted for a slot in the same logical round.
// The retry keeps the recorded spend and starts a fresh session. A killed
// stream may report usage, but its session is unsafe to resume.
func (s *Kindling) runAgent(ctx context.Context, n int, rec *Attempt, env sandbox.Env, work string,
	turn agentTurn, baseline []agent.Usage, files map[string]string, readOnlySchema ...json.RawMessage,
) (agentRun, error) {
	fresh := turn.freshBrief
	if fresh == "" {
		fresh = turn.text
	}
	for {
		if err := s.beginTurn(ctx, n, nil); err != nil {
			return agentRun{}, err
		}
		run, err := s.runAgentTurn(ctx, n, rec, env, work, turn, baseline, files, readOnlySchema...)
		if !errors.Is(err, errSlotInterrupted) {
			return run, err
		}
		turn.text = fresh + "\n\nThe previous launch was interrupted. Inspect the retained worktree and continue the same task from the work already there."
		turn.resume, baseline = "", nil
	}
}

type investigatorAccess struct {
	mounts      []agent.Mount
	closure     []string
	executables map[string]string
}

func (s *Kindling) investigatorAccess(primary string) (investigatorAccess, error) {
	cfg := s.config()
	tmp, err := os.MkdirTemp("", "kindling-investigator-")
	if err != nil {
		return investigatorAccess{}, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()

	access := investigatorAccess{executables: make(map[string]string)}
	for _, name := range cfg.UsedHarnesses() {
		if name == primary {
			continue
		}
		launch, err := s.harnesses[name].Prepare(agent.Spec{Profile: agent.Profile{Harness: name}, LaunchHostDir: tmp})
		if err != nil {
			return investigatorAccess{}, fmt.Errorf("discover sandbox access for %s: %w", name, err)
		}
		access.closure = append(access.closure, launch.Needs.Closure...)
		if launch.Executable != "" {
			access.executables[name] = launch.Executable
		}
		for _, mount := range launch.Needs.Mounts {
			mount.Write = false
			access.mounts = append(access.mounts, mount)
		}
	}
	for name, token := range cfg.Scratch.Tokens {
		access.mounts = append(access.mounts, agent.Mount{Host: token, Sandbox: path.Join("/scratch", name+".token")})
	}
	slices.SortStableFunc(access.mounts, func(a, b agent.Mount) int { return strings.Compare(a.Sandbox, b.Sandbox) })
	return access, nil
}

// runAgentTurn waits for the harness child. The baseline holds cumulative
// usage before this launch so a resumed turn pays only for its own tokens.
func (s *Kindling) runAgentTurn(ctx context.Context, n int, rec *Attempt, env sandbox.Env, work string,
	turn agentTurn, baseline []agent.Usage, files map[string]string, readOnlySchema ...json.RawMessage,
) (agentRun, error) {
	role, profile := rec.Role, rec.Profile
	cfg := s.config()
	p, model := cfg.Profile(profile)
	brief, resume := turn.text, turn.resume
	h := s.harnesses[p.Harness]
	dir := s.ws.issueDir(n)
	reports := filepath.Join(dir, "reports")
	launches := filepath.Join(dir, "launch")
	if err := os.MkdirAll(launches, 0o755); err != nil {
		return agentRun{}, err
	}
	launch, err := os.MkdirTemp(launches, role+"-"+timeKey(time.Now())+"-")
	if err != nil {
		return agentRun{}, err
	}
	id := filepath.Base(launch)
	if err := os.MkdirAll(reports, 0o755); err != nil {
		return agentRun{}, err
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(launch, name), []byte(content), 0o644); err != nil {
			return agentRun{}, err
		}
	}

	schema := map[string]json.RawMessage{
		config.RoleReviewer:      reviewerSchema,
		config.RoleRiskyReviewer: reviewerSchema,
		config.RoleScout:         scoutSchema,
		config.RoleArchitecture:  architectureSchema,
		config.RolePlanner:       plannerSchema,
		config.RoleResolver:      resolverSchema,
		config.RoleFixer:         draftingSchema,
		config.RoleRechecker:     recheckerSchema,
		config.RoleDesigner:      draftingSchema,
		config.RoleInvestigator:  investigatorSchema,
		config.RoleTriager:       triagerSchema,
	}[role]
	if role == config.RoleImplementer {
		schema = cfg.Templates[role].Schema()
	}
	writable := writes(role)

	if len(readOnlySchema) > 0 {
		schema, writable = readOnlySchema[0], false
	}
	l, err := h.Prepare(agent.Spec{
		Profile: p, ModelID: model.ID,
		Instructions: cfg.Instructions[role], Brief: brief,
		ResultSchema: schema, Resume: resume, LaunchHostDir: launch,
		Web: cfg.Roles[role].Web,
		MCP: &agent.MCPServer{Name: "tracker", URL: s.tracker.URL(), Token: s.tracker.Token()},
	})
	if err != nil {
		return agentRun{}, err
	}
	box, cache, err := s.box(n, env, work, writable, l.Needs.Network)
	if err != nil {
		return agentRun{}, err
	}
	box.Harness = l.Needs.Closure
	box.Launch = launch
	box.Mounts = append(box.Mounts, l.Needs.Mounts...)
	if role == config.RoleInvestigator {
		access, err := s.investigatorAccess(p.Harness)
		if err != nil {
			return agentRun{}, err
		}
		box.Harness = append(slices.Clone(box.Harness), access.closure...)
		for _, mount := range access.mounts {
			if !slices.ContainsFunc(box.Mounts, func(existing agent.Mount) bool { return existing.Sandbox == mount.Sandbox }) {
				box.Mounts = append(box.Mounts, mount)
			}
		}
	}
	if readsReferences(role) {
		references := s.config().References
		for _, name := range slices.Sorted(maps.Keys(references)) {
			box.Mounts = append(box.Mounts, agent.Mount{
				Host: references[name], Sandbox: path.Join(agent.ReferencesDir, name),
			})
		}
	}
	box.ExtraEnv = append(box.ExtraEnv, l.Env...)

	evidencePath := filepath.Join(reports, id+".environment.json")
	evidenceCtx, stopEvidence := context.WithTimeout(ctx, s.config().Limits.AttemptTimeout.Duration)
	evidence, err := s.recordExecution(evidenceCtx, env, work, cache, evidencePath, l.Executable, l.Version)
	stopEvidence()
	if err != nil {
		return agentRun{}, err
	}

	streamPath := filepath.Join(reports, id+".jsonl")
	stream, err := os.Create(streamPath)
	if err != nil {
		return agentRun{}, err
	}
	defer func() { _ = stream.Close() }()
	// An interrupt can only cancel the harness child. The evidence commands
	// have finished before the slot can be taken from this launch.
	child, interrupt := context.WithCancelCause(ctx)
	defer interrupt(nil)
	if err := s.beginTurn(ctx, n, interrupt); err != nil {
		return agentRun{}, err
	}
	timeout := turn.timeout
	if timeout == 0 {
		timeout = cfg.Limits.AttemptTimeout.Duration
	}
	runCtx, cancel := context.WithTimeout(child, timeout)
	defer cancel()
	cmd, args, err := box.Command(runCtx, l.Argv)
	if err != nil {
		s.endTurn(n)
		if errors.Is(context.Cause(child), errSlotInterrupted) {
			return agentRun{}, errSlotInterrupted
		}
		return agentRun{}, err
	}
	defer func() { _ = args.Close() }()

	var stderr bytes.Buffer
	cmd.Stdin = bytes.NewReader(l.Stdin)
	cmd.Stdout = stream
	cmd.Stderr = &stderr
	if err := ctx.Err(); err != nil {
		s.endTurn(n)
		return agentRun{}, err
	}
	rec.EnvID = env.ID
	// A replacement can reach disk before reporting a sync error. The job
	// owns this identity even if that write returns an error.
	s.noteAttempt(n, rec)
	checkpoint := *rec
	// Keep the pending launch's evidence on disk across a crash. The next
	// checkpoint replaces it with the evidence and usage from observed runs.
	checkpoint.Turns = append(slices.Clone(rec.Turns), evidence)
	if err := s.store.saveRunning(n, checkpoint); err != nil {
		s.endTurn(n)
		s.noteAttempt(n, nil)
		s.log.Error("record attempt start", "issue", n, "role", role, "err", err)
		return agentRun{}, err
	}
	s.log.Info("attempt started", "issue", n, "role", role, "profile", profile, "resume", resume, "stream", streamPath)
	runErr := cmd.Run()
	s.endTurn(n)
	cause := context.Cause(runCtx)
	cancel()
	s.noteAttempt(n, nil)
	_ = os.WriteFile(filepath.Join(reports, id+".stderr"), stderr.Bytes(), 0o644)

	run := agentRun{resume: resume}
	if cmd.Process != nil {
		run.turns = []executionEvidence{evidence}
	}
	reported := map[string]agent.Usage{}
	var ended, failed bool
	var message string
	if _, err := stream.Seek(0, 0); err != nil {
		return run, err
	}
	decodeErr := h.Decode(stream, func(e agent.Event) error {
		switch e.Kind {
		case agent.EventSession:
			run.session = e.Session
		case agent.EventUsage:
			if e.Usage.Model == "" {
				e.Usage.Model = model.ID
			}
			reported[e.Usage.Model] = e.Usage
		case agent.EventResult:
			run.result = e.Result
		case agent.EventEnd:
			ended, failed, message = true, e.Failed, e.Message
		}
		return nil
	})
	cumulative := map[string]agent.Usage{}
	if resume != "" && (run.session == "" || run.session == resume) {
		for _, u := range baseline {
			cumulative[u.Model] = u
		}
	}
	run.usage, run.cost, run.other = s.price(reported, cumulative, model.ID)
	// A resumed report can omit models last seen in an earlier turn.
	maps.Copy(cumulative, reported)
	for _, model := range slices.Sorted(maps.Keys(cumulative)) {
		run.sessionUsage = append(run.sessionUsage, cumulative[model])
	}

	rec.addRun(run)
	if err := s.store.saveRunning(n, *rec); err != nil {
		s.log.Error("checkpoint attempt", "issue", n, "role", role, "err", err)
		return run, err
	}
	completed := ended && !failed && json.Valid(run.result)
	switch {
	case ctx.Err() != nil:
		return run, ctx.Err()
	case errors.Is(cause, errSlotInterrupted):
		if !completed {
			return run, errSlotInterrupted
		}
	case errors.Is(cause, context.DeadlineExceeded):
		run.outcome, run.detail = outcomeTimeout, "runtime limit "+timeout.String()
	case decodeErr != nil:
		return run, decodeErr
	case !completed:
		run.outcome = outcomeFailed
		run.detail = message
		if run.detail == "" {
			run.detail = fmt.Sprintf("no result (exit: %v): %s", runErr, lastLines(stderr.String(), 5))
		}
	}
	s.log.Info("attempt ended", "issue", n, "role", role, "profile", profile, "outcome", run.outcome, "cost", fmt.Sprintf("%.4f", run.cost))
	return run, nil
}

// price prices usage beyond baseline. A model other than the profile's is a
// policy violation, recorded and priced at its own rate when configured.
func (s *Kindling) price(usage, baseline map[string]agent.Usage, profileModel string) ([]modelUsage, float64, []string) {
	var entries []modelUsage
	var cost float64
	var other []string
	for _, model := range slices.Sorted(maps.Keys(usage)) {
		entry := modelUsage{Tokens: usage[model].Sub(baseline[model])}
		if model != profileModel {
			other = append(other, model)
		}
		price, ok := s.config().Price(model)
		if !ok {
			price, _ = s.config().Price(profileModel)
			entry.FallbackModel = profileModel
			s.log.Warn("no price for model; priced as the profile's", "model", model, "profile_model", profileModel)
		}
		entry.Price = price
		cost += price.Cost(entry.Tokens)
		entries = append(entries, entry)
	}
	return entries, cost, other
}

// box mounts the cache belonging to the issue and the realised shell output.
func (s *Kindling) box(n int, env sandbox.Env, work string, write, network bool) (sandbox.Box, string, error) {
	cache := filepath.Join(s.config().StateDir, "cache", fmt.Sprintf("issue-%d", n), filepath.Base(env.ID))
	if err := os.MkdirAll(cache, 0o700); err != nil {
		return sandbox.Box{}, "", err
	}
	b := sandbox.Box{
		Env: env, CA: s.CA, Work: work, WorkWrite: write, Network: network,
		Mounts: []agent.Mount{{Host: cache, Sandbox: "/cache", Write: true}},
	}
	if name := s.config().Environment.CacheVariable; name != "" {
		b.ExtraEnv = []string{name + "=/cache"}
	}
	return b, cache, nil
}

// runCommand runs one of the target repository's commands in its environment
// and returns whether it passed and a capped report of its output.
func (s *Kindling) runCommand(ctx context.Context, n int, name string, argv []string, env sandbox.Env, work string, network bool) (bool, string, error) {
	ctx, cancel := context.WithTimeout(ctx, s.config().Limits.AttemptTimeout.Duration)
	defer cancel()
	box, cache, err := s.box(n, env, work, true, network)
	if err != nil {
		return false, "", err
	}
	cmd, args, err := box.Command(ctx, argv)
	if err != nil {
		return false, "", err
	}
	defer func() { _ = args.Close() }()
	reports := filepath.Join(s.ws.issueDir(n), "reports")
	if err := os.MkdirAll(reports, 0o755); err != nil {
		return false, "", err
	}
	id := name + "-" + timeKey(time.Now())
	if _, err := s.recordExecution(ctx, env, work, cache, filepath.Join(reports, id+".environment.json"), "", ""); err != nil {
		return false, "", err
	}

	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	runErr := cmd.Run()
	logPath := filepath.Join(reports, id+".log")
	if err := os.WriteFile(logPath, out.Bytes(), 0o644); err != nil {
		return false, "", err
	}
	if _, ok := gitExit(runErr); runErr != nil && !ok {
		return false, "", fmt.Errorf("%s: %w", name, runErr)
	}
	if runErr == nil {
		return true, "", nil
	}
	return false, fmt.Sprintf("`%s` failed (%v). Last lines of its output:\n\n```\n%s\n```", strings.Join(argv, " "), runErr, lastLines(out.String(), 40)), nil
}

// rounds is the inner loop of one author attempt: the agent works, the
// kindling runs the checks, and a failure goes back to the same session.
type rounds struct {
	role     string
	reloads  int
	reload   func(tools []string) (report string, err error)
	handover func(session string) (Need, bool)
	max      int
	attempt  func(*Attempt, agentTurn) (agentRun, error)
	// validate, when set, judges a done result before the checks run. A non-empty
	// report fails the round as a failed check would, and the checks do not run.
	validate  func(implementerResult, json.RawMessage) (string, error)
	check     func() (bool, string, error)
	canResume bool
	// giveUp, when set, is asked after a failed check; a non-empty answer ends
	// the attempt as checks_failed with it as the detail, so the agent is not
	// given the failure to fix.
	giveUp func() string
	// refusalRound grants one round beyond max for a refused result, so its
	// author can correct it and keep the work.
	refusalRound bool
	// decode, when set, reads the agent's result in place of json.Unmarshal. A
	// problem it returns refuses the result: the agent is asked for the whole
	// result again, and the checks do not run.
	decode func(json.RawMessage) (implementerResult, []string)
}

type roundsResult struct {
	record Attempt
	result implementerResult
	raw    json.RawMessage
	report string // the last failing check report
}

func (r rounds) run(rec Attempt, brief, resume string) (res roundsResult, err error) {
	res = roundsResult{record: rec}
	defer func() {
		if err != nil || r.handover == nil {
			return
		}
		a := &res.record
		switch a.Outcome {
		case outcomeTimeout, outcomeNoProgress, outcomeChecksFailed:
			if r.canResume && a.Session != "" {
				if need, ok := r.handover(a.Session); ok {
					a.Need = &need
					return
				}
			}
			state := res.report
			if state == "" {
				state = "no check ran"
			}
			a.Need = &Need{
				Kind: needHandover, Built: true, Suggest: "retry",
				Summary: oneLine("ended "+a.Outcome+": "+a.Detail, 120),
				What:    a.Detail, Why: "Kindling built this handover because it obtained none from the session.",
				State: state,
			}
		}
	}()

	var prevReport, lastReload string
	var usedReloads int
	var repairedLegacyNeed bool
	// refused says whether the report of the current round came from refusing the
	// result rather than from the checks.
	var refused, prevRefused bool
	turn := agentTurn{text: brief, resume: resume}
	res.record.Rounds = 1
	for {
		run, err := r.attempt(&res.record, turn)
		if err != nil {
			return res, err
		}
		if run.outcome != "" {
			res.record.Outcome, res.record.Detail = run.outcome, run.detail
			return res, nil
		}
		res.raw = run.result
		res.result = implementerResult{}
		var refusal []string
		// A template result gets one repair, whatever rounds remain. A second
		// refusal in a row ends the attempt, whichever stage refuses it.
		repairing := prevRefused
		prevRefused = false
		if r.decode != nil {
			res.result, refusal = r.decode(run.result)
		} else if err := json.Unmarshal(run.result, &res.result); err != nil {
			res.record.Outcome, res.record.Detail = outcomeFailed, "result does not match the schema: "+err.Error()
			return res, nil
		}
		session := run.session
		if session == "" {
			session = run.resume
		}
		nextTurn := func(text, heading string) agentTurn {
			fresh := brief + "\n\n## " + heading + "\n\n" + text
			if r.canResume && session != "" {
				return agentTurn{text: text, resume: session, freshBrief: fresh + "\n\n## Previous result\n\n" + string(run.result)}
			}
			return agentTurn{text: fresh}
		}
		if len(refusal) == 0 && res.result.Status == outcomeStopped {
			refusal = validateNeed(r.role, res.result.Need)
			if len(refusal) > 0 && r.decode == nil {
				// For roles using the legacy result shape, need repair only resumes
				// an existing session and does not spend a round.
				if repairedLegacyNeed || !r.canResume || session == "" {
					res.record.Outcome, res.record.Detail = outcomeFailed, "need refused: "+strings.Join(refusal, "; ")
					return res, nil
				}
				repairedLegacyNeed = true
				turn = nextTurn(repairBrief(refusal, "result"), "Result to repair")
				continue
			}
		}
		if len(refusal) == 0 && res.result.Status == outcomeStopped {
			need := res.result.Need
			if need.Kind != needEnvironment {
				res.record.stop(need)
				return res, nil
			}
			if usedReloads >= r.reloads || r.reload == nil {
				tools := strings.Join(need.Tools, ", ")
				res.record.stop(Need{
					Kind:    needPrerequisite,
					Summary: oneLine("tools still missing from the development shell: "+tools, 120),
					What:    tools + "\n\n" + lastReload,
					Why:     "This attempt has no development shell reloads left.",
				})
				return res, nil
			}
			usedReloads++
			lastReload, err = r.reload(need.Tools)
			if err != nil {
				return res, err
			}
			turn = nextTurn(lastReload, "Development shell reload")
			continue
		}
		switch {
		case len(refusal) > 0:
		case res.result.Status == outcomeDone:
		case res.result.Status == outcomeMet:
			if res.record.Role == config.RoleImplementer {
				res.record.Outcome = outcomeMet
			} else {
				res.record.Outcome, res.record.Detail = outcomeFailed, "unexpected result status met"
			}
			return res, nil
		default:
			res.record.Outcome, res.record.Detail = outcomeFailed, "unexpected author result status"
			return res, nil
		}

		var passed bool
		var report string
		refused = len(refusal) > 0
		if refused {
			report = repairBrief(refusal, "result")
		} else if r.validate != nil {
			if report, err = r.validate(res.result, res.raw); err != nil {
				return res, err
			}
			refused = report != ""
		}
		prevRefused = refused
		if refused && r.refusalRound {
			r.refusalRound = false
			r.max++
		}
		if report == "" {
			if passed, report, err = r.check(); err != nil {
				return res, err
			}
		}
		res.report = report
		switch {
		case passed:
			res.record.Outcome = outcomeDone
			return res, nil
		case r.giveUp != nil && r.giveUp() != "":
			res.record.Outcome, res.record.Detail = outcomeChecksFailed, r.giveUp()
			return res, nil
		case report == prevReport:
			what := "check"
			if refused {
				what = "result validation"
			}
			res.record.Outcome, res.record.Detail = outcomeNoProgress, "the same "+what+" failure twice in a row"
			return res, nil
		case res.record.Rounds >= r.max || (r.decode != nil && refused && repairing):
			res.record.Outcome, res.record.Detail = outcomeChecksFailed, fmt.Sprintf("checks still failing after %d rounds", res.record.Rounds)
			if refused {
				res.record.Detail = fmt.Sprintf("result validation refused the result after %d rounds: %s", res.record.Rounds, oneLine(report, 300))
			}
			return res, nil
		}
		prevReport = report
		fix := "The checks failed after your last turn.\n\n" + report + "\n\nFix the cause, then end your turn with the result again."
		if refused {
			fix = report
		}
		turn = nextTurn(fix, "Previous round")

		res.record.Rounds++
	}
}

// implementJob implements the issue, or fixes what CI or the review reported on
// the PR head.
func (s *Kindling) implementJob(ctx context.Context, o observed, act action) error {
	profile, resume := chooseAuthor(o.ledger, o.authorRole(), s.config().Roles[o.authorRole()].Profiles, s.canResume)
	base, expected := "origin/"+s.defaultBranch, o.branchHead
	if act.fix != nil {
		base, expected = act.fix.head, act.fix.head
	} else {
		resume = "" // fresh work has nothing to continue
		if o.applyingPlan() && o.pr != nil {
			base, expected = o.pr.Head.SHA, o.pr.Head.SHA
		}
	}
	if err := s.ws.sync(ctx); err != nil {
		return err
	}
	work, err := s.ws.checkout(ctx, o.issue.Number, base)
	if err != nil {
		return err
	}
	d := delivery{work: work, expected: expected, profile: profile, resume: resume}
	if o.spike() {
		d.brief, d.dependants, err = s.investigateBrief(ctx, o, act.fix, profile)
	} else {
		d.brief, err = s.implementBrief(ctx, o, act.fix)
	}
	if err != nil {
		return err
	}
	return s.deliver(ctx, o, d)
}

// rebaseJob brings a PR onto its base without changing what it does, and
// checks the result before pushing it. A clean rebase is kindling's own step. A
// conflict goes to the resolver, a cheap model that resolves it mechanically;
// only one it cannot resolve goes to the implementer, as an attempt. A rebase
// that fails the checks gets one fix from the fixer, a lower-tier model; if
// that fails too, kindling pushes the rebase as it is, and the implementer
// fixes the failure CI reports, as any other.
//
// The mechanical roles keep the PR's commit message, because the change it
// describes is the same. Only a clean rebase that needed no fix keeps the
// review.
func (s *Kindling) rebaseJob(ctx context.Context, o observed, act action) error {
	n, from, base := o.issue.Number, o.pr.Head.SHA, "origin/"+s.defaultBranch
	if err := s.ws.sync(ctx); err != nil {
		return err
	}
	work, err := s.ws.checkout(ctx, n, from)
	if err != nil {
		return err
	}
	clean, err := s.ws.rebase(ctx, work, base)
	if err != nil {
		return err
	}
	var conflicted []string
	var brief string
	var files map[string]string
	var env sandbox.Env
	if !clean {
		patch, err := s.ws.diff(ctx, work, base)
		if err != nil {
			return err
		}
		if work, err = s.ws.checkout(ctx, n, base); err != nil {
			return err
		}
		// The resolver gets the base's environment: conflict markers can keep
		// the replayed tree's own declarations from loading.
		if env, _, err = s.loadEnv(ctx, n, work, false); err != nil {
			return err
		}
		if conflicted, err = s.ws.replay(ctx, work, from); err != nil {
			return err
		}
		if brief, err = s.conflictBrief(ctx, o, conflicted, act.escalated); err != nil {
			return err
		}
		files = map[string]string{"pr.patch": patch}
		if act.escalated {
			profile, _ := chooseAuthor(o.ledger, o.authorRole(), s.config().Roles[o.authorRole()].Profiles, s.canResume)
			d := delivery{work: work, expected: from, profile: profile, brief: brief, conflicted: conflicted, files: files}
			if o.spike() {
				d.brief, d.dependants, err = s.investigateBrief(ctx, o, &fixInput{head: from, conflict: true, conflicted: conflicted}, profile)
				if err != nil {
					return err
				}
			}
			return s.withSlot(ctx, n, func() error { return s.deliver(ctx, o, d) })
		}
	}

	// A conflicted tree is prepared only once it is resolved, because the
	// prepare command cannot parse a file that holds conflict markers.
	var unloadable string
	if clean {
		if env, unloadable, err = s.prepare(ctx, n, work); err != nil {
			return err
		}
	}
	// Once a model has run, every way out records it, so its spend counts.
	var recs []Attempt
	var rebased string
	record := func(err error) error {
		if ctx.Err() != nil {
			return err // shutting down; the next run starts from the store and GitHub
		}
		for _, r := range recs {
			if r.rewrote() {
				r.Head = ""
			}
			err = errors.Join(err, s.appendAttempt(ctx, n, r))
		}
		return err
	}

	if !clean {
		message, err := s.ws.git(ctx, work, nil, "log", "-1", "--format=%B", from)
		if err != nil {
			return err
		}
		var rec Attempt
		err = s.withSlot(ctx, n, func() (err error) {
			rec, _, err = s.mechanical(ctx, o, config.RoleResolver, from, env, work, brief, files, func() (bool, string, error) {
				markers, err := conflictMarkers(work, conflicted)
				if err != nil || len(markers) == 0 {
					return err == nil, "", err
				}
				return false, "Conflict markers remain at:\n\n" + strings.Join(markers, "\n"), nil
			})
			return err
		})
		if err == nil && rec.Outcome == outcomeDone {
			if rec.Head, err = s.ws.commit(ctx, work, message); err == nil && rec.Head == "" {
				rec.Outcome, rec.Detail = outcomeFailed, "resolved without changing any file"
			}
		}
		// A resolution that cannot be prepared is the resolver's failure, so it
		// is recorded and the conflict goes to the implementer.
		if err == nil && rec.Outcome == outcomeDone {
			var report string
			if env, report, err = s.prepare(ctx, n, work); err == nil && report != "" {
				err = errors.New(report)
			}
		}
		if err != nil {
			rec.Outcome, rec.Detail, rec.Head = outcomeFailed, err.Error(), ""
		}
		recs = append(recs, rec)
		// A resolution without a head sends the conflict to the implementer.
		if rec.Outcome != outcomeDone {
			return record(err)
		}
		rebased = rec.Head
	} else {
		rebased, err = s.ws.git(ctx, work, nil, "rev-parse", "HEAD")
		if err != nil {
			return record(err)
		}
	}

	// A shell that does not load fails the checks the way a failing check does:
	// the fixer repairs it in the base's shell.
	passed, report := false, unloadable
	if unloadable == "" {
		passed, report, err = s.checkWork(ctx, n, &env, work, nil)
		if err != nil {
			return record(err)
		}
	}
	fixerWrote := false
	var followUps []draft
	if !passed {
		fixBrief, err := s.rebaseFixBrief(ctx, o, clean, report)
		if err != nil {
			return record(err)
		}
		before, err := s.ws.worktreeTree(ctx, work)
		if err != nil {
			return record(err)
		}
		var rec Attempt
		var fixerChanged bool
		err = s.withSlot(ctx, n, func() (err error) {
			rec, followUps, err = s.mechanical(ctx, o, config.RoleFixer, rebased, env, work, fixBrief, nil, func() (bool, string, error) {
				// Only changes between the model's start and end count as
				// its work. Either check can also change the worktree.
				after, err := s.ws.worktreeTree(ctx, work)
				if err != nil {
					return false, "", err
				}
				fixerChanged = before != after
				return s.checkReloaded(ctx, n, &env, work, nil)
			})
			return err
		})
		if err == nil && rec.Outcome != outcomeDone {
			err = s.ws.discard(ctx, work)
		}
		recs = append(recs, rec)
		if err != nil {
			return record(err)
		}
		fixerWrote = rec.Outcome == outcomeDone && fixerChanged
	}
	// What the fix commands or the fixer changed belongs to the PR's last
	// commit, whose message the merge takes.
	head, err := s.ws.amend(ctx, work)
	if err != nil {
		return record(err)
	}
	if clean {
		rebase := Attempt{Role: roleKindling, Outcome: outcomeRebased, Head: rebased, From: from, Started: time.Now()}
		if writer := o.ledger.writer(from); writer != nil {
			rebase.Profile = *writer
		}
		recs = append([]Attempt{rebase}, recs...)
	}
	final := 0
	if fixerWrote && head != rebased {
		final = len(recs) - 1
	} else {
		// Follow-ups belong to the fixer's change when it supplies the head.
		followUps = nil
	}
	recs[final].Head = head
	if err := s.pushDelivery(ctx, n, work, from, recs, final, followUps); err != nil {
		return err
	}
	// Record the rebase before carrying the review. A stop between the two
	// leaves the author known and the review can be redone.
	s.log.Info("rebased", "issue", n, "from", shortSHA(from), "to", shortSHA(head), "resolved", !clean, "checks_passed", passed)
	if !clean || head != rebased || o.review == nil || o.review.Head != from {
		return nil
	}
	return s.carryReview(ctx, n, o.pr.Number, *o.review, head, "kindling rebased it onto the base without conflicts.")
}

// mechanical runs a cheap role once on work and then check, and returns its
// ledger entry, with outcome done only when check passed. A need that kindling
// can act on means the work needs the implementer.
func (s *Kindling) mechanical(ctx context.Context, o observed, role, from string, env sandbox.Env, work, brief string,
	files map[string]string, check func() (bool, string, error),
) (Attempt, []draft, error) {
	n := o.issue.Number
	profile := escalate(o.ledger, role, s.config().Roles[role].Profiles, 0)
	rec := Attempt{Role: role, Profile: profile, From: from, EnvID: env.ID, Started: time.Now()}
	r := rounds{
		max:       1,
		role:      role,
		canResume: s.canResume(profile),
		reloads:   s.config().Limits.Reloads,
		reload: func(tools []string) (string, error) {
			return s.reloadEnvironment(ctx, n, work, &env, tools)
		},
		attempt: func(rec *Attempt, turn agentTurn) (agentRun, error) {
			return s.runAgent(ctx, n, rec, env, work, turn, rec.SessionUsage, files)
		},
		check: check,
	}
	// Only the fixer for an ordinary issue can add follow-ups. They
	// join those in force, so a key in force may not be reused.
	keeps := role == config.RoleFixer && !o.design() && !o.spike()
	if keeps {
		r.refusalRound = true
		r.validate = func(res implementerResult, _ json.RawMessage) (string, error) {
			return s.checkResultDrafts(ctx, n, role, res.Drafts, s.config().Limits.AuthorFollowUps, o.followUps)
		}
	}
	res, err := r.run(rec, brief, "")
	rec = res.record
	if rec.Outcome == outcomeStopped && rec.Need != nil && rec.Need.Kind != needMaintainer {
		rec.Outcome = outcomeNotMechanical
	}
	if err != nil {
		rec.Outcome, rec.Detail = outcomeFailed, err.Error()
	}
	var drafts []draft
	if keeps && rec.Outcome == outcomeDone {
		drafts = res.result.Drafts
	}
	return rec, drafts, err
}

// reloadEnvironment changes the shell for the next author turn without
// running any of the commands that prepare or check a delivery. The turn may
// have left uncommitted edits, so the shell loads the tree the next commit
// would contain.
func (s *Kindling) reloadEnvironment(ctx context.Context, n int, work string, env *sandbox.Env, tools []string) (string, error) {
	next, report, err := s.loadEnv(ctx, n, work, true)
	if err != nil {
		return "", err
	}
	if report == "" {
		*env = next
	}
	var b strings.Builder
	b.WriteString("Development shell reload report:\n")
	for _, tool := range tools {
		status := "not on PATH"
		if report == "" && env.Has(tool) {
			status = "provided"
		}
		fmt.Fprintf(&b, "- %s: %s\n", tool, status)
	}
	if report != "" {
		b.WriteString("\n" + report)
	}
	return b.String(), nil
}

// prepare loads the worktree's environment and runs the prepare command in it,
// with network, so the checks that follow can run without it. A non-empty
// report says why the worktree's shell does not load; the prepare command is
// then not run. No model may have run on a failure the caller returns as the
// job's: the issue then retries at the next resync.
func (s *Kindling) prepare(ctx context.Context, n int, work string) (env sandbox.Env, report string, err error) {
	env, report, err = s.loadEnv(ctx, n, work, false)
	if err != nil || report != "" || len(s.config().Commands.Prepare) == 0 {
		return env, report, err
	}
	ok, out, err := s.runCommand(ctx, n, "prepare", s.config().Commands.Prepare, env, work, true)
	if err == nil && !ok {
		err = fmt.Errorf("prepare failed: %s", lastLines(out, 3))
	}
	return env, "", err
}

// refresh selects and prepares the tree the next command will see. When a
// refresh changes the tree, repeat for the changed source before checking.
// Retain each usable shell as soon as it loads so a repair can use its tools
// even when dependency preparation fails.
func (s *Kindling) refresh(ctx context.Context, n int, env *sandbox.Env, work string, force bool) (string, error) {
	reload, cancel := context.WithTimeout(ctx, s.config().Limits.AttemptTimeout.Duration)
	defer cancel()
	name, argv := "refresh", s.config().Commands.Refresh
	if len(argv) == 0 {
		name, argv = "prepare", s.config().Commands.Prepare
	}
	for {
		next, report, err := s.loadEnv(reload, n, work, true)
		if err != nil || report != "" {
			if ctx.Err() == nil && errors.Is(reload.Err(), context.DeadlineExceeded) {
				return "Preparing the worktree's development shell exceeded the runtime limit.", nil
			}
			return report, err
		}
		changed := env.Tree != next.Tree
		*env = next
		if len(argv) == 0 || (!force && !changed) {
			return "", nil
		}
		_, report, err = s.runCommand(reload, n, name, argv, next, work, true)
		if err != nil || report != "" {
			return report, err
		}
		force = false
	}
}

// checkReloaded loads the shell work declares now, which a fixer may have
// repaired or broken, and checks work in it. env is left at the last shell that
// loaded.
func (s *Kindling) checkReloaded(ctx context.Context, n int, env *sandbox.Env, work string, conflicted []string) (bool, string, error) {
	report, err := s.refresh(ctx, n, env, work, true)
	if err != nil || report != "" {
		return false, report, err
	}
	return s.checkWork(ctx, n, env, work, conflicted)
}

// checkWork fails on any conflict marker left in conflicted, then runs the fix
// commands and the check on work.
func (s *Kindling) checkWork(ctx context.Context, n int, env *sandbox.Env, work string, conflicted []string) (bool, string, error) {
	markers, err := conflictMarkers(work, conflicted)
	if err != nil {
		return false, "", err
	}
	if len(markers) > 0 {
		return false, "Conflict markers remain at:\n\n" + strings.Join(markers, "\n"), nil
	}
	for _, fix := range s.config().Commands.Fix {
		ok, report, err := s.runCommand(ctx, n, "fix", fix, *env, work, false)
		if err != nil {
			return false, "", err
		}
		if !ok {
			s.log.Info("fix command failed; the check reports it", "issue", n, "command", strings.Join(fix, " "), "report", lastLines(report, 3))
		}
	}
	if report, err := s.refresh(ctx, n, env, work, false); err != nil || report != "" {
		return false, report, err
	}
	return s.runCommand(ctx, n, "check", s.config().Commands.Check, *env, work, false)
}

// delivery is one author attempt on a prepared worktree.
type delivery struct {
	dependants []int
	work       string // the worktree, already at the attempt's starting point
	expected   string // the branch's commit the push must replace; "" when it must not exist
	profile    string
	resume     string
	brief      string
	// conflicted lists files that held conflict markers when the attempt
	// started; a marker left in one fails the checks.
	conflicted []string
	files      map[string]string // extra files for the launch folder
}

const handoverBrief = "Stop work here. Return stopped with a handover need. Record what you tried and how each approach failed, what you concluded, what works in the worktree and what command demonstrates it, and whether to retry, design or split. Make no further changes."

// deliver runs the issue's author with check-and-fix rounds and, if the checks
// pass, commits, pushes and opens or updates the pull request.
func (s *Kindling) deliver(ctx context.Context, o observed, d delivery) error {
	n := o.issue.Number
	started := time.Now()
	first := d.brief
	applied, patch, err := s.ws.restore(ctx, d.work, n)
	if err != nil {
		s.log.Warn("restore kept work", "issue", n, "err", err)
	}
	var startingTree string
	if applied {
		first += "\n\nThe previous attempt's work is applied to /work, uncommitted; keep or revert any of it, guided by the handovers above."
	} else if patch != "" {
		d.files = maps.Clone(d.files)
		if d.files == nil {
			d.files = make(map[string]string)
		}
		d.files["kept.patch"] = patch
		first += "\n\nThe previous attempt's work did not apply to this starting point; it is in /launch/kept.patch."
		startingTree, err = s.ws.worktreeTree(ctx, d.work)
		if err != nil {
			s.log.Warn("record starting tree for kept work", "issue", n, "err", err)
		}
	}

	var unpublished string
	pushed := false
	var res roundsResult
	defer func() {
		// A met result carries evidence only. Leave any prior snapshot intact.
		if pushed || res.record.Outcome == outcomeMet {
			return
		}
		keepCtx := context.WithoutCancel(ctx)
		var err error
		if unpublished != "" {
			// The checked commit already holds the work and its starting
			// parent. Snapshotting its checkout would produce an empty diff.
			err = s.ws.setKept(keepCtx, n, unpublished)
		} else if startingTree == "" {
			err = s.ws.keep(keepCtx, d.work, n)
		} else {
			var tree string
			tree, err = s.ws.worktreeTree(keepCtx, d.work)
			// When the prior work was available only as a patch, an unchanged
			// checkout has nothing to replace that snapshot with.
			if err == nil && tree != startingTree {
				err = s.ws.keepTree(keepCtx, d.work, n, tree)
			}
		}
		if err != nil {
			s.log.Warn("keep work", "issue", n, "err", err)
		}
	}()
	env, unloadable, err := s.loadEnv(ctx, n, d.work, applied || len(d.conflicted) != 0)
	if err != nil {
		return err
	}
	if unloadable != "" {
		// Conflict markers can keep a tree's declarations from loading; the
		// implementer is there to remove them.
		if len(d.conflicted) == 0 {
			first += "\n\n" + unloadable + "\n\nYour tools come from the default branch's shell until the declarations load."
		} else {
			s.log.Info("conflicted tree does not load; starting in the base's environment", "issue", n)
		}
	}
	if len(s.config().Commands.Prepare) > 0 && unloadable == "" {
		ok, report, err := s.runCommand(ctx, n, "prepare", s.config().Commands.Prepare, env, d.work, true)
		if err != nil {
			return err
		}
		// Conflict markers can break the prepare command; the implementer is
		// there to remove them, and the refresh command fetches afterwards.
		if !ok {
			if len(d.conflicted) == 0 {
				return s.appendAttempt(ctx, n, Attempt{
					Role: o.authorRole(), Profile: d.profile, Outcome: outcomeFailed,
					Detail: "prepare failed: " + lastLines(report, 3), EnvID: env.ID, Started: started, Resumed: d.resume != "",
				})
			}
			s.log.Info("prepare failed on the conflicted tree", "issue", n, "report", lastLines(report, 3))
		}
	}

	var fixerFailure, reportPath string
	var investigation investigatorResult
	var priorInvestigation *Attempt
	if o.spike() && o.pr != nil {
		priorInvestigation = o.ledger.author(o.pr.Head.SHA, config.RoleInvestigator)
	}
	baseline := o.ledger.sessionBaseline(d.resume)
	var active *Attempt
	r := rounds{
		max:     s.config().Limits.Rounds,
		role:    o.authorRole(),
		reloads: s.config().Limits.Reloads,
		reload: func(tools []string) (string, error) {
			return s.reloadEnvironment(ctx, n, d.work, &env, tools)
		},
		attempt: func(rec *Attempt, turn agentTurn) (agentRun, error) {
			active = rec
			run, err := s.runAgent(ctx, n, rec, env, d.work, turn, baseline, d.files)
			baseline = run.sessionUsage
			return run, err
		},
		check: func() (bool, string, error) {
			// The turn may have declared a tool or a dependency: the checks,
			// and the next turn, get the environment the worktree now declares.
			report, err := s.refresh(ctx, n, &env, d.work, true)
			if err != nil || report != "" {
				return false, report, err
			}
			// A change outside the role's paths is a judgment error, so it goes
			// back to the author like any other failed round.
			if report, err := s.outsidePaths(ctx, d.work, o.authorRole()); err != nil || report != "" {
				return false, report, err
			}
			if o.spike() {
				var report string
				reportPath, report, err = s.spikeReport(ctx, d.work, n)
				if err != nil || report != "" {
					return false, report, err
				}
				if priorInvestigation != nil && !slices.EqualFunc(priorInvestigation.Followups, investigation.Followups, func(a, b Followup) bool {
					return a.Key == b.Key && a.Kind == b.Kind && a.Title == b.Title && a.Body == b.Body &&
						slices.Equal(a.Blocks, b.Blocks) && slices.Equal(a.After, b.After)
				}) {
					// Review is keyed to the commit. A revised filing must be visible in the report diff.
					changed, err := s.ws.changedFrom(ctx, d.work, "HEAD", ":(literal)"+reportPath)
					if err != nil {
						return false, "", err
					}
					if len(changed) == 0 {
						return false, spikeFollowupReportInstruction, nil
					}
				}
			}
			passed, report, err := s.checkWork(ctx, n, &env, d.work, d.conflicted)
			if passed || err != nil || !o.design() {
				return passed, report, err
			}
			// A design's failed check is mechanical, such as a broken link, so
			// the fixer gets it once; the designer never does.
			brief, err := s.checkFixBrief(ctx, o, report)
			if err != nil {
				return false, "", err
			}
			rec, _, err := s.mechanical(ctx, o, config.RoleFixer, "", env, d.work, brief, nil, func() (bool, string, error) {
				if report, err := s.outsidePaths(ctx, d.work, o.authorRole()); err != nil || report != "" {
					return false, report, err
				}
				return s.checkReloaded(ctx, n, &env, d.work, d.conflicted)
			})
			// The embedded fixer has finished even if the designer is interrupted later.
			if err == nil || ctx.Err() == nil {
				err = errors.Join(err, s.appendAttempt(ctx, n, rec))
			}
			if err == nil && rec.Outcome != outcomeDone {
				fixerFailure = fmt.Sprintf("the fixer could not make the checks pass: %s", lastLines(rec.Detail, 3))
			}
			return rec.Outcome == outcomeDone, report, err
		},
		giveUp:    func() string { return fixerFailure },
		canResume: s.canResume(d.profile),
	}
	limit := s.config().Limits.AuthorFollowUps
	if o.design() {
		limit = s.config().Limits.FiledDrafts
	}
	r.validate = func(res implementerResult, _ json.RawMessage) (string, error) {
		return s.checkResultDrafts(ctx, n, o.authorRole(), res.Drafts, limit, nil)
	}
	if o.spike() {
		r.refusalRound = true
		r.validate = func(_ implementerResult, raw json.RawMessage) (string, error) {
			investigation = investigatorResult{}
			if err := json.Unmarshal(raw, &investigation); err != nil {
				return fmt.Sprintf("Your result's follow-ups cannot be filed: %s. Correct them and end your turn with the result again.", err), nil
			}
			problems := validateFollowups(o.spawned, d.dependants, investigation.Followups)
			if field.HasClosingReference(investigation.CommitSubject) || field.HasClosingReference(investigation.CommitBody) {
				problems = append(problems, "the commit message must refer to issues without closing them")
			}
			if investigation.Answer != "answered" && investigation.Answer != "inconclusive" {
				problems = append(problems, "answer must be answered or inconclusive")
			}
			if len(problems) > 0 {
				return fmt.Sprintf("Your result's follow-ups cannot be filed: %s. Correct them and end your turn with the result again.", strings.Join(problems, "; ")), nil
			}
			drafts := make([]draft, len(investigation.Followups))
			for i, f := range investigation.Followups {
				drafts[i] = followupDraft(f, nil, f.Blocks)
			}
			report, err := s.checkResultDrafts(ctx, n, o.authorRole(), drafts, 5, nil)
			return strings.ReplaceAll(report, "drafts", "follow-ups"), err
		}
	}
	var handoverRun agentRun
	var ranHandover bool
	if o.authorRole() == config.RoleImplementer {
		template := s.config().Templates[config.RoleImplementer]
		// A result that breaks the template goes back for one repair, as one
		// that breaks the drafts rules does.
		r.decode = func(raw json.RawMessage) (implementerResult, []string) {
			return decodeImplementer(template, raw, o.authorDrafts())
		}
		r.refusalRound = true
		r.handover = func(session string) (Need, bool) {
			// runAgent checkpoints into this copy. Clone slices it can update
			// before merging the handover's usage into the final attempt.
			checkpoint := *active
			checkpoint.Usage = slices.Clone(active.Usage)
			checkpoint.OtherModels = slices.Clone(active.OtherModels)
			turn := agentTurn{text: handoverBrief, resume: session, timeout: s.config().Limits.HandoverTimeout.Duration}
			run, err := s.runAgent(ctx, n, &checkpoint, env, d.work, turn, baseline, d.files, template.Schema())
			handoverRun, ranHandover = run, run.resume != "" || run.session != ""
			if err != nil || run.outcome != "" {
				return Need{}, false
			}
			result, problems := decodeImplementer(template, run.result, nil)
			if len(problems) > 0 {
				return Need{}, false
			}
			return result.Need, result.Status == outcomeStopped && result.Need.Kind == needHandover &&
				len(validateNeed(r.role, result.Need)) == 0
		}
	}
	res, err = r.run(Attempt{
		Role: o.authorRole(), Profile: d.profile, EnvID: env.ID, Started: started, PlanStarted: o.planScope(), Resumed: d.resume != "",
	}, first, d.resume)
	rec := res.record
	if ranHandover {
		rec.addRun(handoverRun)
	}
	// Once a model has run, every way out records the attempt, so its spend
	// counts and the attempt limit holds even when kindling's own step fails.
	record := func(err error) error {
		if ctx.Err() != nil {
			return err
		}
		if err != nil {
			rec.Outcome, rec.Detail = outcomeFailed, err.Error()
		}
		s.writeLastReport(n, res.report)
		return errors.Join(err, s.appendAttempt(ctx, n, rec))
	}
	if err != nil {
		return record(err)
	}
	if rec.Outcome == outcomeMet {
		if err := s.checkMet(ctx, d.work, res.result.Met, &rec); err != nil {
			return record(err)
		}
		return record(nil)
	}
	if rec.Outcome != outcomeDone {
		return record(nil)
	}

	msg, err := commitMessage(ctx, res.result.CommitSubject, res.result.CommitBody, n)
	if err != nil {
		return record(err)
	}
	unpublished, err = s.ws.commit(ctx, d.work, msg)
	head := unpublished
	if err != nil {
		return record(err)
	}
	kept := o.applyingPlan() && o.pr != nil
	if head == "" {
		if !kept || res.result.Status != "done" {
			rec.Outcome, rec.Detail = outcomeNoChanges, "reported done without changing any file"
			return record(nil)
		}
		head, rec.Unchanged = d.expected, true
	}
	if kept {
		rec.KeptPRSummary = &res.result.Summary
	}
	// The ledger records delivery before opening or updating the PR, so
	// reconcile can finish that write without running the author again.
	rec.Head = head
	drafts := res.result.Drafts
	if o.spike() {
		rec.Answer, rec.Followups = investigation.Answer, investigation.Followups
		rec.Dependants, rec.Report = d.dependants, reportPath
		rec.Detail = res.result.Summary
		drafts = nil
	}
	if err := s.pushDelivery(ctx, n, d.work, d.expected, []Attempt{rec}, 0, drafts); err != nil {
		return err
	}
	pushed = true
	if err := s.ws.drop(ctx, n); err != nil {
		s.log.Warn("drop kept work", "issue", n, "err", err)
	}
	if kept {
		return s.ensurePR(ctx, o, res.result.Summary, head)
	}
	return s.ensurePR(ctx, o, res.result.Summary, "")
}

func spikeReportPattern(n int) string {
	return fmt.Sprintf(":(glob)docs/spikes/%d-*.md", n)
}

func (s *Kindling) spikeReport(ctx context.Context, work string, n int) (path, report string, err error) {
	paths, err := s.ws.changedFrom(ctx, work, "origin/"+s.defaultBranch, spikeReportPattern(n))
	if err != nil {
		return "", "", err
	}
	if len(paths) != 1 {
		return "", fmt.Sprintf("Add or change exactly one report at docs/spikes/%d-<slug>.md. Found %d matching files: %q.", n, len(paths), paths), nil
	}
	return paths[0], "", nil
}

// pushDelivery records the checked batch before its leased push. A repeat
// settles the original row from GitHub's exact branch or PR head. An unchanged
// kept PR only needs the durable plan application before its PR edit.
func (s *Kindling) pushDelivery(ctx context.Context, n int, work, expected string, batch []Attempt, final int, drafts []draft) error {
	a := batch[final]
	if err := s.store.edit(n, func(d *issueDocument) {
		if a.Role == config.RoleDesigner || len(drafts) > 0 {
			d.addAttemptDrafts(n, a, drafts)
		}
		// Once staged, push recovery owns these records, including on restart.
		for _, rec := range batch {
			d.removeRunning(rec.Started)
		}
		start := len(d.Ledger.Attempts)
		d.Ledger.Attempts = append(d.Ledger.Attempts, batch...)
		if a.Unchanged {
			d.showLedger(n)
			return
		}
		d.Push = &pendingPush{Start: start, End: start + len(batch), Attempt: start + final, Outcome: a.Outcome, Expected: expected}
		d.Ledger.Attempts[d.Push.Attempt].Outcome = outcomePushing
	}); err != nil {
		return err
	}
	if !a.Unchanged {
		if err := s.ws.push(ctx, work, branchName(n), expected, a.Head); err != nil {
			// Repeating this write only overwrites the pending push's error field.
			if storeErr := s.store.edit(n, func(d *issueDocument) {
				if d.Push != nil {
					d.Push.Error = truncateBytes(err.Error(), 2000)
				}
			}); storeErr != nil {
				s.log.Error("record push error", "issue", n, "err", storeErr)
			}
			return err
		}
		if err := s.settlePush(n, true); err != nil {
			return err
		}
	}
	return s.publishPending(ctx, n)
}

func (s *Kindling) settlePush(n int, landed bool) error {
	return s.store.edit(n, func(d *issueDocument) {
		p := d.Push
		if p == nil {
			return
		}
		if landed {
			d.Ledger.Attempts[p.Attempt].Outcome = p.Outcome
		} else {
			a := &d.Ledger.Attempts[p.Attempt]
			diagnostic := p.Error
			if diagnostic == "" {
				diagnostic = "no push error was recorded"
			}
			a.Outcome = outcomePushFailed
			a.Detail = fmt.Sprintf("Push of %s to %s (expected lease %q) did not land. %s", a.Head, branchName(n), p.Expected, diagnostic)
			for i := p.Start; i < p.End; i++ {
				if i != p.Attempt {
					// No other row in this batch records a delivered head.
					d.Ledger.Attempts[i].Head = ""
				}
			}
		}
		d.Push = nil
		d.showLedger(n)
	})
}

// reviewJob reviews the pull request head and posts the verdict.
func (s *Kindling) reviewJob(ctx context.Context, o observed, profile string) error {
	n, head := o.issue.Number, o.pr.Head.SHA
	started := time.Now()

	work, env, diff, err := s.readOnlyCheckout(ctx, n, head)
	if err != nil {
		return err
	}
	files := map[string]string{"diff.patch": diff}
	haveChanges := false
	var added map[string]map[int]bool
	if o.review != nil {
		changes, err := s.ws.changesSince(ctx, work, o.review.Head)
		if err != nil {
			if ctx.Err() != nil {
				return err
			}
			s.log.Warn("read the changes since the earlier review; demoting nothing", "issue", n, "from", o.review.Head, "err", err)
		} else {
			files["changes.patch"] = changes
			haveChanges = true
			added = addedLines(changes)
		}
	}
	brief, err := s.reviewBrief(ctx, o, haveChanges)
	if err != nil {
		return err
	}
	rec := Attempt{
		Role: o.reviewRole(), Profile: profile, Head: head, EnvID: env.ID, Started: started,
		PlanStarted: o.planScope(),
	}
	var result reviewerResult
	// read takes the run's result into rec and returns what makes it unusable.
	read := func(run agentRun) ([]string, error) {
		if run.outcome != "" {
			rec.Outcome, rec.Detail = run.outcome, run.detail
			return nil, nil
		}
		result = reviewerResult{}
		if err := json.Unmarshal(run.result, &result); err != nil {
			rec.Outcome, rec.Detail = outcomeFailed, "result does not match the schema: "+err.Error()
			return nil, nil
		}
		rec.Outcome = result.Verdict
		return s.reviewRefusals(ctx, o, result.Findings)
	}
	if err := s.runWithRepair(ctx, n, &rec, env, work, brief, files, read); err != nil {
		return err
	}
	if rec.Outcome != outcomeApprove && rec.Outcome != outcomeChanges && rec.Outcome != outcomeDesign {
		return s.appendAttempt(ctx, n, rec)
	}

	// A later round only shrinks: blocking findings outside the lines added since
	// the earlier review, and carrying none of its findings, become nits.
	review := settle(result, o.review, added)
	review.Head, review.Profile, review.PlanStarted = head, profile, o.planScope()
	review.Risky = rec.Role == config.RoleRiskyReviewer
	review.Family, review.Author = s.familyRelation(o, profile)
	rec.Outcome = review.Verdict

	// The ledger is written first: a crash before the review is recorded costs a
	// repeated review, never an unrecorded spend.
	if err := s.appendAttempt(ctx, n, rec); err != nil {
		return err
	}
	return s.recordReview(ctx, n, o.pr.Number, review)
}

// repairResult gives a refused result one correction turn and reads it again.
func (s *Kindling) repairResult(ctx context.Context, n int, rec *Attempt, env sandbox.Env, work, brief, what string,
	run agentRun, files map[string]string, problems []string, read func(agentRun) ([]string, error),
) error {
	if len(problems) == 0 {
		return nil
	}
	refused := "result refused"
	if what == "result" {
		refused = "need refused"
	}
	if run.session == "" || !s.canResume(rec.Profile) {
		rec.Outcome, rec.Detail = outcomeFailed, refused+", and the session cannot be resumed to repair it: "+strings.Join(problems, "; ")
		return nil
	}
	fix := repairBrief(problems, what)
	turn := agentTurn{
		text: fix, resume: run.session,
		freshBrief: brief + "\n\n## Result to repair\n\n" + string(run.result) + "\n\n" + fix,
	}
	// The resumed report includes the first run's usage, which is already
	// recorded on rec and serves as the baseline for this turn.
	repair, err := s.runAgent(ctx, n, rec, env, work, turn, run.sessionUsage, files)
	if err != nil {
		if ctx.Err() != nil {
			return err
		}
		rec.Outcome, rec.Detail = outcomeFailed, err.Error()
		return errors.Join(err, s.appendAttempt(ctx, n, *rec))
	}
	problems, err = read(repair)
	if err == nil && len(problems) > 0 {
		rec.Outcome, rec.Detail = outcomeFailed, refused+" again after the repair turn: "+strings.Join(problems, "; ")
	}
	return err
}

// runWithRepair gives a result refused by read one repair turn in the same session.
func (s *Kindling) runWithRepair(ctx context.Context, n int, rec *Attempt, env sandbox.Env, work, brief string, files map[string]string, read func(agentRun) ([]string, error)) error {
	run, err := s.runAgent(ctx, n, rec, env, work, agentTurn{text: brief}, nil, files)
	if err != nil {
		return err
	}
	problems, err := read(run)
	if err != nil {
		return err
	}
	return s.repairResult(ctx, n, rec, env, work, brief, "review", run, files, problems, read)
}

// planJob asks the planner for an initial or replacement plan. The ledger
// records the attempt before the plan itself. A stop between those records
// costs a repeated plan, and a missing display is retried from its record.
func (s *Kindling) planJob(ctx context.Context, o observed) error {
	n := o.issue.Number
	profile := escalate(o.ledger, config.RolePlanner, s.config().Roles[config.RolePlanner].Profiles, 0)
	started := time.Now()
	work, env, _, err := s.readOnlyCheckout(ctx, n, "origin/"+s.defaultBranch)
	if err != nil {
		return err
	}
	brief, err := s.planBrief(ctx, o)
	if err != nil {
		return err
	}
	rec := Attempt{Role: config.RolePlanner, Profile: profile, EnvID: env.ID, Started: started}
	run, err := s.runAgent(ctx, n, &rec, env, work, agentTurn{text: brief}, nil, nil)
	if err != nil {
		return err
	}

	var result plannerResult
	read := func(run agentRun) ([]string, error) {
		rec.Outcome, rec.Detail = run.outcome, run.detail
		if run.outcome != "" {
			return nil, nil
		}
		result = plannerResult{}
		switch err := json.Unmarshal(run.result, &result); {
		case err != nil:
			rec.Outcome, rec.Detail = outcomeFailed, "result does not match the schema: "+err.Error()
		case result.Status == outcomeStopped:
			problems := validateNeed(rec.Role, result.Need)
			if len(problems) == 0 {
				rec.stop(result.Need)
			}
			return problems, nil
		case result.Status == outcomeMet:
			return nil, s.checkMet(ctx, work, result.Met, &rec)
		case result.Status != "plan" || strings.TrimSpace(result.Plan) == "":
			rec.Outcome, rec.Detail = outcomeFailed, "returned no plan"
		default:
			rec.Outcome = outcomePlanned
		}
		return nil, nil
	}
	problems, err := read(run)
	if err != nil {
		return err
	}
	if err := s.repairResult(ctx, n, &rec, env, work, brief, "result", run, nil, problems, read); err != nil {
		return err
	}
	if err := s.appendAttempt(ctx, n, rec); err != nil {
		return err
	}
	if rec.Outcome != outcomePlanned {
		return nil
	}
	plan := Plan{Started: started, Profile: profile, Text: result.Plan, Risk: result.Risk}
	return s.recordDisplay(ctx, n, func(d *issueDocument) {
		addRecord(&d.Plans, plan, n, keyMarker(kindPlan, timeKey(started)), renderPlan(plan))
	})
}

// recheckJob asks a cheap model whether the review of a head still holds for
// the head a mechanical rebase made from it, by comparing the change as
// reviewed with the change now. A review that holds is carried over;
// otherwise the ledger records why and the head gets a full review. The ledger
// is written first, so an interrupted recording can cost a repeated recheck.
func (s *Kindling) recheckJob(ctx context.Context, o observed, profile string) error {
	n, head, reviewed := o.issue.Number, o.pr.Head.SHA, o.review.Head
	started := time.Now()
	work, env, current, err := s.readOnlyCheckout(ctx, n, head)
	if err != nil {
		return err
	}
	rec := Attempt{Role: config.RoleRechecker, Profile: profile, Head: head, EnvID: env.ID, Started: started, PlanStarted: o.planScope()}
	before, err := s.ws.git(ctx, work, nil, "diff", "origin/"+s.defaultBranch+"..."+reviewed)
	if err != nil {
		// Without the reviewed change there is nothing to compare: review in full.
		rec.Outcome, rec.Detail = outcomeFailed, "reviewed head unavailable: "+err.Error()
		return s.appendAttempt(ctx, n, rec)
	}
	changes, err := s.ws.interdiff(ctx, work, "origin/"+s.defaultBranch, reviewed, head)
	if err != nil {
		return err
	}
	var result recheckerResult
	if changes == "" {
		// Nothing differs between the reviewed change and the rebased one, so
		// there is nothing for a model to judge. A repeat after an interrupted
		// recording appends another identical entry, as a repeated model run does.
		result.Summary = "No model was asked: the interdiff was empty."
		rec.Outcome, rec.Detail = outcomeHolds, result.Summary
	} else {
		brief, err := s.recheckBrief(ctx, o)
		if err != nil {
			return err
		}
		files := map[string]string{"reviewed.patch": before, "current.patch": current, "interdiff.patch": changes}
		run, err := s.runAgent(ctx, n, &rec, env, work, agentTurn{text: brief}, nil, files)
		if err != nil {
			return err
		}

		rec.Outcome, rec.Detail = run.outcome, run.detail
		if run.outcome == "" {
			if err := json.Unmarshal(run.result, &result); err != nil {
				rec.Outcome, rec.Detail = outcomeFailed, "result does not match the schema: "+err.Error()
			} else {
				rec.Outcome, rec.Detail = result.Verdict, result.Summary
			}
		}
	}
	if err := s.appendAttempt(ctx, n, rec); err != nil {
		return err
	}
	if rec.Outcome != outcomeHolds {
		return nil
	}
	// carryReview copies the source review, so the family relation of this
	// head's author goes on the copy, not on the original review.
	src := *o.review
	finding := fmt.Sprintf("`%s` found that kindling's rebase onto the base kept the change.", profile)
	if changes == "" {
		finding = "The interdiff was empty, so kindling's rebase onto the base kept the change."
	} else {
		src.Family, src.Author = s.familyRelation(o, profile)
	}
	note := fmt.Sprintf("%s %s", finding, result.Summary)
	return s.carryReview(ctx, n, o.pr.Number, src, head, note)
}

// readOnlyCheckout prepares a worktree at head for an agent that only reads
// it, with the change against the default branch.
func (s *Kindling) readOnlyCheckout(ctx context.Context, n int, head string) (work string, env sandbox.Env, diff string, err error) {
	if err = s.ws.sync(ctx); err != nil {
		return
	}
	if work, err = s.ws.checkout(ctx, n, head); err != nil {
		return
	}
	if diff, err = s.ws.diff(ctx, work, "origin/"+s.defaultBranch); err != nil {
		return
	}
	// A head whose shell does not load is judged in the base's: the diff shows why.
	env, _, err = s.loadEnv(ctx, n, work, false)
	return
}

// family returns the model family of a configured profile.
func (s *Kindling) family(profile string) string {
	_, m := s.config().Profile(profile)
	return m.Family
}

// deliveryPRBody is the body of kindling's pull request for issue n. The
// trailer and boilerplate refer to the issue without a GitHub closing keyword.
// Kindling closes the issue after filing the drafts. phase.go compares an
// observed body with this text, so both must use it.
func deliveryPRBody(n int, summary string) string {
	return fmt.Sprintf("%s\n\n_Opened by kindling. The ledger of attempts is on the issue. Kindling finishes the issue after the merge, once the issues this change drafts are filed._\n\n%s\n", neutralise(summary), issueTrailer(n))
}

// ensurePR opens the branch's pull request as a draft, or updates the open one.
// It looks the pull request up by branch first, so a repeat finds it. When
// applying a plan to a kept PR, the checked head and PR number must still
// match. Its body is observed again before a future reconcile can review or
// merge the checked head.
func (s *Kindling) ensurePR(ctx context.Context, o observed, summary, keptHead string) error {
	n, title := o.issue.Number, o.issue.Title
	body := deliveryPRBody(n, summary)
	pr, err := s.gh.PRForBranch(ctx, branchName(n))
	if err != nil {
		return err
	}
	if keptHead != "" {
		if pr == nil || pr.State != "open" || pr.Number != o.pr.Number || pr.Head.SHA != keptHead {
			return fmt.Errorf("PR #%d is not open at the checked replacement head %s", o.pr.Number, shortSHA(keptHead))
		}
		if strings.TrimSpace(pr.Body) == strings.TrimSpace(body) {
			return nil
		}
	}
	if pr != nil && pr.State == "open" {
		return s.gh.EditPR(ctx, pr.Number, title, body)
	}
	_, err = s.gh.CreatePR(ctx, branchName(n), s.defaultBranch, title, body, true)
	return err
}

func (s *Kindling) canResume(profile string) bool {
	p, _ := s.config().Profile(profile)
	return s.harnesses[p.Harness].Capabilities().Resume
}

const lastCheckName = "last-check.md"

// writeLastReport replaces the previous report so triage sees the latest
// check failure, if any.
func (s *Kindling) writeLastReport(n int, report string) {
	if err := os.WriteFile(filepath.Join(s.ws.issueDir(n), lastCheckName), []byte(report), 0o644); err != nil {
		s.log.Warn("write last check report", "issue", n, "err", err)
	}
}

func branchName(n int) string { return fmt.Sprintf("kindling/issue-%d", n) }

// branchIssue is the inverse of branchName.
func branchIssue(branch string) (int, bool) {
	var n int
	if _, err := fmt.Sscanf(branch, "kindling/issue-%d", &n); err != nil || branchName(n) != branch {
		return 0, false
	}
	return n, true
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	out := strings.Join(lines, "\n")
	if len(out) > 4000 {
		out = "…" + out[len(out)-4000:]
	}
	return out
}

// outsidePaths fails a change that touches a path outside the patterns of
// role's configuration, with a report naming the paths. It runs where the
// commit is made, before the checks, so the agent cannot skip it.
func (s *Kindling) outsidePaths(ctx context.Context, work, role string) (string, error) {
	paths, err := s.ws.outside(ctx, work, s.config().Roles[role].Paths)
	if err != nil || len(paths) == 0 {
		return "", err
	}
	return fmt.Sprintf("The %s may change only files matching %s. Your change also touches:\n\n- %s\n\nRevert those paths.",
		role, strings.Join(s.config().Roles[role].Paths, ", "), strings.Join(paths, "\n- ")), nil
}

// fixChecksJob has the fixer make a design head that fails CI pass again, and
// pushes the result as the head's replacement. A repeat after a lost push finds
// the branch moved and fails the lease; the ledger then lacks the fixer's
// attempt, which only costs the attempt limit one spare.
func (s *Kindling) fixChecksJob(ctx context.Context, o observed, act action) error {
	n, head := o.issue.Number, act.fix.head
	if err := s.ws.sync(ctx); err != nil {
		return err
	}
	work, err := s.ws.checkout(ctx, n, head)
	if err != nil {
		return err
	}
	env, unloadable, err := s.prepare(ctx, n, work)
	if err != nil {
		return err
	}
	var failures strings.Builder
	if act.fix.group {
		failures.WriteString(mergeGroupEvidence + "\n\n")
	}
	for _, job := range act.fix.ci {
		fmt.Fprintf(&failures, "### %s: %s\n\n%s\n\n", job.Name, job.Conclusion, s.ciExcerpt(ctx, job.ID))
	}
	if unloadable != "" {
		failures.WriteString(unloadable + "\n\n")
	}
	brief, err := s.checkFixBrief(ctx, o, failures.String())
	if err != nil {
		return err
	}
	rec, drafts, err := s.mechanical(ctx, o, config.RoleFixer, head, env, work, brief, nil, func() (bool, string, error) {
		if report, err := s.outsidePaths(ctx, work, o.authorRole()); err != nil || report != "" {
			return false, report, err
		}
		return s.checkReloaded(ctx, n, &env, work, nil)
	})
	if err == nil && rec.Outcome == outcomeDone {
		// The fix belongs to the head's commit, whose message the merge takes.
		var fixed string
		if fixed, err = s.ws.amend(ctx, work); err == nil && fixed == head {
			rec.Outcome, rec.Detail = outcomeNoChanges, "reported done without changing any file"
		} else if err == nil {
			rec.Head = fixed
			return s.pushDelivery(ctx, n, work, head, []Attempt{rec}, 0, drafts)
		}
	}
	if err != nil {
		if ctx.Err() != nil {
			return err
		}
		rec.Outcome, rec.Detail = outcomeFailed, err.Error()
	}
	return errors.Join(err, s.appendAttempt(ctx, n, rec))
}

// draftItem is draftItemSchema with the kinds a draft may have. A finding's
// draft also allows the empty kind, because every property of a result is
// required, so a finding that files nothing returns an empty draft.
func draftItem(kinds string) string {
	return strings.ReplaceAll(draftItemSchema, "KINDS", kinds)
}

// reviewRefusals lists what makes a reviewer's findings unusable: the grounds
// and carries refusals lists, and a follow-up draft that cannot be filed or
// reuses the key of an author's follow-up in force. The drafts are checked
// alone and in order, as they are filed.
func (s *Kindling) reviewRefusals(ctx context.Context, o observed, findings []Finding) ([]string, error) {
	limit := s.config().Limits.ReviewFollowUps
	problems := refusals(findings, o.review, limit)
	if o.spike() {
		for i, finding := range findings {
			if finding.Severity == severityFollowUp {
				problems = append(problems, fmt.Sprintf("finding %d: a spike's review asks for a missing follow-up as a blocking finding; it files nothing itself", i+1))
			}
		}
		return problems, nil
	}
	drafts := followUpDrafts(findings)
	if len(drafts) == 0 || len(drafts) > limit {
		return problems, nil
	}
	if _, err := s.checkDrafts(ctx, o.issue.Number, drafts); err != nil {
		var r refusal
		if !errors.As(err, &r) {
			return nil, err
		}
		problems = append(problems, "follow-up drafts cannot be filed: "+r.Error())
	}
	if key, ok := reusedKey(drafts, o.followUps); ok {
		problems = append(problems, fmt.Sprintf("follow-up draft %q reuses the key of an author's follow-up in force; do not repeat it", key))
	}
	return problems, nil
}

func (s *Kindling) scoutJob(ctx context.Context, o observed, act action) error {
	n, head := o.issue.Number, o.pr.Head.SHA
	rec := Attempt{Role: config.RoleScout, Profile: s.scoutProfile(o), Head: head, Started: time.Now(), PlanStarted: o.planScope(), Trigger: act.scout.trigger}
	work, env, diff, err := s.readOnlyCheckout(ctx, n, head)
	if err != nil {
		return err
	}
	rec.EnvID = env.ID
	files := map[string]string{"diff.patch": diff}
	if o.scout != nil {
		// The scouted head must still be an ancestor: after a rebase the
		// changes since it would mix in the default branch's work.
		descends, err := s.ws.ancestor(ctx, work, o.scout.Head, "HEAD")
		if err != nil {
			return err
		}
		if descends {
			changes, err := s.ws.changesSince(ctx, work, o.scout.Head)
			if err != nil {
				return err
			}
			files["changes.patch"] = changes
		}
	}
	marks, err := s.ws.marked(ctx, head, s.config().Architecture.Marker)
	if err != nil {
		return err
	}
	_, haveChanges := files["changes.patch"]
	brief, err := s.scoutBrief(ctx, o, *act.scout, marks, haveChanges)
	if err != nil {
		return err
	}
	added, err := s.ws.changeAdded(ctx, work, "origin/"+s.defaultBranch)
	if err != nil {
		return err
	}
	docs, err := s.ws.matching(ctx, work, s.config().Architecture.Docs)
	if err != nil {
		return err
	}

	var result scoutResult
	read := func(run agentRun) ([]string, error) {
		result = scoutResult{}
		if !readArchitectureResult(&rec, run, &result) {
			return nil, nil
		}
		counts := headLines{ws: s.ws, ctx: ctx, rev: head, counts: map[string]int{}}
		for _, c := range result.Candidates {
			counts.read(c.Added.Path)
			for _, site := range c.Sites {
				counts.read(site.At.Path)
				for _, at := range site.Callers {
					counts.read(at.Path)
				}
			}
			for _, at := range c.Designs {
				counts.read(at.Path)
			}
		}
		rec.Outcome = outcomeScouted
		return validateCandidates(counts.counts, added, docs, result.Candidates), counts.err
	}
	if err := s.runWithRepair(ctx, n, &rec, env, work, brief, files, read); err != nil {
		return err
	}
	if rec.Outcome == outcomeScouted {
		rec.Candidates = len(result.Candidates)
	}
	// The ledger accounts for the spend before publishing. Observation can
	// request a replacement report if interrupted after writing its entry.
	if err := s.appendAttempt(ctx, n, rec); err != nil {
		return err
	}
	if rec.Outcome == outcomeScouted {
		report := scoutReport{Started: rec.Started, Head: head, Searched: result.Searched, Candidates: result.Candidates}
		return s.recordScout(ctx, n, o.pr.Number, report)
	}
	return nil
}

func (s *Kindling) archReviewJob(ctx context.Context, o observed, profile string) error {
	n, head := o.issue.Number, o.pr.Head.SHA
	rec := Attempt{Role: config.RoleArchitecture, Profile: profile, Head: head, Started: time.Now(), PlanStarted: o.planScope()}
	work, env, diff, err := s.readOnlyCheckout(ctx, n, head)
	if err != nil {
		return err
	}
	rec.EnvID = env.ID
	marks, err := s.ws.marked(ctx, head, s.config().Architecture.Marker)
	if err != nil {
		return err
	}
	moreAllowed := !o.scoutRan(head, scoutMore)
	brief, err := s.archBrief(ctx, o, marks, moreAllowed)
	if err != nil {
		return err
	}
	added, err := s.ws.changeAdded(ctx, work, "origin/"+s.defaultBranch)
	if err != nil {
		return err
	}
	check := instanceCheck{added: added, moreAllowed: moreAllowed}
	for _, c := range o.scoutReport.Candidates {
		for _, site := range c.Sites {
			check.sites = append(check.sites, site.At)
		}
	}
	if earlier := o.latestJudged; earlier != nil {
		if o.ledger.keptChange(head, earlier.Head) {
			check.judgedOnHead = o.judgedOnHead
		} else {
			check.earlier = earlier.Instances
			changes, err := s.ws.changesSince(ctx, work, earlier.Head)
			if err != nil {
				return err
			}
			check.since = addedLines(changes)
		}
	}

	var result archResult
	read := func(run agentRun) ([]string, error) {
		result = archResult{}
		if !readArchitectureResult(&rec, run, &result) {
			return nil, nil
		}
		counts := headLines{ws: s.ws, ctx: ctx, rev: head, counts: map[string]int{}}
		if result.Status == "judged" {
			for _, in := range result.Instances {
				counts.read(in.Added.Path)
				for _, at := range in.Existing {
					counts.read(at.Path)
				}
			}
		}
		check.lines = counts.counts
		return validateInstances(check, result), counts.err
	}
	if err := s.runWithRepair(ctx, n, &rec, env, work, brief, map[string]string{"diff.patch": diff}, read); err != nil {
		return err
	}
	if rec.Outcome != "" {
		return s.appendAttempt(ctx, n, rec)
	}

	var missing []string
	if result.Status == outcomeMore {
		rec.Outcome, rec.Detail = outcomeMore, result.More
	} else {
		rec.Outcome, rec.Detail, rec.Instances = outcomeStructured, result.Summary, result.Instances
		// Validation has already established that every named path exists.
		missing = unmarkedFiles(result.Instances, marks, func(string) bool { return true })
		if len(archFindings(result.Instances, missing, s.config().Architecture.Marker)) > 0 {
			rec.Outcome = outcomeRestructure
		}
	}
	if err := s.appendAttempt(ctx, n, rec); err != nil {
		return err
	}
	return s.recordArchitecture(ctx, n, o.pr.Number, rec, missing)
}

func readArchitectureResult(rec *Attempt, run agentRun, result any) bool {
	rec.Outcome, rec.Detail = run.outcome, run.detail
	if rec.Outcome != "" {
		return false
	}
	if err := json.Unmarshal(run.result, result); err != nil {
		rec.Outcome, rec.Detail = outcomeFailed, "result does not match the schema: "+err.Error()
		return false
	}
	return true
}

// headLines memoizes reads during validation and retains the first git error.
type headLines struct {
	ws     *workspace
	ctx    context.Context
	rev    string
	counts map[string]int
	err    error
}

func (h *headLines) read(path string) {
	if _, ok := h.counts[path]; ok || h.err != nil {
		return
	}
	lines, _, err := h.ws.blobLines(h.ctx, h.rev, path)
	h.err = err
	h.counts[path] = len(lines)
}

func (s *Kindling) missingMarks(ctx context.Context, head string, instances []Instance) ([]string, error) {
	if !slices.ContainsFunc(instances, func(in Instance) bool {
		return in.Decision == decisionLeave || in.Decision == decisionIssue
	}) {
		return nil, nil
	}
	marks, err := s.ws.marked(ctx, head, s.config().Architecture.Marker)
	if err != nil {
		return nil, err
	}
	missing := unmarkedFiles(instances, marks, func(path string) bool {
		if err != nil {
			return false
		}
		var present bool
		_, present, err = s.ws.blobLines(ctx, head, path)
		return present
	})
	return missing, err
}
