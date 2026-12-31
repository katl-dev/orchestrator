package roles

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/internal/pathname"
)

// Template holds a role's declaration and the two parts of its instructions.
type Template struct {
	Role              string
	Access            agent.Access
	Web               bool
	DifferFromAuthor  bool
	developmentWorlds bool
	Paths             []string
	Credentials       []string
	Limits            Limits
	Result            []Entry
	groups            map[string][]Entry
	Body              string
	CommonBody        string
}

// Limits holds starting limits for a role. Zero means no limit, except for
// RequestRuntime, where zero allows no request time.
type Limits struct {
	TurnRuntime     time.Duration
	RequestRuntime  time.Duration
	HandoverRuntime time.Duration
	TurnSpend       float64
	AttemptSpend    float64
	Compactions     int
	Rounds          int
}

// Entry declares one field or a group of fields.
type Entry struct {
	Name     string
	Type     string
	Group    string
	Values   []string
	File     string `toml:"-"`
	Max      int    `toml:"-"`
	List     int    `toml:"-"`
	Min      int    `toml:"-"`
	Optional bool
	Head     bool
	When     map[string][]string
	Doc      string
}

const (
	choiceType   = "Choice"
	issueType    = "Issue reference"
	locationType = "Location"
	lineType     = "Line"
	editLineType = "Edit line"
	proseType    = "Prose"
	fileType     = "File"
	commitType   = "Commit message"
)

// These caps are the starting values of docs/design/delivery.md#what-a-result-may-cause.
// For Commit message, cap is the body cap.
var fieldTypes = map[string]struct{ cap, subjectCap int }{
	choiceType:   {},
	issueType:    {},
	locationType: {},
	lineType:     {cap: field.LineCap},
	editLineType: {cap: field.ProseCap},
	proseType:    {cap: field.ProseCap},
	fileType:     {cap: field.FileCap},
	commitType:   {cap: field.BodyCap, subjectCap: field.SubjectCap},
}

// Cap returns the field's length cap, or zero for an uncapped field.
func (e Entry) Cap() int {
	cap := fieldTypes[e.Type].cap
	if e.Max > 0 {
		return min(cap, e.Max)
	}
	return cap
}

// The pointers distinguish an absent key from an explicitly supplied zero value.
type entryDeclaration struct {
	Entry
	File *string
	Max  *int
	List *int
	Min  *int
}

// LimitOverrides is a template's [limits] table or a configuration's per-role override of it.
type LimitOverrides struct {
	TurnRuntime     *string  `toml:"turn_runtime"`
	RequestRuntime  *string  `toml:"request_runtime"`
	HandoverRuntime *string  `toml:"handover_runtime"`
	TurnSpend       *float64 `toml:"turn_spend"`
	AttemptSpend    *float64 `toml:"attempt_spend"`
	Compactions     *int
	Rounds          *int
}

// Parse derives a role's contract from its Markdown template and common.md.
func Parse(role string, common, body []byte) (*Template, error) {
	var shared struct {
		Group map[string][]entryDeclaration
	}
	commonBody, err := decodeFrontMatter(common, &shared)
	if err != nil {
		return nil, fmt.Errorf("common.md: %w", err)
	}

	var declared struct {
		Role              string
		Access            string
		Web               bool
		DifferFromAuthor  bool `toml:"differ_from_author"`
		DevelopmentWorlds bool `toml:"development_worlds"`
		Paths             []string
		Credentials       []string
		Limits            LimitOverrides
		Result            []entryDeclaration
		Group             map[string][]entryDeclaration
	}
	roleBody, err := decodeFrontMatter(body, &declared)
	if err != nil {
		return nil, fmt.Errorf("%s.md: %w", role, err)
	}
	if role == "" || role == "common" || declared.Role != role {
		return nil, fmt.Errorf("%s.md: role %q must match the file name", role, declared.Role)
	}

	t := &Template{
		Role:             role,
		Web:              declared.Web,
		DifferFromAuthor: declared.DifferFromAuthor,
		Paths:            declared.Paths,
		Credentials:      declared.Credentials,
		Body:             roleBody,
		CommonBody:       commonBody,
	}
	switch declared.Access {
	case "read":
		t.Access = agent.ReadOnly
		if declared.Paths != nil {
			return nil, fmt.Errorf("%s.md: a read role cannot declare paths", role)
		}
	case "write":
		t.Access = agent.Write
	default:
		return nil, fmt.Errorf("%s.md: unknown access %q", role, declared.Access)
	}
	// Deliberate duplication: kindling/internal/config/roles.go also forbids web
	// tools for judging roles in its runtime configuration. This check guards
	// template declarations. Revisit deriving Kindling's check from template
	// metadata if its role list misses another judging role.
	if t.Web && t.DifferFromAuthor {
		return nil, fmt.Errorf("%s.md: differ_from_author requires web to be false", role)
	}

	t.Limits, err = Limits{}.Override(declared.Limits)
	if err != nil {
		return nil, fmt.Errorf("%s.md: %w", role, err)
	}

	if declared.DevelopmentWorlds && !t.AllowsRequests() {
		return nil, fmt.Errorf("%s.md: development_worlds requires write access and request_runtime", role)
	}
	t.developmentWorlds = declared.DevelopmentWorlds

	for name, group := range shared.Group {
		if _, exists := declared.Group[name]; exists {
			return nil, fmt.Errorf("%s.md: group %q is also declared in common.md", role, name)
		}
		if declared.Group == nil {
			declared.Group = make(map[string][]entryDeclaration)
		}
		declared.Group[name] = group
	}

	files := make(map[string]bool)
	t.groups = make(map[string][]Entry, len(declared.Group))
	visiting := make(map[string]bool)
	var resolveGroup func(string) error
	resolveGroup = func(name string) error {
		if name == spreadAnswerGroup {
			if _, declaredHere := declared.Group[name]; declaredHere {
				return fmt.Errorf("group %q is shared with Kindling's architecture review", name)
			}
			return nil
		}
		if _, resolved := t.groups[name]; resolved {
			return nil
		}
		if visiting[name] {
			return fmt.Errorf("group cycle through %q", name)
		}
		declarations, exists := declared.Group[name]
		if !exists {
			return fmt.Errorf("unknown group %q", name)
		}
		visiting[name] = true
		group, err := parseEntries(declarations, resolveGroup, files)
		if err != nil {
			return fmt.Errorf("group %q: %w", name, err)
		}
		delete(visiting, name)
		t.groups[name] = group
		return nil
	}
	for _, name := range slices.Sorted(maps.Keys(declared.Group)) {
		if err := resolveGroup(name); err != nil {
			return nil, fmt.Errorf("%s.md: %w", role, err)
		}
	}
	t.Result, err = parseEntries(declared.Result, resolveGroup, files)
	if err != nil {
		return nil, fmt.Errorf("%s.md: result: %w", role, err)
	}
	return t, nil
}

func decodeFrontMatter(data []byte, dst any) (string, error) {
	text := string(data)
	open, rest, found := strings.Cut(text, "\n")
	if !found || strings.TrimSuffix(open, "\r") != "+++" {
		return "", fmt.Errorf("missing opening +++ line")
	}
	front := rest
	for rest != "" {
		line, next, found := strings.Cut(rest, "\n")
		if strings.TrimSuffix(line, "\r") == "+++" {
			metadata, err := toml.Decode(front[:len(front)-len(rest)], dst)
			if err != nil {
				return "", err
			}
			if unknown := metadata.Undecoded(); len(unknown) != 0 {
				return "", fmt.Errorf("unknown key %s", unknown[0])
			}
			return next, nil
		}
		if !found {
			break
		}
		rest = next
	}
	return "", fmt.Errorf("missing closing +++ line")
}

// Override returns the limits with each supplied value validated and replaced.
func (l Limits) Override(o LimitOverrides) (Limits, error) {
	// Deliberate duplication: agent/standalone/config.go (Load) checks the same
	// spend and runtime constraints on typed options. Override accepts TOML inputs.
	// Share validation if another caller needs typed limit overrides.
	for _, runtime := range []struct {
		name string
		text *string
		set  *time.Duration
	}{
		{"turn_runtime", o.TurnRuntime, &l.TurnRuntime},
		{"handover_runtime", o.HandoverRuntime, &l.HandoverRuntime},
		{"request_runtime", o.RequestRuntime, &l.RequestRuntime},
	} {
		if runtime.text == nil {
			continue
		}
		duration, err := time.ParseDuration(*runtime.text)
		if err != nil || duration < 0 {
			return Limits{}, fmt.Errorf("invalid %s %q", runtime.name, *runtime.text)
		}
		*runtime.set = duration
	}
	for _, spend := range []struct{ value, set *float64 }{
		{o.TurnSpend, &l.TurnSpend},
		{o.AttemptSpend, &l.AttemptSpend},
	} {
		if spend.value == nil {
			continue
		}
		value := *spend.value
		if value < 0 || math.IsNaN(value) || math.IsInf(value, 0) {
			return Limits{}, fmt.Errorf("spend limits must be finite and nonnegative")
		}
		*spend.set = value
	}
	for _, count := range []struct{ value, set *int }{
		{o.Compactions, &l.Compactions},
		{o.Rounds, &l.Rounds},
	} {
		if count.value == nil {
			continue
		}
		if *count.value < 0 {
			return Limits{}, fmt.Errorf("compactions and rounds must be nonnegative")
		}
		*count.set = *count.value
	}
	return l, nil
}

func parseEntries(declarations []entryDeclaration, resolveGroup func(string) error, files map[string]bool) ([]Entry, error) {
	entries := make([]Entry, 0, len(declarations))
	siblings := make(map[string]Entry, len(declarations))
	for _, declaration := range declarations {
		entry, err := declaration.parse(resolveGroup, files)
		if err != nil {
			return nil, fmt.Errorf("%q: %w", declaration.Name, err)
		}
		if _, exists := siblings[entry.Name]; exists {
			return nil, fmt.Errorf("duplicate entry %q", entry.Name)
		}
		entries = append(entries, entry)
		siblings[entry.Name] = entry
	}
	for _, entry := range entries {
		for _, name := range slices.Sorted(maps.Keys(entry.When)) {
			choice := siblings[name]
			if name == entry.Name || choice.Type != choiceType || choice.List > 0 {
				return nil, fmt.Errorf("%q: when must name a sibling Choice, got %q", entry.Name, name)
			}
			for _, value := range entry.When[name] {
				if !slices.Contains(choice.Values, value) {
					return nil, fmt.Errorf("%q: when value %q is not in Choice %q", entry.Name, value, name)
				}
			}
		}
	}
	return entries, nil
}

func (d entryDeclaration) parse(resolveGroup func(string) error, files map[string]bool) (Entry, error) {
	e := d.Entry
	switch {
	case e.Name == "":
		return Entry{}, fmt.Errorf("entry name is required")
	case e.Type != "" && e.Group != "":
		return Entry{}, fmt.Errorf("entry cannot declare both type and group")
	case e.Group != "":
		if err := resolveGroup(e.Group); err != nil {
			return Entry{}, err
		}
	default:
		if _, exists := fieldTypes[e.Type]; !exists {
			return Entry{}, fmt.Errorf("unknown type %q", e.Type)
		}
	}

	if e.Type == choiceType && len(e.Values) == 0 {
		return Entry{}, fmt.Errorf("values are required for Choice")
	}
	if e.Type != choiceType && e.Values != nil {
		return Entry{}, fmt.Errorf("only Choice accepts values")
	}
	if e.Type != locationType && e.Head {
		return Entry{}, fmt.Errorf("only Location accepts head")
	}
	if e.Type == fileType {
		if d.File == nil {
			return Entry{}, fmt.Errorf("a name in the output folder is required for File")
		}
		if err := pathname.ValidateFile(*d.File); err != nil {
			return Entry{}, fmt.Errorf("invalid file name %q: %w", *d.File, err)
		}
		e.File = *d.File
		if files[e.File] {
			return Entry{}, fmt.Errorf("duplicate file %q", e.File)
		}
		files[e.File] = true
		if d.List != nil {
			return Entry{}, fmt.Errorf("list is not allowed on File")
		}
	} else if d.File != nil {
		return Entry{}, fmt.Errorf("only File accepts file")
	}

	if d.Max != nil {
		switch e.Type {
		case lineType, editLineType, proseType, fileType:
			if *d.Max <= 0 || *d.Max > e.Cap() {
				return Entry{}, fmt.Errorf("max must be between 1 and %d", e.Cap())
			}
			e.Max = *d.Max
		default:
			return Entry{}, fmt.Errorf("max is only allowed on Line, Edit line, Prose and File")
		}
	}
	if e.Group == spreadAnswerGroup && d.List == nil {
		return Entry{}, fmt.Errorf("%s requires a list", spreadAnswerGroup)
	}
	if d.List != nil {
		if *d.List <= 0 {
			return Entry{}, fmt.Errorf("list must be positive")
		}
		e.List = *d.List
	}
	if d.Min != nil {
		if d.List == nil || *d.Min < 0 || *d.Min > e.List {
			return Entry{}, fmt.Errorf("min requires a list and must be between 0 and list")
		}
		e.Min = *d.Min
	}
	return e, nil
}
