// Package roles derives role contracts from the embedded templates.
package roles

import (
	"embed"
	"io/fs"
	"slices"
	"strings"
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
