// Package roles derives role contracts from the embedded templates.
package roles

import (
	"embed"
	"fmt"
	"io/fs"
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/sandboxlayout"
)

//go:embed *.md
var templates embed.FS

//go:embed sandbox/request.md
var requestInstructions string

//go:embed sandbox/world.md
var worldInstructions string

// Names returns the names of the embedded role templates, in sorted order.
func Names() []string {
	files, _ := fs.Glob(templates, "*.md")
	names := make([]string, 0, len(files))
	for _, file := range files {
		if file != "common.md" {
			names = append(names, strings.TrimSuffix(file, ".md"))
		}
	}
	slices.Sort(names)
	return names
}

// Load reads and validates an embedded role template and its shared declaration.
func Load(role string) (*Template, error) {
	// Mechanical steps use the same author result contract with a different
	// configured profile.
	if role == "mechanical-implementer" {
		role = "implementer"
	}
	common, err := templates.ReadFile("common.md")
	if err != nil {
		return nil, err
	}
	if role == "common" {
		return nil, &fs.PathError{Op: "load role", Path: role, Err: fs.ErrNotExist}
	}
	body, err := templates.ReadFile(role + ".md")
	if err != nil {
		return nil, err
	}
	return Parse(role, common, body)
}

// AllowNull relaxes a template's group entry for a caller whose own
// instructions permit null.
func (t *Template) AllowNull(group, name string) error {
	entries := t.groups[group]
	for i := range entries {
		if entries[i].Name == name {
			entries[i].Optional = true
			return nil
		}
	}
	return fmt.Errorf("role %s has no entry %q in group %q", t.Role, name, group)
}

// AllowsRequests reports whether a runner turn has write access and request time.
func (t *Template) AllowsRequests() bool {
	return t.Access == agent.Write && t.Limits.RequestRuntime > 0
}

// AllowsWorlds reports whether the template grants development worlds.
func (t *Template) AllowsWorlds() bool {
	return t.developmentWorlds
}

// SandboxInstructions renders the role's shared prefix for a runner attempt.
func (t *Template) SandboxInstructions() string {
	var instructions strings.Builder
	fmt.Fprintf(&instructions, "%s\n\n%s\n\nThe worktree is at %s. Read launch material from %s, write result files to %s, and use %s for scratch files.\n",
		t.CommonBody, t.Body, sandboxlayout.WorkDir, sandboxlayout.LaunchDir, sandboxlayout.OutDir, sandboxlayout.TmpDir)
	if t.AllowsRequests() {
		instructions.WriteByte('\n')
		instructions.WriteString(requestInstructions)
	}
	if t.AllowsWorlds() {
		instructions.WriteByte('\n')
		instructions.WriteString(worldInstructions)
	}
	files := t.Files()
	if len(files) == 0 {
		return instructions.String()
	}
	scopes := make(map[string][]string)
	t.fileScopes(t.Result, "", scopes)
	instructions.WriteString("\nDeclared result files:\n")
	for _, entry := range files {
		fmt.Fprintf(&instructions, "- %s. %s Valid UTF-8. %s %s\n",
			entry.File, entry.Doc, entry.multilineRule(), entry.fileRule(scopes[entry.File]))
	}
	return instructions.String()
}

// fileScopes describes the declaring objects, including every use of a group.
func (t *Template) fileScopes(entries []Entry, parent string, scopes map[string][]string) {
	for _, entry := range entries {
		switch {
		case entry.Type == fileType && parent != "":
			scopes[entry.File] = append(scopes[entry.File], parent)
		case entry.Group != "":
			path := propertyPath(parent, entry.Name)
			if entry.List > 0 {
				path += "[]"
			}
			t.fileScopes(t.groups[entry.Group], path, scopes)
		}
	}
}

func (e Entry) fileRule(scopes []string) string {
	condition := e.condition()
	if len(scopes) != 0 {
		group := "at least one object is present at " + joinAlternatives(scopes)
		if condition != "" {
			group += " where " + condition
		}
		condition = group
	}
	if condition != "" {
		rule := "The file must not exist unless " + condition + "."
		if e.Optional {
			return rule + " It may be absent when that holds too."
		}
		return rule + " It is required when that holds."
	}
	if e.Optional {
		return "The file is optional."
	}
	return "The file is required."
}
