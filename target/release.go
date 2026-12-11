package target

import (
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

// Release is the [release] table: the target's data for the release cycle
// (docs/design/target-repository.md, Release).
type Release struct {
	Scheme         string   `toml:"scheme"`
	Branch         Template `toml:"branch"`
	Environment    string   `toml:"environment"`
	NotesAsset     string   `toml:"notes_asset"`
	ChecksumsAsset string   `toml:"checksums_asset"`

	// The release.* limits of releases.md, Bounds. An absent limit has its
	// starting value.
	Cadence        duration `toml:"cadence"`
	Size           int      `toml:"size"`
	Soak           duration `toml:"soak"`
	ApprovalWindow duration `toml:"approval_window"`
	Replans        int      `toml:"replans"`
	// AdmitPriority is a 1-based rank into the target's priority order.
	AdmitPriority   int `toml:"admit_priority"`
	FoundAdmitted   int `toml:"found_admitted"`
	FoundFiled      int `toml:"found_filed"`
	PostCutAdmitted int `toml:"post_cut_admitted"`

	Cut        ReleaseCut        `toml:"cut"`
	Publish    ReleasePublish    `toml:"publish"`
	Credential []ReleaseWorkflow `toml:"credential"`
	AfterFinal []AfterFinal      `toml:"after_final"`
	Admission  []Admission       `toml:"admission"`
}

// ReleaseCut names the workflow dispatched on Ref with the cut's inputs.
type ReleaseCut struct {
	Workflow string              `toml:"workflow"`
	Ref      string              `toml:"ref"`
	Inputs   map[string]Template `toml:"inputs"`
}

// ReleasePublish names the workflow that publishes, the input that carries a
// retry reason and the job whose failure means the run refused.
type ReleasePublish struct {
	Workflow   string `toml:"workflow"`
	RetryInput string `toml:"retry_input"`
	DecideJob  string `toml:"decide_job"`
}

// ReleaseWorkflow is a workflow that only checks the publishing credential.
type ReleaseWorkflow struct {
	Workflow string `toml:"workflow"`
}

// AfterFinal is one change made after a final: Write with Content, or Move
// with To. Presence of a field decides the form, so an empty Content is a
// valid write of an empty file.
type AfterFinal struct {
	Write   *Template `toml:"write"`
	Content *Template `toml:"content"`
	Move    *Template `toml:"move"`
	To      *Template `toml:"to"`
}

// Admission is a category of the admission Decision.
type Admission struct {
	Name string `toml:"name"`
	Text string `toml:"text"`
}

// defaultRelease holds the starting values of releases.md, Starting values,
// which an absent limit takes.
func defaultRelease() *Release {
	return &Release{
		Cadence:         duration{7 * 24 * time.Hour},
		Size:            20,
		Soak:            duration{24 * time.Hour},
		ApprovalWindow:  duration{24 * time.Hour},
		Replans:         3,
		AdmitPriority:   2,
		FoundAdmitted:   10,
		FoundFiled:      30,
		PostCutAdmitted: 3,
	}
}

// ReleaseCycle reports whether the release cycle is on, which is whether the
// file has a [release] table.
func (cfg Config) ReleaseCycle() bool { return cfg.Release != nil }

// releaseTablePresent reports whether any key lies under [release]. The
// decoder matches keys without regard to case, so presence does too.
func releaseTablePresent(metadata toml.MetaData) bool {
	for _, key := range metadata.Keys() {
		if strings.EqualFold(key[0], "release") {
			return true
		}
	}
	return false
}

// Template is a string whose only placeholders are {version} and {revision}.
// Literal braces cannot be written.
type Template string

func (t *Template) UnmarshalTOML(value any) error {
	raw, ok := value.(string)
	if !ok {
		return fmt.Errorf("template must be a string")
	}
	if err := checkTemplate(raw); err != nil {
		return err
	}
	*t = Template(raw)
	return nil
}

func checkTemplate(raw string) error {
	for rest := raw; ; {
		i := strings.IndexAny(rest, "{}")
		if i < 0 {
			return nil
		}
		if rest[i] == '}' {
			return fmt.Errorf("template %q has an unmatched }", raw)
		}
		end := strings.IndexByte(rest[i:], '}')
		if end < 0 {
			return fmt.Errorf("template %q has an unclosed {", raw)
		}
		name := rest[i+1 : i+end]
		if name != "version" && name != "revision" {
			return fmt.Errorf("template %q has the placeholder {%s}; only {version} and {revision} are allowed", raw, name)
		}
		rest = rest[i+end+1:]
	}
}

// Fill replaces every {version} and {revision}.
func (t Template) Fill(version, revision string) string {
	return strings.NewReplacer("{version}", version, "{revision}", revision).Replace(string(t))
}

func (r *Release) validate() error {
	if r.Scheme != "calendar" {
		return fmt.Errorf(`release.scheme must be "calendar", got %q`, r.Scheme)
	}
	if !strings.Contains(string(r.Branch), "{version}") {
		return fmt.Errorf("release.branch must contain {version}, got %q", string(r.Branch))
	}
	if r.Environment == "" {
		return fmt.Errorf("release.environment is required")
	}
	for _, limit := range []struct {
		key string
		n   int
	}{
		{"size", r.Size},
		{"replans", r.Replans},
		{"admit_priority", r.AdmitPriority},
		{"found_admitted", r.FoundAdmitted},
		{"found_filed", r.FoundFiled},
		{"post_cut_admitted", r.PostCutAdmitted},
	} {
		if limit.n <= 0 {
			return fmt.Errorf("release.%s must be positive", limit.key)
		}
	}
	for _, d := range []struct {
		key string
		d   duration
	}{{"cadence", r.Cadence}, {"soak", r.Soak}, {"approval_window", r.ApprovalWindow}} {
		if d.d.Duration <= 0 {
			return fmt.Errorf("release.%s must be positive", d.key)
		}
	}
	if err := validateWorkflow("release.cut.workflow", r.Cut.Workflow); err != nil {
		return err
	}
	if r.Cut.Ref == "" {
		return fmt.Errorf("release.cut.ref is required")
	}
	if len(r.Cut.Inputs) == 0 {
		return fmt.Errorf("release.cut.inputs is required")
	}
	for _, name := range slices.Sorted(maps.Keys(r.Cut.Inputs)) {
		if name == "" {
			return fmt.Errorf("release.cut.inputs has an empty input name")
		}
	}
	if err := validateWorkflow("release.publish.workflow", r.Publish.Workflow); err != nil {
		return err
	}
	if r.Publish.RetryInput == "" {
		return fmt.Errorf("release.publish.retry_input is required")
	}
	if r.Publish.DecideJob == "" {
		return fmt.Errorf("release.publish.decide_job is required")
	}
	for i, credential := range r.Credential {
		if err := validateWorkflow(fmt.Sprintf("release.credential[%d].workflow", i), credential.Workflow); err != nil {
			return err
		}
	}
	for i, change := range r.AfterFinal {
		if err := change.validate(fmt.Sprintf("release.after_final[%d]", i)); err != nil {
			return err
		}
	}
	names := make(map[string]bool)
	for i, admission := range r.Admission {
		key := fmt.Sprintf("release.admission[%d]", i)
		if admission.Name == "" || admission.Text == "" {
			return fmt.Errorf("%s needs a name and a text", key)
		}
		if names[admission.Name] {
			return fmt.Errorf("%s repeats the name %q", key, admission.Name)
		}
		names[admission.Name] = true
	}
	return nil
}

// validateWorkflow accepts only a direct child of .github/workflows/, the
// only workflows GitHub dispatches.
func validateWorkflow(key, p string) error {
	const dir = ".github/workflows/"
	name, ok := strings.CutPrefix(p, dir)
	if !ok || name == "" || strings.Contains(name, "/") || path.Clean(p) != p {
		return fmt.Errorf("%s must be a file directly in %s, got %q", key, dir, p)
	}
	return nil
}

func (a AfterFinal) validate(key string) error {
	var paths []*Template
	switch {
	case a.Write != nil && a.Content != nil && a.Move == nil && a.To == nil:
		paths = []*Template{a.Write}
	case a.Move != nil && a.To != nil && a.Write == nil && a.Content == nil:
		paths = []*Template{a.Move, a.To}
	default:
		return fmt.Errorf("%s must be either a write with content or a move with to", key)
	}
	for _, p := range paths {
		if err := validateRepoPath(key, string(*p)); err != nil {
			return err
		}
	}
	return nil
}

// validateRepoPath checks the template's raw text: a filled placeholder holds
// no "/", so it cannot make the path leave the repository.
func validateRepoPath(key, p string) error {
	clean := path.Clean(p)
	if p == "" || path.IsAbs(p) || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return fmt.Errorf("%s path %q must stay inside the repository", key, p)
	}
	return nil
}

func (r *Release) clone() *Release {
	if r == nil {
		return nil
	}
	c := *r
	c.Cut.Inputs = maps.Clone(r.Cut.Inputs)
	c.Credential = slices.Clone(r.Credential)
	c.Admission = slices.Clone(r.Admission)
	c.AfterFinal = slices.Clone(r.AfterFinal)
	for i, a := range c.AfterFinal {
		a.Write, a.Content, a.Move, a.To = cloneTemplate(a.Write), cloneTemplate(a.Content), cloneTemplate(a.Move), cloneTemplate(a.To)
		c.AfterFinal[i] = a
	}
	return &c
}

func cloneTemplate(t *Template) *Template {
	if t == nil {
		return nil
	}
	c := *t
	return &c
}

// checkReleaseKeyCases rejects keys of one table under [release] that the
// decoder resolves to the same field, which it does by strings.EqualFold. It
// writes them in map iteration order, so the value that took effect, and
// whether validation passed, would differ between reads of the same file. The
// data is decoded into plain maps, which keep the entries of an array of
// tables apart and the spellings of every key as written. The names of a cut
// input are map keys, so they stay distinct.
func checkReleaseKeyCases(data string) error {
	var root map[string]any
	if _, err := toml.Decode(data, &root); err != nil {
		return err
	}
	var tables []map[string]any
	for key, value := range root {
		if !strings.EqualFold(key, "release") {
			continue
		}
		if table, ok := value.(map[string]any); ok {
			tables = append(tables, table)
		}
	}
	if len(tables) > 1 {
		return fmt.Errorf("release is set more than once")
	}
	if len(tables) == 1 {
		return checkKeyCases("release", tables[0], false)
	}
	return nil
}

func checkKeyCases(prefix string, table map[string]any, cut bool) error {
	for _, key := range slices.Sorted(maps.Keys(table)) {
		for other := range table {
			if other != key && strings.EqualFold(other, key) {
				return fmt.Errorf("%s.%s is set more than once, as %q and %q", prefix, strings.ToLower(key), key, other)
			}
		}
	}
	for _, key := range slices.Sorted(maps.Keys(table)) {
		name := prefix + "." + strings.ToLower(key)
		if cut && strings.EqualFold(key, "inputs") {
			continue
		}
		switch value := table[key].(type) {
		case map[string]any:
			if err := checkKeyCases(name, value, prefix == "release" && strings.EqualFold(key, "cut")); err != nil {
				return err
			}
		case []map[string]any:
			for i, entry := range value {
				if err := checkKeyCases(fmt.Sprintf("%s[%d]", name, i), entry, false); err != nil {
					return err
				}
			}
		case []any:
			for i, element := range value {
				if entry, ok := element.(map[string]any); ok {
					if err := checkKeyCases(fmt.Sprintf("%s[%d]", name, i), entry, false); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}
