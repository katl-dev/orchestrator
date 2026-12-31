package roles

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/issues"
)

// Context supplies facts needed to check a role's result.
type Context struct {
	// RequestKind is the requested Planner result (plan, workflow or journey).
	// Empty leaves the request unspecified for validation without a lease.
	RequestKind     string
	MarkConfigured  bool
	Marked          bool
	HasWorkflow     bool
	LaterRound      bool
	EarlierFindings int
	// Elsewhere lists the sites for each of the finder's numbered findings,
	// including an empty slice for each finding without sites.
	Elsewhere    [][]field.Location
	OpenIssues   [][]int // Open issue matches listed for each finding.
	FollowUpKeys []string
	// CallKinds maps each call number of a journey's record to its
	// position's kind: user, world or setup.
	CallKinds map[int]string
	// HeadLine returns the text without the newline at a one-based line of the
	// reviewed head. It returns false when the file or line does not exist.
	HeadLine func(path string, line int) (string, bool)
	// AllowMissingInactive lets stored results omit inactive or optional
	// properties that may have been added after the result was written.
	AllowMissingInactive bool
	// Record lists the issue and pull request numbers in a washup's record.
	Record []int
	// Priorities lists the target's configured priorities, highest first.
	Priorities []string
	// DraftCap can lower the washup or Designer split draft limit. Zero uses the template limit.
	DraftCap int
	// SpikeDependants lists the spike's open dependants shown at grant.
	SpikeDependants []int
	// SpikeFiledByLoop reports whether the control loop filed the spike.
	SpikeFiledByLoop bool
	// RequiredSection names the target's configured intake acceptance section.
	RequiredSection string
	// ReleaseCandidates lists the issue numbers shown to the Release planner.
	ReleaseCandidates []int
	// ReleaseCapacity is the configured release.size. That setting must be
	// positive, so zero means the lease lost the value and permits no issues.
	ReleaseCapacity int
	// Refusal allows the Journey judge to answer spent.
	Refusal bool
	// Architecture is the evidence frozen with an architecture review grant.
	Architecture *ArchitectureContext
}

// Problem reports an invalid value at its path in the result.
type Problem struct {
	Path    string
	Message string
}

const (
	unknownProperty = "unknown property"
	undeclaredFile  = "undeclared file"
	needGroup       = "need"
)

// LogPath reports the location without including a name supplied by the model.
func (p Problem) LogPath() string {
	switch p.Message {
	case unknownProperty, undeclaredFile:
		return "$"
	default:
		return p.Path
	}
}

// Invalid collects the problems for a result repair.
type Invalid struct {
	Problems []Problem
}

func (e *Invalid) Error() string {
	lines := make([]string, 0, len(e.Problems))
	for _, problem := range e.Problems {
		lines = append(lines, problem.Path+": "+problem.Message)
	}
	return strings.Join(lines, "\n")
}

// RepairBrief asks for the whole result with the validation failures corrected.
//
// Deliberate duplication: kindling/internal/control/jobs/repair.go renders the same
// repair request. Share it once kindling and the agent layer use the same result validator.
func (e *Invalid) RepairBrief() string {
	return fmt.Sprintf("Your result was refused for these reasons:\n\n- %s\n\nReturn the whole result again with those problems corrected.",
		strings.ReplaceAll(e.Error(), "\n", "\n- "))
}

type document = map[string]any

// ReleasePlannerRole selects the release plan result contract.
const ReleasePlannerRole = "release-planner"

var roleRules = map[string]func(document, Context) []Problem{
	"requirement-judge":     requirementJudgeProblems,
	"planner":               plannerProblems,
	"implementer":           implementerProblems,
	"debugger":              authorWorkflowProblems,
	"reviewer":              reviewerProblems,
	"risky-change-reviewer": reviewerProblems,
	"spike-reviewer":        reviewerProblems,
	"checker":               checkerProblems,
	"rechecker":             recheckerProblems,
	"journey-runner":        journeyRunnerProblems,
	"journey-judge":         journeyJudgeProblems,
	"triager":               stoppedIssueProblems,
	"diagnoser":             diagnoserProblems,
	DecisionRole:            decisionAnswerProblems,
	ReleasePlannerRole:      releasePlannerProblems,
	"washup":                washupProblems,
	"designer":              designerDraftProblems,
	"designer-closure":      designerDraftProblems,
	"designer-split":        designerSplitProblems,
	"investigator":          investigatorProblems,
	ArchitectureRole:        architectureProblems,
}

// Validate checks the document's shape, conditional fields, and role rules.
func (t *Template) Validate(result []byte, c Context) error {
	_, err := t.validate(result, c)
	return err
}

// ValidateStored checks a result the control plane stored earlier. The result
// may predate properties added to the template since then, so inactive or
// optional properties may be absent. Role rules can still require a value.
func (t *Template) ValidateStored(result []byte) error {
	return t.ValidateStoredUnder(result, Context{})
}

// ValidateStoredUnder checks a stored result under the caller's grant context.
// It always permits missing inactive or optional properties regardless of
// c.AllowMissingInactive. The caller supplies only the grant facts.
func (t *Template) ValidateStoredUnder(result []byte, c Context) error {
	_, err := t.validateStored(result, c)
	return err
}

func (t *Template) validateStored(result []byte, c Context) (field.CommitMessage, error) {
	c.AllowMissingInactive = true
	return t.validate(result, c)
}

func (t *Template) validate(result []byte, c Context) (field.CommitMessage, error) {
	doc, err := decodeDocument(result)
	if err != nil {
		return field.CommitMessage{}, err
	}
	var invalid Invalid
	t.validateObject(t.Result, doc, "", c, &invalid)
	if rules := roleRules[t.Role]; rules != nil {
		invalid.Problems = append(invalid.Problems, rules(doc, c)...)
	}
	if len(invalid.Problems) != 0 {
		return field.CommitMessage{}, &invalid
	}
	// Author results also have to be publishable as squash commit text.
	// Validate the rendering only after the component fields pass their types.
	if doc["status"] == "done" && (t.Role == "implementer" || t.Role == "debugger" || t.Role == "investigator") {
		return pullRequestMessage(t.Role, doc)
	}
	return field.CommitMessage{}, nil
}

func decodeDocument(result []byte) (document, error) {
	if !utf8.Valid(result) {
		return nil, &Invalid{Problems: []Problem{{"$", "expected valid UTF-8"}}}
	}
	decoder := json.NewDecoder(bytes.NewReader(result))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, &Invalid{Problems: []Problem{{"$", err.Error()}}}
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return nil, &Invalid{Problems: []Problem{{"$", "expected exactly one JSON document"}}}
	}
	// Reject duplicates so map and typed decodes agree on the result. Allow
	// lone-surrogate escapes as encoding/json does. Raw UTF-8 was checked above.
	if _, err := jsontext.NewDecoder(bytes.NewReader(result), jsontext.AllowInvalidUTF8(true)).ReadValue(); err != nil {
		return nil, &Invalid{Problems: []Problem{{"$", err.Error()}}}
	}
	doc, ok := value.(document)
	if !ok {
		return nil, &Invalid{Problems: []Problem{{"$", "expected an object"}}}
	}
	return doc, nil
}

// ValidateFiles checks the presence and content of files accompanying a result.
// Call Validate separately to check the result document itself.
func (t *Template) ValidateFiles(result []byte, files map[string][]byte) error {
	doc, err := decodeDocument(result)
	if err != nil {
		return err
	}
	active := make(map[string]bool)
	t.activeFiles(t.Result, doc, active)
	entries := t.Files()
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.File)
	}
	var invalid Invalid
	for _, entry := range entries {
		data, present := files[entry.File]
		switch {
		case !present && active[entry.File] && !entry.Optional:
			invalid.Problems = append(invalid.Problems, Problem{entry.File, "required file is missing"})
		case present && !active[entry.File]:
			invalid.Problems = append(invalid.Problems, Problem{entry.File, "file must be absent when its condition does not hold"})
		case present:
			if _, err := field.NewFile(entry.File, names, string(data), entry.Cap()); err != nil {
				invalid.Problems = append(invalid.Problems, Problem{entry.File, err.Error()})
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		if !slices.Contains(names, name) {
			invalid.Problems = append(invalid.Problems, Problem{name, undeclaredFile})
		}
	}
	if len(invalid.Problems) != 0 {
		return &invalid
	}
	return nil
}

func (t *Template) activeFiles(entries []Entry, doc document, active map[string]bool) {
	for _, entry := range entries {
		switch {
		case entry.Type == fileType:
			if entry.active(doc) {
				active[entry.File] = true
			}
		case entry.Group != "" && entry.active(doc):
			if entry.List > 0 {
				items, _ := doc[entry.Name].([]any)
				for _, item := range items {
					if object, ok := item.(document); ok {
						t.activeFiles(t.groups[entry.Group], object, active)
					}
				}
			} else if object, ok := doc[entry.Name].(document); ok {
				t.activeFiles(t.groups[entry.Group], object, active)
			}
		}
	}
}

func (e Entry) active(doc document) bool {
	for name, allowed := range e.When {
		actual, ok := doc[name].(string)
		if !ok || !slices.Contains(allowed, actual) {
			return false
		}
	}
	return true
}

func (t *Template) validateObject(entries []Entry, doc document, parent string, c Context, invalid *Invalid) {
	properties := make(map[string]bool, len(entries))
	for _, entry := range entries {
		if entry.Type == fileType {
			continue
		}
		properties[entry.Name] = true
		path := propertyPath(parent, entry.Name)
		value, exists := doc[entry.Name]
		active := entry.active(doc)
		if !exists {
			if c.AllowMissingInactive && (!active || entry.Optional) {
				continue
			}
			invalid.Problems = append(invalid.Problems, Problem{path, "required property is missing"})
			continue
		}

		switch {
		case value == nil:
			if active && !entry.Optional {
				invalid.Problems = append(invalid.Problems, Problem{path, "must be non-null"})
			}
		case entry.List > 0:
			t.validateList(entry, value, path, c, invalid)
		default:
			t.validateValue(entry, value, path, c, invalid)
		}
		if value != nil && !active {
			invalid.Problems = append(invalid.Problems, Problem{path, "must be null when its condition does not hold"})
		}
	}
	for _, name := range slices.Sorted(maps.Keys(doc)) {
		if !properties[name] {
			invalid.Problems = append(invalid.Problems, Problem{propertyPath(parent, name), unknownProperty})
		}
	}
}

func propertyPath(parent, name string) string {
	if parent == "" {
		return name
	}
	return parent + "." + name
}

func (t *Template) validateList(e Entry, value any, path string, c Context, invalid *Invalid) {
	items, ok := value.([]any)
	if !ok {
		invalid.Problems = append(invalid.Problems, Problem{path, "expected an array"})
		return
	}
	if len(items) < e.Min || len(items) > e.List {
		message := fmt.Sprintf("expected between %d and %d items, got %d", e.Min, e.List, len(items))
		invalid.Problems = append(invalid.Problems, Problem{path, message})
	}
	if e.Group == spreadAnswerGroup {
		if err := validateSpreadShape(items); err != nil {
			invalid.Problems = append(invalid.Problems, Problem{path, err.Error()})
		}
		return
	}
	for i, item := range items {
		t.validateValue(e, item, fmt.Sprintf("%s[%d]", path, i), c, invalid)
	}
}

func (t *Template) validateValue(e Entry, value any, path string, c Context, invalid *Invalid) {
	var message string
	var fieldErr error
	switch e.kind() {
	case jsonString:
		text, ok := value.(string)
		if !ok {
			message = "expected a string"
			break
		}
		switch e.Type {
		case choiceType:
			_, fieldErr = field.NewChoice(text, e.Values)
		case lineType:
			_, fieldErr = field.NewLine(text, e.Cap())
		case editLineType:
			_, fieldErr = field.NewEditLine(text, e.Cap())
		case proseType:
			_, fieldErr = field.NewProse(text, e.Cap())
		}
	case jsonInteger:
		number, ok := value.(json.Number)
		// The decoder already checked JSON number syntax. Check the spelling
		// without rounding or imposing an upper bound absent from the schema.
		if !ok || number[0] == '-' || number == "0" || strings.ContainsAny(string(number), ".eE") {
			message = "expected an integer of at least 1"
		}
	case jsonObject:
		if doc, ok := value.(document); ok {
			before := len(invalid.Problems)
			entries := t.fields(e)
			t.validateObject(entries, doc, path, c, invalid)
			if len(invalid.Problems) == before {
				if e.Group == needGroup {
					invalid.Problems = append(invalid.Problems, needProblems(entries, doc, path)...)
				}
				switch e.Type {
				case commitType:
					_, fieldErr = field.NewCommitMessage(doc["subject"].(string), doc["body"].(string))
				case locationType:
					var location field.Location
					location, fieldErr = resultLocation(doc["path"].(string), doc["line"].(json.Number))
					if fieldErr == nil && e.Head && c.HeadLine != nil {
						message = locationProblem(location, c.HeadLine)
					}
				}
			}
		} else {
			message = "expected an object"
		}
	}
	if fieldErr != nil {
		message = fieldErr.Error()
	}
	if message != "" {
		invalid.Problems = append(invalid.Problems, Problem{path, message})
	}
}

// Required need text must supply usable evidence as well as valid characters.
func needProblems(entries []Entry, doc document, path string) []Problem {
	var problems []Problem
	for _, entry := range entries {
		if !entry.active(doc) || entry.Optional || entry.List != 0 || (entry.Type != lineType && entry.Type != proseType) {
			continue
		}
		if value, ok := doc[entry.Name].(string); ok && strings.TrimSpace(value) == "" {
			problems = append(problems, Problem{propertyPath(path, entry.Name), "must not be blank"})
		}
	}
	return problems
}

func requirementJudgeProblems(doc document, _ Context) []Problem {
	var problems []Problem
	for _, name := range []string{"reason", "evidence", "original", "replacement", "rejected", "question", "missing", "steps"} {
		if value, ok := doc[name].(string); ok && strings.TrimSpace(value) == "" {
			problems = append(problems, Problem{name, "must not be blank"})
		}
	}
	return problems
}

// resultLocation checks the number and path independently of the tree they cite.
func resultLocation(path string, number json.Number) (field.Location, error) {
	n, err := strconv.Atoi(string(number))
	if err != nil {
		return field.Location{}, fmt.Errorf("line is out of range")
	}
	return uncheckedLocation(path, n)
}

func uncheckedLocation(path string, line int) (field.Location, error) {
	return field.NewLocation(path, line, func(string) (int, bool) { return math.MaxInt, true })
}

func locationProblem(location field.Location, headLine func(string, int) (string, bool)) string {
	if _, found := headLine(location.Path(), 1); !found {
		return "file is missing from the head or is empty"
	}
	if _, found := headLine(location.Path(), location.Line()); !found {
		return fmt.Sprintf("line %d is past the end of the file", location.Line())
	}
	return ""
}

func plannerProblems(doc document, c Context) []Problem {
	problems := journeyProblems(doc, c)
	workflow, present := doc["workflow"]
	problems = append(problems, workflowProblems(workflow, "task", "workflow")...)
	status, _ := doc["status"].(string)
	if status != "stopped" && c.RequestKind != "" && status != c.RequestKind {
		problems = append(problems, Problem{"status", "must match the planning request"})
	}
	switch status {
	case "workflow":
		if workflow == nil {
			problems = append(problems, Problem{"workflow", "must be non-null for status workflow"})
		}
	case "plan":
		problems = append(problems, plannerPathProblems(doc)...)
		if c.Marked && !c.HasWorkflow && present && workflow == nil {
			problems = append(problems, Problem{"workflow", "marked work requires a workflow"})
		}
		if journey, present := doc["journey"]; c.MarkConfigured && !c.Marked && !c.HasWorkflow && workflow != nil && present && journey == nil {
			problems = append(problems, Problem{"journey", "a newly discovered user-facing change requires a journey"})
		}
	}
	risks, _ := doc["risk"].([]any)
	for i, item := range risks {
		risk, _ := item.(document)
		if reason, ok := risk["reason"].(string); ok && strings.TrimSpace(reason) == "" {
			problems = append(problems, Problem{fmt.Sprintf("risk[%d].reason", i), "must give a reason"})
		}
	}
	return problems
}

func plannerPathProblems(doc document) []Problem {
	value, present := doc["paths"]
	if present && value == nil {
		return []Problem{{"paths", "must be non-null for status plan"}}
	}
	// The template checks the property, list and Lines. Stored plans may omit
	// the property, and new files need no lookup in the planning tree.
	paths, _ := value.([]any)
	seen := make(map[string]bool, len(paths))
	var problems []Problem
	for i, item := range paths {
		path, ok := item.(string)
		if !ok {
			continue
		}
		switch message := plannedPathProblem(path); {
		case message != "":
			problems = append(problems, Problem{fmt.Sprintf("paths[%d]", i), message})
		case seen[path]:
			problems = append(problems, Problem{fmt.Sprintf("paths[%d]", i), "must not repeat an earlier path"})
		}
		seen[path] = true
	}
	return problems
}

// plannedPathProblem checks the spelling of a file name already checked as a Line.
func plannedPathProblem(path string) string {
	if !fs.ValidPath(path) || path == "." || strings.TrimSpace(path) == "" || strings.ContainsAny(path, `\*?[]`) {
		return "must be a nonblank, clean repository-relative file path without backslashes or glob characters"
	}
	return ""
}

// implementerProblems checks decisions, the journey and each follow-up's
// workflow by that follow-up's own kind.
func implementerProblems(doc document, c Context) []Problem {
	problems := decisionProblems(doc)
	problems = append(problems, authorWorkflowProblems(doc, c)...)
	problems = append(problems, journeyProblems(doc, c)...)
	followUps, _ := doc["follow_ups"].([]any)
	for i, item := range followUps {
		followUp, ok := item.(document)
		if !ok {
			continue
		}
		kind, _ := followUp["kind"].(string)
		problems = append(problems, workflowProblems(followUp["workflow"], kind, fmt.Sprintf("follow_ups[%d].workflow", i))...)
	}
	return problems
}

func authorWorkflowProblems(doc document, c Context) []Problem {
	problems := workflowProblems(doc["workflow"], "task", "workflow")
	if doc["status"] == "done" && c.Marked && !c.HasWorkflow {
		problems = append(problems, Problem{"workflow", "return status workflow before delivering marked work without a workflow"})
	}
	return problems
}

// decisionProblems checks each group's nonblank choice and distinct sites.
// The template checks their types and list bounds without consulting the tree.
func decisionProblems(doc document) []Problem {
	var problems []Problem
	groups, _ := doc["decisions"].([]any)
	for i, item := range groups {
		group, _ := item.(document)
		path := fmt.Sprintf("decisions[%d]", i)
		if decision, ok := group["decision"].(string); ok && strings.TrimSpace(decision) == "" {
			problems = append(problems, Problem{path + ".decision", "must not be blank"})
		}
		sites, _ := group["sites"].([]any)
		seen := make(map[field.Location]bool, len(sites))
		for j, item := range sites {
			site, _ := item.(document)
			file, pathOK := site["path"].(string)
			line, lineOK := site["line"].(json.Number)
			if !pathOK || !lineOK {
				continue // The template reports malformed sites.
			}
			location, err := resultLocation(file, line)
			if err != nil {
				continue
			}
			if seen[location] {
				problems = append(problems, Problem{fmt.Sprintf("%s.sites[%d]", path, j), "must cite a distinct location"})
			}
			seen[location] = true
		}
	}
	return problems
}

// journeyProblems checks the shared journey's rules beyond its declaration.
func journeyProblems(doc document, _ Context) []Problem {
	value := doc["journey"]
	if value == nil && doc["status"] == "journey" {
		return []Problem{{"journey", "must be non-null for status journey"}}
	}
	journey, ok := value.(document)
	if !ok {
		return nil
	}

	var problems []Problem
	if text, ok := journey["nodes"].(string); ok {
		if _, valid := (JourneySpec{Nodes: text}).NodeCount(); !valid {
			problems = append(problems, Problem{"journey.nodes", "must be ASCII decimal digits with value 1 through 2147483647"})
		}
	}
	for _, name := range []string{"goal", "config", "before"} {
		if text, ok := journey[name].(string); ok && strings.TrimSpace(text) == "" {
			problems = append(problems, Problem{"journey." + name, "must not be blank"})
		}
	}
	for _, name := range []string{"steps", "expect", "try"} {
		items, ok := journey[name].([]any)
		if !ok {
			continue
		}
		path := "journey." + name
		if name == "steps" && journey["mode"] == "full" && len(items) == 0 {
			problems = append(problems, Problem{path, "full mode requires at least one step"})
		}
		for i, item := range items {
			if text, ok := item.(string); ok && strings.TrimSpace(text) == "" {
				problems = append(problems, Problem{fmt.Sprintf("%s[%d]", path, i), "must not be blank"})
			}
		}
	}
	return problems
}

func recheckerProblems(doc document, _ Context) []Problem {
	if reason, ok := doc["reason"].(string); ok && strings.TrimSpace(reason) == "" {
		return []Problem{{"reason", "must give a reason"}}
	}
	return nil
}

// workflowProblems checks the shared workflow beyond the declaration's shape
// and individual Prose bounds. Its presence on a task is a judgment for the
// author and reviewer.
func workflowProblems(value any, kind, path string) []Problem {
	group, ok := value.(document)
	if !ok {
		return nil
	}
	return checkWorkflow(group, kind, path, false)
}

func checkWorkflow(group document, kind, path string, checkProse bool) []Problem {
	if kind != "task" {
		return []Problem{{path, "must be null for a design, spike or epic"}}
	}

	var workflow OperatorWorkflow
	var problems []Problem
	complete := true
	for _, item := range []struct {
		name string
		dest *string
	}{
		{"start", &workflow.Start},
		{"commands", &workflow.Commands},
		{"progress", &workflow.Progress},
		{"errors", &workflow.Errors},
		{"end", &workflow.End},
	} {
		text, ok := group[item.name].(string)
		if !ok {
			complete = false
			continue // The shape check reports missing or malformed values.
		}
		*item.dest = text
		if _, err := field.NewProse(text, field.ProseCap); err != nil {
			complete = false
			if checkProse {
				problems = append(problems, Problem{path + "." + item.name, err.Error()})
			}
		}
		if strings.TrimSpace(text) == "" {
			problems = append(problems, Problem{path + "." + item.name, "must not be blank"})
		}
	}
	if strings.TrimSpace(workflow.Commands) != "" {
		for _, line := range strings.Split(workflow.Commands, "\n") {
			if strings.TrimSpace(line) == "" {
				problems = append(problems, Problem{path + ".commands", "must not contain blank command lines"})
				break
			}
		}
	}
	if strings.Contains(workflow.Commands, "<!--") {
		problems = append(problems, Problem{path + ".commands", "must not contain HTML comment openers"})
	}
	if complete && len(problems) == 0 && len(workflow.Markdown()) > operatorWorkflowLimit {
		problems = append(problems, Problem{path, fmt.Sprintf("rendered workflow must be at most %d UTF-8 bytes", operatorWorkflowLimit)})
	}
	return problems
}

func stoppedIssueProblems(doc document, c Context) []Problem {
	var problems []Problem
	check := func(object document, parent string, names ...string) {
		for _, name := range names {
			if text, ok := object[name].(string); ok && strings.TrimSpace(text) == "" {
				problems = append(problems, Problem{propertyPath(parent, name), "must not be blank"})
			}
		}
	}
	check(doc, "", "reason", "cause", "guidance", "mode_reason", "evidence")
	draft, _ := doc["draft"].(document)
	check(draft, "draft", "title", "body")
	if body, ok := draft["body"].(string); ok && strings.TrimSpace(body) != "" {
		problems = append(problems, draftSectionProblems(body, c.RequiredSection, "draft.body")...)
	}
	kind, _ := doc["action"].(string)
	problems = append(problems, workflowProblems(draft["workflow"], kind, "draft.workflow")...)
	if kind == "split" {
		if doc["pr_disposition"] == "keep" {
			problems = append(problems, Problem{"pr_disposition", "a split closes the source pull request"})
		}
		parts, _ := doc["parts"].([]any)
		keys := make(map[string]bool, len(parts))
		for i, item := range parts {
			part, ok := item.(document)
			if !ok {
				continue
			}
			path := fmt.Sprintf("parts[%d]", i)
			check(part, path, "title", "body", "outcome", "design")
			problems = append(problems, issueDraftProblems(part, c, "task", path, keys)...)
		}
	}
	statement, _ := doc["statement"].(document)
	check(statement, "statement", "missing", "blocks", "why", "steps")
	return problems
}

func diagnoserProblems(doc document, c Context) []Problem {
	problems := stoppedIssueProblems(doc, c)
	attempts, _ := doc["affected_attempts"].([]any)
	seen := make(map[string]bool, len(attempts))
	for i, item := range attempts {
		id, ok := item.(string)
		if !ok {
			continue
		}
		path := fmt.Sprintf("affected_attempts[%d]", i)
		switch {
		case strings.TrimSpace(id) == "":
			problems = append(problems, Problem{path, "must not be blank"})
		case seen[id]:
			problems = append(problems, Problem{path, "must cite distinct attempt IDs"})
		}
		seen[id] = true
	}
	if link, ok := doc["fix_link"].(string); ok {
		u, err := url.ParseRequestURI(link)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" {
			problems = append(problems, Problem{"fix_link", "must be an HTTPS link"})
		}
	}
	// Membership of the attempt IDs and the supplied fix link in the
	// diagnosis brief is checked by the controller before applying the result.
	return problems
}

func reviewerProblems(doc document, c Context) []Problem {
	var problems []Problem
	findings, _ := doc["findings"].([]any)
	for i, item := range findings {
		finding, ok := item.(document)
		if !ok {
			continue
		}
		for _, name := range []string{"title", "done_when"} {
			if text, ok := finding[name].(string); ok && strings.TrimSpace(text) == "" {
				problems = append(problems, Problem{fmt.Sprintf("findings[%d].%s", i, name), "must not be blank"})
			}
		}
		if finding["consequence"] == "cosmetic" && c.HeadLine != nil {
			problems = append(problems, cosmeticEditProblems(finding, i, c.HeadLine)...)
		}
		carries, ok := finding["carries"].(string)
		if !ok {
			continue
		}
		path := fmt.Sprintf("findings[%d].carries", i)
		number, valid := citedNumber(carries)
		switch {
		case !c.LaterRound:
			problems = append(problems, Problem{path, "must be null in a first review"})
		case !valid || number > c.EarlierFindings:
			problems = append(problems, Problem{path, "must name a finding from the earlier review"})
		}
	}
	return problems
}

func cosmeticEditProblems(finding document, i int, headLine func(string, int) (string, bool)) []Problem {
	var problems []Problem
	edits, _ := finding["edit"].([]any)
	for j, item := range edits {
		edit, _ := item.(document)
		at, _ := edit["at"].(document)
		path, pathOK := at["path"].(string)
		number, lineOK := at["line"].(json.Number)
		if !pathOK || !lineOK {
			continue // The shape check reports malformed locations.
		}

		site := fmt.Sprintf("findings[%d].edit[%d]", i, j)
		location, err := resultLocation(path, number)
		if err != nil {
			continue // The location check reports invalid paths and numbers.
		}
		n := location.Line()
		head, found := headLine(location.Path(), n)
		if !found {
			continue // The location check reports missing lines.
		}
		if quoted, ok := edit["text"].(string); ok && strings.TrimSpace(quoted) != strings.TrimSpace(head) {
			message := fmt.Sprintf("must be the text of line %d of %s on the reviewed head", n, path)
			problems = append(problems, Problem{site + ".text", message})
		}
	}
	return problems
}

func checkerProblems(doc document, c Context) []Problem {
	var problems []Problem
	seen := make([]bool, len(c.Elsewhere))
	checks, _ := doc["checks"].([]any)
	for i, item := range checks {
		check, ok := item.(document)
		if !ok {
			continue
		}
		path := fmt.Sprintf("checks[%d]", i)
		if reason, ok := check["reason"].(string); ok && strings.TrimSpace(reason) == "" {
			problems = append(problems, Problem{path + ".reason", "must not be blank"})
		}
		finding, _ := check["finding"].(string)
		number, ok := citedNumber(finding)
		if !ok || number > len(seen) {
			problems = append(problems, Problem{path + ".finding", "must name a finding in this review"})
			continue
		}
		if seen[number-1] {
			problems = append(problems, Problem{path + ".finding", "finding already has a check"})
		}
		seen[number-1] = true

		confirmed, _ := check["confirmed"].([]any)
		for j, value := range confirmed {
			site, ok := value.(document)
			if !ok {
				continue
			}
			sitePath, pathOK := site["path"].(string)
			line, lineOK := site["line"].(json.Number)
			if !pathOK || !lineOK {
				continue // The shape check reports malformed locations.
			}
			location, err := resultLocation(sitePath, line)
			if err != nil {
				continue // The location check reports invalid paths and numbers.
			}
			if !slices.Contains(c.Elsewhere[number-1], location) {
				problems = append(problems, Problem{fmt.Sprintf("%s.confirmed[%d]", path, j), "must match a path and line listed for this finding"})
			}
		}

		if duplicate, ok := check["duplicate"].(string); ok {
			citation := ParseDuplicate(duplicate)
			allowed := citation.Finding != 0 && citation.Finding < number ||
				citation.Key != "" && slices.Contains(c.FollowUpKeys, citation.Key) ||
				citation.Issue != 0 && number <= len(c.OpenIssues) && slices.Contains(c.OpenIssues[number-1], citation.Issue)
			if !allowed {
				problems = append(problems, Problem{path + ".duplicate", "must name an earlier finding, an author follow-up in force, or an open issue listed for this finding"})
			}
		}
	}
	for i, checked := range seen {
		if !checked {
			problems = append(problems, Problem{"checks", fmt.Sprintf("missing check for finding %d", i+1)})
		}
	}
	return problems
}

// DuplicateCitation names at most one kind of work a finding duplicates.
type DuplicateCitation struct {
	Finding int
	Issue   int
	Key     string
}

// ParseDuplicate reads the checker result's citation. Decimal strings are
// reserved for finding numbers, even when they would also be valid draft keys.
func ParseDuplicate(text string) DuplicateCitation {
	if number, ok := citedNumber(text); ok {
		return DuplicateCitation{Finding: number}
	}
	if issue, ok := strings.CutPrefix(text, "#"); ok {
		number, _ := citedNumber(issue)
		return DuplicateCitation{Issue: number}
	}
	if strings.TrimLeft(text, "0123456789") != "" && issues.ValidDraftKey(text) {
		return DuplicateCitation{Key: text}
	}
	return DuplicateCitation{}
}

// citedNumber reads a number a result cites: positive, in decimal digits only.
func citedNumber(text string) (int, bool) {
	number, err := strconv.Atoi(text)
	if err != nil || number <= 0 || strings.TrimLeft(text, "0123456789") != "" {
		return 0, false
	}
	return number, true
}

// journeyRunnerProblems holds the rules of docs/design/journeys.md#positions
// and #failure-and-surprises: an outcome that passes or fails rests on at
// least one call of a user position and cites no call of another kind, and
// the judge, which answers surprises, receives a blocking one for every
// outcome that failed or was not reached.
func journeyRunnerProblems(doc document, c Context) []Problem {
	var problems []Problem
	needState := false
	outcomes, _ := doc["outcomes"].([]any)
	// status holds each outcome's status by its one-based position.
	status := make([]string, len(outcomes)+1)
	for i, item := range outcomes {
		outcome, ok := item.(document)
		if !ok {
			continue
		}
		status[i+1], _ = outcome["status"].(string)
		decided := status[i+1] == "pass" || status[i+1] == "fail"
		if status[i+1] != "pass" {
			needState = true
		}
		calls, _ := outcome["calls"].([]any)
		sawUser := false
		for j, call := range calls {
			path := fmt.Sprintf("outcomes[%d].calls[%d]", i, j)
			text, ok := call.(string)
			if !ok {
				continue
			}
			kind, ok := c.callKind(text)
			if !ok {
				problems = append(problems, Problem{path, "must be the number of a call in the record"})
				continue
			}
			sawUser = sawUser || kind == "user"
			if decided && kind != "user" {
				problems = append(problems, Problem{path, "a pass or a fail may cite only calls of a user position"})
			}
		}
		if decided && !sawUser {
			problems = append(problems, Problem{fmt.Sprintf("outcomes[%d].calls", i), "a pass or a fail must cite a call of a user position"})
		}
	}

	explained := make([]bool, len(outcomes)+1)
	surprises, _ := doc["surprises"].([]any)
	if len(surprises) > 0 {
		needState = true
	}
	for i, item := range surprises {
		surprise, ok := item.(document)
		if !ok {
			continue
		}
		blocking := surprise["severity"] == "blocking"
		allUnreached := true
		explains, _ := surprise["explains"].([]any)
		if blocking && len(explains) == 0 {
			problems = append(problems, Problem{fmt.Sprintf("surprises[%d].explains", i), "a blocking surprise must explain at least one failed or unreached outcome"})
		}
		for j, entry := range explains {
			path := fmt.Sprintf("surprises[%d].explains[%d]", i, j)
			text, ok := entry.(string)
			if !ok {
				continue
			}
			number, ok := citedNumber(text)
			switch {
			case !ok || number >= len(status):
				problems = append(problems, Problem{path, "must be the position of an outcome, counting from 1"})
			case !blocking:
				problems = append(problems, Problem{path, "only a blocking surprise explains an outcome"})
			case status[number] == "pass":
				problems = append(problems, Problem{path, "must name a failed or unreached outcome"})
			default:
				explained[number] = true
				allUnreached = allUnreached && status[number] == "unreached"
			}
		}
		text, ok := surprise["call"].(string)
		if ok {
			if _, ok := c.callKind(text); !ok {
				problems = append(problems, Problem{fmt.Sprintf("surprises[%d].call", i), "must be the number of a call in the record"})
			}
		} else if surprise["call"] == nil {
			// No call means no tool of a user position could attempt the
			// step: a gap that explains an unreached outcome and that no
			// repeat could have reproduced.
			if !blocking || surprise["repeated"] != "no" || len(explains) == 0 || !allUnreached {
				problems = append(problems, Problem{fmt.Sprintf("surprises[%d].call", i), "may be null only for a blocking surprise that explains unreached outcomes and was not repeated"})
			}
		}
	}
	for number := 1; number < len(status); number++ {
		if (status[number] == "fail" || status[number] == "unreached") && !explained[number] {
			problems = append(problems, Problem{fmt.Sprintf("outcomes[%d]", number-1), "a fail or an unreached outcome must be explained by a blocking surprise"})
		}
	}
	if needState && doc["failed_state"] == nil {
		problems = append(problems, Problem{"failed_state", "a failed journey must report what was read of its state"})
	}
	return problems
}

// callKind returns the position kind of the call that text cites.
func (c Context) callKind(text string) (string, bool) {
	number, ok := citedNumber(text)
	if !ok {
		return "", false
	}
	kind, ok := c.CallKinds[number]
	return kind, ok
}

func journeyJudgeProblems(doc document, c Context) []Problem {
	if c.Refusal {
		return nil
	}
	var problems []Problem
	judgements, _ := doc["judgements"].([]any)
	for i, item := range judgements {
		judgement, ok := item.(document)
		if !ok {
			continue
		}
		if judgement["answer"] == "spent" {
			problems = append(problems, Problem{fmt.Sprintf("judgements[%d].answer", i), "spent is valid only when the judged run is a refusal"})
		}
	}
	return problems
}

func releasePlannerProblems(doc document, c Context) []Problem {
	if doc["status"] != "plan" {
		return nil
	}
	var problems []Problem
	issues, _ := doc["issues"].([]any)
	if len(issues) > c.ReleaseCapacity {
		problems = append(problems, Problem{"issues", fmt.Sprintf("expected at most %d planned issues, got %d", c.ReleaseCapacity, len(issues))})
	}
	planned := make(map[int]bool, len(issues))
	for i, item := range issues {
		issue, _ := item.(document)
		number, ok := issue["number"].(json.Number)
		if !ok {
			continue
		}
		id, valid := citedNumber(string(number))
		switch {
		case !valid || !slices.Contains(c.ReleaseCandidates, id):
			problems = append(problems, Problem{fmt.Sprintf("issues[%d].number", i), "must name a release candidate shown in the brief"})
		case planned[id]:
			problems = append(problems, Problem{fmt.Sprintf("issues[%d].number", i), "must not repeat a planned issue"})
		}
		if valid {
			planned[id] = true
		}
	}
	drafts, _ := doc["drafts"].([]any)
	keys := make(map[string]bool, len(drafts))
	for i, item := range drafts {
		draft, ok := item.(document)
		if !ok {
			continue
		}
		path := fmt.Sprintf("drafts[%d]", i)
		kind, _ := draft["kind"].(string)
		problems = append(problems, issueDraftProblems(draft, c, kind, path, keys)...)
		blocks, _ := draft["blocks"].([]any)
		for j, value := range blocks {
			number, ok := value.(json.Number)
			if !ok {
				continue
			}
			id, valid := citedNumber(string(number))
			if !valid || !planned[id] {
				problems = append(problems, Problem{fmt.Sprintf("%s.blocks[%d]", path, j), "must name an issue in this release plan"})
			}
		}
	}
	return problems
}

func washupProblems(doc document, c Context) []Problem {
	drafts, _ := doc["drafts"].([]any)
	problems := draftCapProblems(drafts, c)
	// Deliberate duplication: TopRank in issues/priority.go also treats the
	// first configured priority as the highest. Share the lookup when Washup and
	// issue filing use the same priority representation.
	allowed := c.Priorities
	if len(allowed) > 0 {
		allowed = allowed[1:]
	}
	for i, item := range drafts {
		draft, ok := item.(document)
		if !ok {
			continue
		}
		path := fmt.Sprintf("drafts[%d]", i)
		kind, _ := draft["kind"].(string)
		problems = append(problems, workflowProblems(draft["workflow"], kind, path+".workflow")...)
		evidence, _ := draft["evidence"].([]any)
		seen := make(map[int]bool, len(evidence))
		for j, value := range evidence {
			number, ok := value.(json.Number)
			if !ok {
				continue
			}
			id, valid := citedNumber(string(number))
			if valid {
				seen[id] = true
			}
			if !valid || !slices.Contains(c.Record, id) {
				problems = append(problems, Problem{fmt.Sprintf("%s.evidence[%d]", path, j), "must name an issue or pull request in the record"})
			}
		}
		// The template already reports a list with fewer than two entries.
		if len(evidence) >= 2 && len(seen) < 2 {
			problems = append(problems, Problem{path + ".evidence", "must cite at least two distinct issues or pull requests"})
		}
		priority, present := draft["priority"]
		switch value := priority.(type) {
		case nil:
			if present && len(allowed) > 0 {
				problems = append(problems, Problem{path + ".priority", "must choose a configured priority below the top"})
			}
		case string:
			if !slices.Contains(allowed, value) {
				problems = append(problems, Problem{path + ".priority", "must be a configured priority below the top, or null if there is none"})
			}
		}
	}
	return problems
}

// designerSplitProblems checks the grouping without tracker facts. The
// filing controller validates against its current snapshot before any write.
func designerSplitProblems(doc document, c Context) []Problem {
	if doc["status"] != "done" {
		return nil
	}
	raw, _ := json.Marshal(doc["groups"])
	var groups []issues.SplitGroup
	if err := json.Unmarshal(raw, &groups); err != nil {
		return []Problem{{"groups", "invalid group or member number"}}
	}
	if err := issues.ValidateSplitGroups(groups, c.DraftCap); err != nil {
		return []Problem{{"groups", err.Error()}}
	}
	return nil
}

func designerDraftProblems(doc document, c Context) []Problem {
	drafts, _ := doc["drafts"].([]any)
	problems := draftCapProblems(drafts, c)
	keys := make(map[string]bool, len(drafts))
	for i, item := range drafts {
		draft, ok := item.(document)
		if !ok {
			continue
		}
		path := fmt.Sprintf("drafts[%d]", i)
		kind, _ := draft["kind"].(string)
		problems = append(problems, issueDraftProblems(draft, c, kind, path, keys)...)
	}
	return problems
}

func draftCapProblems(drafts []any, c Context) []Problem {
	// Deliberate duplication: CheckResultDrafts in kindling/internal/control/filing/result.go
	// also enforces a configured draft cap. Share the check when both paths use
	// the same rules for counting drafts already in force against the cap.
	if c.DraftCap > 0 && len(drafts) > c.DraftCap {
		return []Problem{{"drafts", fmt.Sprintf("expected at most %d drafts, got %d", c.DraftCap, len(drafts))}}
	}
	return nil
}

func issueDraftProblems(draft document, c Context, kind, path string, keys map[string]bool) []Problem {
	problems := workflowProblems(draft["workflow"], kind, path+".workflow")
	if key, ok := draft["key"].(string); ok {
		switch {
		case !issues.ValidDraftKey(key):
			problems = append(problems, Problem{path + ".key", "must use a key of lower-case words joined by hyphens"})
		case keys[key]:
			problems = append(problems, Problem{path + ".key", "must use a unique key"})
		}
		keys[key] = true
	}
	if body, ok := draft["body"].(string); ok {
		problems = append(problems, draftSectionProblems(body, c.RequiredSection, path+".body")...)
	}
	return problems
}

func investigatorProblems(doc document, c Context) []Problem {
	var problems []Problem
	followups, _ := doc["followups"].([]any)
	keys := make(map[string]bool, len(followups))
	for i, item := range followups {
		followup, ok := item.(document)
		if !ok {
			continue
		}
		path := fmt.Sprintf("followups[%d]", i)
		kind, _ := followup["kind"].(string)
		problems = append(problems, issueDraftProblems(followup, c, kind, path, keys)...)
		after, _ := followup["after"].([]any)
		for j, value := range after {
			text, ok := value.(string)
			if !ok {
				continue
			}
			position, valid := citedNumber(text)
			if !valid || position > i {
				problems = append(problems, Problem{fmt.Sprintf("%s.after[%d]", path, j), "must name the one-based position of an earlier follow-up"})
			}
		}
		blocks, _ := followup["blocks"].([]any)
		for j, value := range blocks {
			number, ok := value.(json.Number)
			if !ok {
				continue
			}
			id, valid := citedNumber(string(number))
			if !valid || !slices.Contains(c.SpikeDependants, id) {
				problems = append(problems, Problem{fmt.Sprintf("%s.blocks[%d]", path, j), "must name an open dependant shown in the brief"})
			}
		}
		if followup["kind"] == "spike" && c.SpikeFiledByLoop {
			problems = append(problems, Problem{path + ".kind", "a spike filed by the control loop may not raise another spike"})
		}
	}
	return problems
}

func draftSectionProblems(body, requiredSection, path string) []Problem {
	if requiredSection != "" && !issues.HasSection(body, requiredSection) {
		return []Problem{{path, fmt.Sprintf("must contain the required %q section", requiredSection)}}
	}
	return nil
}
