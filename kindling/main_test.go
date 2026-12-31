package main

import (
	"flag"
	"os"
	"strings"
	"testing"
)

// Reject letting flag.Parse stop at the issue and choose a different instance.
func TestCriticalPathIssueAndConfig(t *testing.T) {
	t.Setenv("KINDLING_CONFIG", "missing.toml")
	for _, args := range [][]string{
		{"12", "-config", "other.toml"},
		{"-config", "other.toml", "12"},
		{"-config", "first.toml", "12", "-config", "other.toml"},
	} {
		fs := flag.NewFlagSet("critical-path", flag.ContinueOnError)
		fs.String("config", "kindling.toml", "")
		issue, err := parseCriticalPathIssue(fs, args)
		if err != nil || issue != 12 {
			t.Fatalf("parse %v = %d, %v, want issue 12", args, issue, err)
		}
		if got, err := resolveConfigPath(fs); err != nil || got != "other.toml" {
			t.Errorf("config for %v = %q, %v, want other.toml", args, got, err)
		}
	}
}

func TestCriticalPathRejectsInvalidArguments(t *testing.T) {
	for _, args := range [][]string{
		nil,
		{"-config", "other.toml"},
		{"0"},
		{"-2"},
		{"12", "13"},
		{"12", "-config", "other.toml", "13"},
	} {
		fs := flag.NewFlagSet("critical-path", flag.ContinueOnError)
		fs.String("config", "kindling.toml", "")
		if _, err := parseCriticalPathIssue(fs, args); err == nil {
			t.Errorf("parse %v accepted invalid arguments", args)
		}
	}
}

func TestResolveConfigPath(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.WriteFile("other.toml", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir("directory", 0o700); err != nil {
		t.Fatal(err)
	}

	for _, tt := range []struct {
		name     string
		args     []string
		env      string
		unsetEnv bool
		want     string
		wantErr  bool
	}{
		{name: "explicit default wins", args: []string{"-config", "kindling.toml"}, env: "other.toml", want: "kindling.toml"},
		{name: "flag bypasses unreadable variable", args: []string{"-config", "other.toml"}, env: "missing.toml", want: "other.toml"},
		{name: "readable variable", env: "other.toml", want: "other.toml"},
		{name: "missing file", env: "missing.toml", wantErr: true},
		{name: "directory", env: "directory", wantErr: true},
		{name: "neither set", unsetEnv: true, want: "kindling.toml"},
		{name: "empty variable", env: "", want: "kindling.toml"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("KINDLING_CONFIG", tt.env)
			if tt.unsetEnv {
				if err := os.Unsetenv("KINDLING_CONFIG"); err != nil {
					t.Fatal(err)
				}
			}
			fs := flag.NewFlagSet(tt.name, flag.ContinueOnError)
			fs.String("config", "kindling.toml", "")
			if err := fs.Parse(tt.args); err != nil {
				t.Fatal(err)
			}

			got, err := resolveConfigPath(fs)
			if tt.wantErr {
				if err == nil || !strings.Contains(err.Error(), "KINDLING_CONFIG") {
					t.Fatalf("resolveConfigPath error = %v, want error naming KINDLING_CONFIG", err)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("resolveConfigPath = %q, %v, want %q, nil", got, err, tt.want)
			}
		})
	}
}
