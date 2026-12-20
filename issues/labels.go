package issues

import (
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	ToolPrefix         = "kindling"
	ActionNeededSuffix = "/action-needed"
	ActionNeededLabel  = ToolPrefix + ActionNeededSuffix
)

// ReviewCheckName is the check run name reserved for the review verdict.
func ReviewCheckName(prefix string) string {
	return prefix + "/review"
}

// Labels names the target's labels for each meaning (issues.md, Labels).
type Labels struct {
	Task       []string `toml:"task"`
	Design     []string `toml:"design"`
	Spike      []string `toml:"spike"`
	Epic       []string `toml:"epic"`
	Bug        []string `toml:"bug"`
	Priorities []string `toml:"priorities"`
	AreaPrefix string   `toml:"area_prefix"`
	Exclude    []string `toml:"exclude"`
}

// LabelFacts describes an issue according to its type and the target's labels.
type LabelFacts struct {
	Kind     string
	Defect   bool
	Priority int // Zero means no explicit priority. Higher values are more urgent.
	Areas    []string
	Excluded bool
}

const epicType = "Epic"

// Read interprets the issue's type and labels, preserving the order of its areas.
func (l Labels) Read(labels []string, issueType string) LabelFacts {
	facts := LabelFacts{
		Defect:   hasAnyLabel(labels, l.Bug),
		Excluded: hasAnyLabel(labels, l.Exclude),
	}
	switch {
	case strings.EqualFold(issueType, epicType):
		facts.Kind = kindEpic
	case hasAnyLabel(labels, l.Spike):
		facts.Kind = kindSpike
	case hasAnyLabel(labels, l.Design):
		facts.Kind = kindDesign
	default:
		facts.Kind = kindTask
	}
	for i, priority := range l.Priorities {
		if labelIndex(labels, priority) >= 0 {
			facts.Priority = l.TopPriority() - i
			break
		}
	}
	for _, label := range labels {
		if HasLabelPrefix(label, l.AreaPrefix) {
			facts.Areas = append(facts.Areas, label)
		}
	}
	return facts
}

// TopPriority returns the Priority value of the first configured priority.
//
// Deliberate duplication: washupProblems in roles/validate.go also treats the
// first configured priority as the highest. Share the lookup when Washup and
// issue filing use the same priority representation.
func (l Labels) TopPriority() int {
	return len(l.Priorities)
}

// KindLabels returns the kind label to add when filing a draft.
func (l Labels) KindLabels(kind string, defect bool, current []string) (add, remove []string) {
	var labels []string
	switch kind {
	case kindTask:
		labels = l.Task
		if defect {
			labels = l.Bug
		}
	case kindDesign:
		labels = l.Design
	case kindSpike:
		labels = l.Spike
	case kindEpic:
		labels = l.Epic
	}
	if len(labels) > 0 && labelIndex(current, labels[0]) < 0 {
		return []string{labels[0]}, nil
	}
	return nil, nil
}

// SetPriority leaves exactly the priority at position, counting from 1 at the top.
func (l Labels) SetPriority(position int, current []string) (add, remove []string, err error) {
	if position < 1 || position > l.TopPriority() {
		return nil, nil, fmt.Errorf("priority position %d outside configured range 1 to %d", position, l.TopPriority())
	}
	wanted := l.Priorities[position-1]
	if labelIndex(current, wanted) < 0 {
		add = []string{wanted}
	}
	for _, label := range current {
		if !strings.EqualFold(label, wanted) && labelIndex(l.Priorities, label) >= 0 {
			remove = append(remove, label)
		}
	}
	return add, remove, nil
}

// Areas resolves draft area names to existing target labels and reports unknown names.
func (l Labels) Areas(named, targetLabels []string) (labels, dropped []string) {
	var seen []string
	for _, name := range named {
		label := name
		if !HasLabelPrefix(label, l.AreaPrefix) {
			label = l.AreaPrefix + label
		}
		if labelIndex(seen, label) >= 0 {
			continue
		}
		seen = append(seen, label)
		if i := labelIndex(targetLabels, label); i >= 0 {
			labels = append(labels, targetLabels[i])
		} else {
			dropped = append(dropped, name)
		}
	}
	return labels, dropped
}

// EpicPass aligns the configured kind labels with the issue's type.
func (l Labels) EpicPass(issueType string, current []string) (add, remove []string) {
	if len(l.Epic) == 0 {
		return nil, nil
	}
	if !strings.EqualFold(issueType, epicType) {
		for _, label := range current {
			if labelIndex(l.Epic, label) >= 0 {
				remove = append(remove, label)
			}
		}
		return nil, remove
	}
	if !hasAnyLabel(current, l.Epic) {
		add = []string{l.Epic[0]}
	}
	for _, label := range current {
		if labelIndex(l.Task, label) >= 0 || labelIndex(l.Design, label) >= 0 || labelIndex(l.Spike, label) >= 0 {
			remove = append(remove, label)
		}
	}
	return add, remove
}

// SameLabel reports whether two spellings name the same label under Unicode case folding.
func SameLabel(a, b string) bool {
	return strings.EqualFold(a, b)
}

func labelIndex(labels []string, name string) int {
	return slices.IndexFunc(labels, func(label string) bool { return SameLabel(label, name) })
}

func hasAnyLabel(labels, names []string) bool {
	return slices.ContainsFunc(names, func(name string) bool { return labelIndex(labels, name) >= 0 })
}

// HasLabelPrefix reports whether label begins with prefix under Unicode case folding.
// Target validation uses this rule to detect exactly the area labels Labels.Read matches.
func HasLabelPrefix(label, prefix string) bool {
	// EqualFold can match runes of different byte widths, such as k and K.
	end := 0
	for range prefix {
		if end == len(label) {
			return false
		}
		_, width := utf8.DecodeRuneInString(label[end:])
		end += width
	}
	return strings.EqualFold(label[:end], prefix)
}
