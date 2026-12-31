package gitdiff

import (
	"errors"
	"slices"
	"testing"
)

// Reject changes to the fixed diff format, drift between the two modes, and
// pathspecs passed as options. Text mode alone may force binary text hunks.
func TestPatchModes(t *testing.T) {
	var args []string
	const output = "patch with trailing space \n"
	git := func(got ...string) ([]byte, error) {
		args = slices.Clone(got)
		return []byte(output), nil
	}
	paths := []string{"a[1].go", "-file"}
	got, err := Patch(git, "base", "head", paths...)
	if err != nil || got != output {
		t.Fatalf("Patch = %q, %v, want %q", got, err, output)
	}
	want := []string{
		"diff",
		"-U0",
		"--inter-hunk-context=0",
		"--no-renames",
		"--no-ext-diff",
		"--no-textconv",
		"--no-color",
		"--no-relative",
		"--ignore-submodules=all",
		"--diff-algorithm=myers",
		"--indent-heuristic",
		"--src-prefix=a/",
		"--dst-prefix=b/",
		"--output-indicator-new=+",
		"--output-indicator-old=-",
		"--output-indicator-context= ",
		"base",
		"head",
		"--",
		"a[1].go",
		"-file",
	}
	if !slices.Equal(args, want) {
		t.Fatalf("Patch git arguments = %q, want %q", args, want)
	}

	got, err = TextPatch(git, "base", "head", paths...)
	if err != nil || got != output {
		t.Fatalf("TextPatch = %q, %v, want %q", got, err, output)
	}
	textAt := slices.Index(args, "--text")
	if textAt < 0 || textAt >= slices.Index(args, "--") {
		t.Fatalf("TextPatch git arguments = %q, want --text before pathspecs", args)
	}
	if withoutText := slices.Delete(slices.Clone(args), textAt, textAt+1); !slices.Equal(withoutText, want) {
		t.Errorf("TextPatch git arguments = %q, want Patch arguments plus --text", args)
	}
}

// A failed Git call cannot contribute a partial patch.
func TestPatchReturnsCallbackError(t *testing.T) {
	want := errors.New("git failed")
	git := func(...string) ([]byte, error) { return []byte("partial"), want }
	for _, read := range []func(func(...string) ([]byte, error), string, string, ...string) (string, error){Patch, TextPatch} {
		if got, err := read(git, "base", "head"); got != "" || err != want {
			t.Errorf("patch = %q, %v, want empty patch and the callback error", got, err)
		}
	}
}
