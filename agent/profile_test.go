package agent_test

import (
	"testing"

	"github.com/katl-dev/orchestrator/agent"
)

func TestParseProfile(t *testing.T) {
	got, err := agent.ParseProfile("example-runtime/model.v2/high")
	if err != nil {
		t.Fatal(err)
	}

	want := agent.Profile{Harness: "example-runtime", Model: "model.v2", Effort: "high"}
	if got != want {
		t.Errorf("parsed profile = %+v, want %+v", got, want)
	}
}

func TestParseProfileRejectsMalformedText(t *testing.T) {
	for _, input := range []string{
		"",
		"runtime/model",
		"runtime/model/effort/extra",
		"/model/effort",
		"runtime//effort",
		"runtime/model/",
		"runtime/ /effort",
		"runtime/model/high effort",
		"runtime/model/effort\n",
	} {
		if _, err := agent.ParseProfile(input); err == nil {
			t.Errorf("ParseProfile(%q) succeeded", input)
		}
	}
}

func TestProfileString(t *testing.T) {
	profile := agent.Profile{Harness: "runtime", Model: "model", Effort: "effort"}
	if got := profile.String(); got != "runtime/model/effort" {
		t.Errorf("profile text = %q, want %q", got, "runtime/model/effort")
	}
}
