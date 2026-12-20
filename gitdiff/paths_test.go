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

// Reject tokenizing paths with whitespace or abbreviating raw object IDs.
// A directory inventory includes unchanged files and distinguishes nested
// directories from their direct parents.
func TestChangeMetadataAndInventory(t *testing.T) {
	const oldID = "0123456789012345678901234567890123456789012345678901234567890123"
	const newID = "1234567890123456789012345678901234567890123456789012345678901234"
	const unusual = "dir/ leading\tline\n\xff"
	git := func(args ...string) ([]byte, error) {
		switch args[0] {
		case "diff-tree":
			if !slices.Contains(args, "--raw") || !slices.Contains(args, "--no-abbrev") || !slices.Contains(args, "--no-renames") || !slices.Contains(args, "-z") {
				t.Fatalf("raw metadata args = %q", args)
			}
			return []byte(":100644 100755 " + oldID + " " + newID + " M\x00" + unusual + "\x00"), nil
		case "ls-tree":
			return []byte("100755 blob " + newID + "\t" + unusual + "\x00100644 blob " + oldID + "\tdir/nested/file\x00100644 blob " + oldID + "\troot\x00"), nil
		default:
			t.Fatalf("unexpected git command %q", args)
			return nil, nil
		}
	}
	changes, err := Changes(git, "base", "head")
	if err != nil || !slices.Equal(changes, []Change{{Path: unusual, OldMode: "100644", NewMode: "100755", OldBlob: oldID, NewBlob: newID, Status: "M"}}) {
		t.Fatalf("changes = %+v, %v", changes, err)
	}
	dirs, err := Inventory(git, "head")
	if err != nil || len(dirs) != 3 || !slices.Equal(dirs["dir"], []string{unusual}) || !slices.Equal(dirs["dir/nested"], []string{"dir/nested/file"}) || !slices.Equal(dirs["."], []string{"root"}) {
		t.Fatalf("inventory = %q, %v", dirs, err)
	}
}
