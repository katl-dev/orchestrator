package config

import (
	"strings"
	"testing"

	rolefiles "github.com/katl-dev/orchestrator/kindling/roles"
	roletemplates "github.com/katl-dev/orchestrator/roles"
)

// Reject an instruction file with no declared role, a role with missing
// instructions, a duplicate role name, or a reference to a missing template.
func TestDeclarationsCoverInstructions(t *testing.T) {
	names := map[string]bool{}
	instructions := map[string]bool{}
	for _, declaration := range Declarations() {
		if declaration.Name == "" || names[declaration.Name] {
			t.Errorf("empty or duplicate role name %q", declaration.Name)
		}
		names[declaration.Name] = true
		files := []string{declaration.Instructions + ".md"}
		if declaration.Name == RoleDesignReviewer {
			// The design criteria replace part of the reviewer template.
			files = append(files, declaration.Name+".md")
		}
		for _, file := range files {
			if _, err := rolefiles.Files.ReadFile(file); err != nil {
				t.Errorf("role %s: %v", declaration.Name, err)
			}
			instructions[file] = true
		}
		if declaration.Template != "" {
			template, err := roletemplates.Load(declaration.Template)
			if err != nil {
				t.Errorf("role %s: %v", declaration.Name, err)
			} else if len(template.Schema()) == 0 {
				t.Errorf("role %s: template has no schema", declaration.Name)
			}
		}
	}
	files, err := rolefiles.Files.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if strings.HasSuffix(file.Name(), ".md") && !instructions[file.Name()] {
			t.Errorf("embedded instructions %s have no declared role", file.Name())
		}
	}
}
