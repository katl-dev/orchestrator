package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestInitStoreWithoutGitHub(t *testing.T) {
	t.Setenv("GH_CONFIG_DIR", t.TempDir())
	t.Setenv("GH_HOST", "")
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("GH_ENTERPRISE_TOKEN", "")
	t.Setenv("GITHUB_ENTERPRISE_TOKEN", "")
	t.Setenv("PATH", t.TempDir())

	dir := t.TempDir()
	stateDir := filepath.Join(dir, "state")
	example, err := os.ReadFile("kindling.example.toml")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(filepath.Join(dir, "roles"), os.DirFS("roles")); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dir, "kindling.toml")
	config := strings.Replace(string(example), `state_dir = "~/.local/share/kindling"`, "state_dir = "+strconv.Quote(stateDir), 1)
	if config == string(example) {
		t.Fatal("example configuration has no matching state_dir setting")
	}
	if err := os.WriteFile(configPath, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := initStore(configPath); err != nil {
		t.Fatal(err)
	}

	store := filepath.Join(stateDir, "store")
	data, err := os.ReadFile(filepath.Join(store, "store.json"))
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		Repository string `json:"repository"`
		Version    int    `json:"version"`
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatal(err)
	}
	if manifest.Repository != "katl-dev/orchestrator" || manifest.Version != 1 {
		t.Errorf("manifest = %+v, want repository katl-dev/orchestrator and format 1", manifest)
	}
	entries, err := os.ReadDir(filepath.Join(store, "issues"))
	if err != nil || len(entries) != 0 {
		t.Fatalf("issues = %v, err = %v, want an empty directory", entries, err)
	}
}
