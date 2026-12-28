package main

import (
	"flag"
	"os"
	"strings"
	"testing"
)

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
