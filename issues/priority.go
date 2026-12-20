package issues

import "fmt"

// Priority names the single-select field that holds issue priority and its
// options in descending urgency. Pull request labels are for display.
type Priority struct {
	Field             string   `toml:"field"`
	Options           []string `toml:"options"`
	FoundWork         string   `toml:"found_work"`
	PullRequestLabels []string `toml:"pull_request_labels"`
}

// Rank returns zero for no or unlisted priority. Higher ranks are more urgent.
func (p Priority) Rank(option string) int {
	if i := labelIndex(p.Options, option); i >= 0 {
		return p.TopRank() - i
	}
	return 0
}

// TopRank returns the rank of the first configured option.
//
// Deliberate duplication: washupProblems in roles/validate.go also treats the
// first configured priority as the highest. Share the lookup when Washup and
// issue filing use the same priority representation.
func (p Priority) TopRank() int {
	return len(p.Options)
}

// Option returns the option at a one-based position, or empty outside the range.
func (p Priority) Option(position int) string {
	if position < 1 || position > len(p.Options) {
		return ""
	}
	return p.Options[position-1]
}

// FoundWorkOption returns the default option for found work, or empty when
// there is no option below the top priority.
func (p Priority) FoundWorkOption() string {
	if p.FoundWork != "" {
		return p.Option(labelIndex(p.Options, p.FoundWork) + 1)
	}
	if len(p.Options) > 1 {
		return p.Option(len(p.Options))
	}
	return ""
}

// CheckFields checks the last observed repository field list. Extra options
// are reported separately because they do not prevent reading priority.
func (p Priority) CheckFields(fields []SingleSelectField, read bool) (unlisted []string, fault error) {
	if !read {
		return nil, fmt.Errorf("priority field %q: repository issue fields have not been read", p.Field)
	}
	for _, field := range fields {
		if field.Name != p.Field {
			continue
		}
		for _, option := range field.Options {
			if p.Rank(option) == 0 {
				unlisted = append(unlisted, option)
			}
		}
		for _, option := range p.Options {
			if labelIndex(field.Options, option) < 0 {
				return unlisted, fmt.Errorf("priority field %q is missing configured option %q", p.Field, option)
			}
		}
		return unlisted, nil
	}
	return nil, fmt.Errorf("priority field %q is missing from repository single-select fields", p.Field)
}
