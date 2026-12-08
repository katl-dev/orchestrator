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
		modulePath + "/measures",
	}
	forbidden := []string{
		modulePath + "/agent/claude",
		modulePath + "/agent/fake/cmd/x",
		modulePath + "/runner",
		modulePath + "/runner/sandbox",
		modulePath + "/cmd/seter-runner",
	}
	if got := forbiddenImports(append(allowed, forbidden...)); !slices.Equal(got, forbidden) {
		t.Fatalf("forbidden imports = %v, want %v", got, forbidden)
	}
}

func TestControlPlaneImportGraph(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "go", "list", "-deps", "-f", "{{.ImportPath}}", ".")
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("list control plane dependencies: %v\n%s", err, output)
	}
	paths := strings.Fields(string(output))
	if forbidden := forbiddenImports(paths); len(forbidden) != 0 {
		t.Errorf("control plane imports forbidden packages: %v", forbidden)
	}
	// The agent root arrives through measures, so direct imports alone miss it.
	if !slices.Contains(paths, modulePath+"/agent") {
		t.Error("dependency listing is missing the transitive import of agent")
	}
}
