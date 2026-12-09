// Package roles derives role contracts from the embedded templates.
package roles

import (
	"embed"
	"fmt"
	"io/fs"
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/sandboxlayout"
)

//go:embed *.md
var templates embed.FS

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

// SandboxInstructions renders the role's shared prefix for a runner attempt.
func (t *Template) SandboxInstructions() string {
	return fmt.Sprintf("%s\n\n%s\n\nThe worktree is at %s. Read launch material from %s, write result files to %s, and use %s for scratch files.\n",
		t.CommonBody, t.Body, sandboxlayout.WorkDir, sandboxlayout.LaunchDir, sandboxlayout.OutDir, sandboxlayout.TmpDir)
}
