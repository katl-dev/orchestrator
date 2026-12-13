package main

import (
	"os/exec"
	"slices"
	"strings"
	"testing"
)

const modulePath = "github.com/katl-dev/orchestrator"

func forbiddenImports(paths []string) []string {
	var forbidden []string
	for _, path := range paths {
		if strings.HasPrefix(path, modulePath+"/agent/") ||
			path == modulePath+"/runner" || strings.HasPrefix(path, modulePath+"/runner/") ||
			path == modulePath+"/internal/runnercmd" || strings.HasPrefix(path, modulePath+"/internal/runnercmd/") ||
			path == modulePath+"/cmd/seter-runner" {
			forbidden = append(forbidden, path)
		}
	}
	return forbidden
}

func TestForbiddenImports(t *testing.T) {
	allowed := []string{
		modulePath + "/agent",
		modulePath + "/agentx",
		modulePath + "/runnerx",
		modulePath + "/internal/controlplanecmd",
		modulePath + "/internal/runnercmdx",
		modulePath + "/measures",
	}
	forbidden := []string{
		modulePath + "/agent/claude",
		modulePath + "/agent/fake/cmd/x",
		modulePath + "/runner",
		modulePath + "/runner/sandbox",
		modulePath + "/internal/runnercmd",
		modulePath + "/internal/runnercmd/config",
		modulePath + "/cmd/seter-runner",
	}
	if got := forbiddenImports(append(allowed, forbidden...)); !slices.Equal(got, forbidden) {
		t.Fatalf("forbidden imports = %v, want %v", got, forbidden)
	}
}

func TestControlPlaneImportGraph(t *testing.T) {
	for _, pkg := range []struct{ name, pattern string }{
		{"control-plane", "."},
		{"roles", modulePath + "/roles"},
	} {
		t.Run(pkg.name, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), "go", "list", "-deps", "-f", "{{.ImportPath}}", pkg.pattern)
			output, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("list dependencies for %s: %v\n%s", pkg.pattern, err, output)
			}
			paths := strings.Fields(string(output))
			if forbidden := forbiddenImports(paths); len(forbidden) != 0 {
				t.Errorf("imports forbidden packages: %v", forbidden)
			}
			if pkg.pattern == "." {
				// The agent root arrives through measures, so direct imports alone miss it.
				for _, required := range []string{"/internal/controlplanecmd", "/agent"} {
					if !slices.Contains(paths, modulePath+required) {
						t.Errorf("dependency listing is missing %s", modulePath+required)
					}
				}
			}
		})
	}
}
