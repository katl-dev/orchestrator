package designcheck

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const readmeFixture = `# Docs

## Status words

- **draft**: written down.
- **proposal**: new.
- **accepted**: agreed.
- **record**: dated.

## Other

- **extra**: not a status word.
`

func fixtureWords(t *testing.T) []string {
	t.Helper()
	words, err := statusWords([]byte(readmeFixture))
	if err != nil {
		t.Fatal(err)
	}
	return words
}

// TestRepositoryDesigns is the check itself: every committed design obeys the
// rules.
func TestRepositoryDesigns(t *testing.T) {
	readme, err := os.ReadFile("../../docs/README.md")
	if err != nil {
		t.Fatal(err)
	}
	words, err := statusWords(readme)
	if err != nil {
		t.Fatal(err)
	}

	files, err := filepath.Glob("../../docs/design/*.md")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("no designs match docs/design/*.md")
	}

	for _, file := range files {
		content, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, problem := range checkDesign(filepath.Base(file), content, words) {
			t.Error(problem)
		}
	}
}

func TestStatusWords(t *testing.T) {
	got := fixtureWords(t)
	if want := []string{"draft", "proposal", "accepted", "record"}; !slices.Equal(got, want) {
		t.Errorf("statusWords = %v, want %v", got, want)
	}

	if _, err := statusWords([]byte("# Docs\n\n- **draft**: x.\n")); err == nil {
		t.Error("README without a Status words section returned no error")
	}
}

func TestCheckDesign(t *testing.T) {
	const part = "Status: draft · Part of [seter](../north-star.md)"

	tests := []struct {
		name    string
		content string
		// wantLines are the line numbers reported; empty means the design passes.
		wantLines []int
	}{
		{"part-of link on first, word on later", part + "\n\n## A\n\nStatus: proposal\n", nil},
		{"list of what is built", "Status: draft; the runner and the store are built\n", []int{1}},
		{"names an issue", "Status: proposal (#164)\n", []int{1}},
		{"part-of followed by an issue", part + ", tracked in #12\n", []int{1}},
		{"later section status not one word", part + "\n\n## A\n\nStatus: accepted, partly built\n", []int{5}},
		{"part-of link on a later status line", part + "\n\n## A\n\nStatus: proposal · Part of [seter](../north-star.md)\n", []int{5}},
		{"capitalised word", "Status: Draft\n", []int{1}},
		{"unknown word", "Status: done\n", []int{1}},
		{"emphasised status line", "**Status:** draft, mostly built\n", []int{1}},
		{"emphasised valid status line", "**Status:** draft\n", nil},
		{"lowercase keyword", "status: draft, mostly built\n", []int{1}},
		{"implementation plan", "## Implementation plan\n", []int{1}},
		{"build order", "### Build order\n", []int{1}},
		{"open questions lowercase", "## open questions\n", []int{1}},
		{"review findings closed and upper", "#### REVIEW FINDINGS ##\n", []int{1}},
		{"singular open question", "## Open question\n", []int{1}},
		{"mechanism sections", "## Planning\n\n## Plan usage\n\n### Found work\n\n### What is left for the maintainer\n", nil},
		{"run-in status paragraph", "**Status.** The status lists what the check reads.\n", nil},
		{"fenced block", "```md\n## Open questions\nStatus: draft, X built\n```\n", nil},
		{"indented fence-like line", "    ```\n## Build order\n", []int{2}},
		{"backtick in fence info", "```a`b\n## Open questions\n", []int{2}},
		{"fence in a nested bullet", "- a\n  - b\n\n    ```md\n    ## Open questions\n    Status: draft, X built\n    ```\n## Build order\n", []int{8}},
		{"tilde fence closed by a longer run", "~~~\n## Build order\n~~~~~\n## Build order\n", []int{4}},
		{"line number of a failing status line", "# T\n\nintro\n\nStatus: draft, x\n", []int{5}},
		{"no status line", "# T\n\ntext\n", nil},
	}

	words := fixtureWords(t)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			problems := checkDesign("x.md", []byte(tt.content), words)

			var got []int
			for _, p := range problems {
				var line int
				rest, ok := strings.CutPrefix(p, "docs/design/x.md:")
				if !ok {
					t.Fatalf("problem %q lacks the file prefix", p)
				}
				for _, c := range rest {
					if c < '0' || c > '9' {
						break
					}
					line = line*10 + int(c-'0')
				}
				got = append(got, line)
			}
			if !slices.Equal(got, tt.wantLines) {
				t.Errorf("problem lines = %v, want %v: %q", got, tt.wantLines, problems)
			}
		})
	}
}
