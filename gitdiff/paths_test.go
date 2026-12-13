package gitdiff

import (
	"errors"
	"slices"
	"testing"
)

// Trimming output, splitting on whitespace, or replacing invalid UTF-8 would
// corrupt at least one name. NUL is the only delimiter.
func TestPathsPreservesPathBytes(t *testing.T) {
	git := func(args ...string) ([]byte, error) {
		want := []string{"diff-tree", "-r", "--no-renames", "--name-only", "-z", "base", "head", "--", ":(glob)**/*.go", "-file"}
		if !slices.Equal(args, want) {
			t.Fatalf("git arguments = %q, want %q", args, want)
		}
		return []byte(" leading\x00trailing \x00\x00two\nlines\x00bad-\xff\x00"), nil
	}
	got, err := Paths(git, "base", "head", ":(glob)**/*.go", "-file")
	if want := []string{" leading", "trailing ", "two\nlines", "bad-\xff"}; err != nil || !slices.Equal(got, want) {
		t.Fatalf("Paths = %q, %v, want %q", got, err, want)
	}
}

// Keeping empty split entries would report a path in an empty stream.
func TestPathsEmptyOutput(t *testing.T) {
	got, err := Paths(func(...string) ([]byte, error) { return nil, nil }, "base", "head")
	if err != nil || len(got) != 0 {
		t.Fatalf("Paths = %q, %v, want no paths", got, err)
	}
}

// A failed Git call cannot contribute paths, and its error keeps its identity.
func TestPathsReturnsCallbackError(t *testing.T) {
	want := errors.New("git failed")
	got, err := Paths(func(...string) ([]byte, error) { return []byte("partial\x00"), want }, "base", "head")
	if got != nil || err != want {
		t.Fatalf("Paths = %q, %v, want nil paths and the callback error", got, err)
	}
}
