package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFormat(t *testing.T) {
	root := t.TempDir()
	mod := "module example.com/m\n\ngo 1.26\n"
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte(mod), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := newFormatter(root)
	if err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("x", 60)

	// An empty want means the input must be left as it is.
	for name, test := range map[string]struct{ in, want string }{
		"one-line literal over the limit": {
			in: `var v = []string{"` + long + `", "` + long + `"}`,
		},
		"one element per line is not joined": {
			in: "var v = []int{\n\t1,\n\t2,\n}",
		},
		"shared line that fits is joined": {
			in:   "var v = []int{\n\t1, 2,\n}",
			want: "var v = []int{1, 2}",
		},
		"shared line over the limit is split": {
			in:   "var v = []string{\n\t\"" + long + "\", \"" + long + "\",\n}",
			want: "var v = []string{\n\t\"" + long + "\",\n\t\"" + long + "\",\n}",
		},
		"table stays vertical": {
			in:   "var v = [][]int{\n\t{1}, {2},\n}",
			want: "var v = [][]int{\n\t{1},\n\t{2},\n}",
		},
		"comment prevents joining and stays with its element": {
			in:   "var v = []string{\n\t\"a\", \"b\", // b\n\t\"c\",\n}",
			want: "var v = []string{\n\t\"a\",\n\t\"b\", // b\n\t\"c\",\n}",
		},
		"packed numbers that cannot be joined keep their rows": {
			in: "var v = []byte{\n\t1, 2, // header\n\t3, 4,\n}",
		},
		"closer follows an opener that ends its line": {
			in:   "var v = f(\n\t1, 2)",
			want: "var v = f(\n\t1, 2,\n)",
		},
		"imports are grouped": {
			in:   "import (\n\t\"example.com/m/a\"\n\t\"fmt\"\n\t\"other.org/b\"\n)",
			want: "import (\n\t\"fmt\"\n\n\t\"other.org/b\"\n\n\t\"example.com/m/a\"\n)",
		},
	} {
		t.Run(name, func(t *testing.T) {
			in := "package p\n\n" + test.in + "\n"
			want := in
			if test.want != "" {
				want = "package p\n\n" + test.want + "\n"
			}

			got, err := f.format("p.go", []byte(in), &stats{})
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != want {
				t.Fatalf("got:\n%s\nwant:\n%s", got, want)
			}

			again, err := f.format("p.go", got, &stats{})
			if err != nil || string(again) != want {
				t.Fatalf("second run: %v\n%s", err, again)
			}
		})
	}
}

func TestVerifyRejectsMovedComment(t *testing.T) {
	before := "package p\n\nvar v = []int{\n\t1, // one\n\t2,\n}\n"
	after := "package p\n\nvar v = []int{\n\t1,\n\t2, // one\n}\n"
	if verify([]byte(before), []byte(after)) == nil {
		t.Fatal("a comment moved to another element was accepted")
	}
}
