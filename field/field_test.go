package field_test

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/field"
)

func TestOpenFence(t *testing.T) {
	for _, tc := range []struct {
		name    string
		body    string
		start   int
		closing string
	}{
		{name: "plain prose needs no closer", body: "plain text\n"},
		{name: "a balanced block needs no closer", body: "```go\ncode\n```\nafter"},
		{name: "a short run cannot close a longer opener", body: "````\n```\n", closing: "````"},
		{name: "a longer run can close a shorter opener", body: "```\ncode\n````"},
		{name: "a tilde opener needs a tilde closer", body: "~~~go\ncode", closing: "~~~"},
		{name: "a different marker cannot close a fence", body: "```\n~~~\n", closing: "```"},
		{name: "an inline run cannot open a fence", body: "text ```go\n"},
		{name: "backticks in the info string invalidate an opener", body: "```a`b\n"},
		{name: "four spaces invalidate an opener", body: "    ```\n"},
		{name: "a deeper list fence needs no column-zero closer", body: "- a\n    ```sh\n    x\n"},
		{name: "offset counts bytes and includes indentation", body: "é\r\n   ```go\r\ncode", start: len("é\r\n"), closing: "```"},
		{name: "text after the run invalidates a closer", body: "```\n```x", closing: "```"},
		{name: "four spaces invalidate a closer", body: "```\n    ```", closing: "```"},
		{name: "a closer permits up to three spaces and trailing whitespace", body: "```\r\n   ``` \t\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start, closing, open := field.OpenFence(tc.body)
			if start != tc.start || closing != tc.closing || open != (tc.closing != "") {
				t.Errorf("OpenFence(%q) = (%d, %q, %t), want (%d, %q, %t)", tc.body, start, closing, open, tc.start, tc.closing, tc.closing != "")
			}
		})
	}
}

// Reject scanners that mistake indented code or invalid info strings for
// fences, lose line terminators, report offsets in characters, or ignore the
// active list indentation when reading an opener or closer.
func TestMarkdownLines(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want []field.MarkdownLine
	}{
		{
			name: "four spaces start indented code",
			body: "    ```\nx\n",
			want: []field.MarkdownLine{{Text: "    ```\n"}, {Text: "x\n", Start: 8}},
		},
		{
			name: "backtick in backtick fence info",
			body: "```a`b\nx\n",
			want: []field.MarkdownLine{{Text: "```a`b\n"}, {Text: "x\n", Start: 7}},
		},
		{
			name: "backtick in tilde fence info",
			body: "~~~a`b\nx\n~~~\n",
			want: []field.MarkdownLine{
				{Text: "~~~a`b\n", Fence: "~~~", Opener: true},
				{Text: "x\n", Start: 7, Fence: "~~~"},
				{Text: "~~~\n", Start: 9, Fence: "~~~", Closer: true},
			},
		},
		{
			name: "tab starts indented code",
			body: "\t```\nx",
			want: []field.MarkdownLine{{Text: "\t```\n"}, {Text: "x", Start: 5}},
		},
		{
			name: "mixed line endings and byte offsets",
			body: "é\r\n   ```go\r\ncode\r````\r\nafter\n",
			want: []field.MarkdownLine{
				{Text: "é\r\n"},
				{Text: "   ```go\r\n", Start: 4, Fence: "```", Opener: true},
				{Text: "code\r", Start: 14, Fence: "```"},
				{Text: "````\r\n", Start: 19, Fence: "```", Closer: true},
				{Text: "after\n", Start: 25},
			},
		},
		{
			name: "unclosed fence",
			body: "```\ncode",
			want: []field.MarkdownLine{
				{Text: "```\n", Fence: "```", Opener: true},
				{Text: "code", Start: 4, Fence: "```"},
			},
		},
		{
			name: "fence in a nested bullet",
			body: "- a\n  - b\n    ```\n    x\n    ```\ny\n",
			want: []field.MarkdownLine{
				{Text: "- a\n"},
				{Text: "  - b\n", Start: 4},
				{Text: "    ```\n", Start: 10, Fence: "```", Opener: true},
				{Text: "    x\n", Start: 18, Fence: "```"},
				{Text: "    ```\n", Start: 24, Fence: "```", Closer: true},
				{Text: "y\n", Start: 32},
			},
		},
		{
			name: "nested bullet under an ordered item",
			body: "10. a\n    - b\n      ```\n      x\n      ```\ny\n",
			want: []field.MarkdownLine{
				{Text: "10. a\n"},
				{Text: "    - b\n", Start: 6},
				{Text: "      ```\n", Start: 14, Fence: "```", Opener: true},
				{Text: "      x\n", Start: 24, Fence: "```"},
				{Text: "      ```\n", Start: 32, Fence: "```", Closer: true},
				{Text: "y\n", Start: 42},
			},
		},
		{
			name: "tab-indented fence in a bullet",
			body: "- a\n\t```\n\tx\n\t```\ny\n",
			want: []field.MarkdownLine{
				{Text: "- a\n"},
				{Text: "\t```\n", Start: 4, Fence: "```", Opener: true},
				{Text: "\tx\n", Start: 9, Fence: "```"},
				{Text: "\t```\n", Start: 12, Fence: "```", Closer: true},
				{Text: "y\n", Start: 17},
			},
		},
		{
			name: "tab after marker advances from the marker end",
			body: "-\ta\n\t\t```\nx\n",
			want: []field.MarkdownLine{{Text: "-\ta\n"}, {Text: "\t\t```\n", Start: 4}, {Text: "x\n", Start: 10}},
		},
		{
			name: "prose after a list restores the top-level limit",
			body: "- a\n\ntext\n    ```\nx\n",
			want: []field.MarkdownLine{
				{Text: "- a\n"},
				{Text: "\n", Start: 4},
				{Text: "text\n", Start: 5},
				{Text: "    ```\n", Start: 10},
				{Text: "x\n", Start: 18},
			},
		},
		{
			name: "a marker in indented code does not start a list",
			body: "    - a\n    ```\nx\n",
			want: []field.MarkdownLine{{Text: "    - a\n"}, {Text: "    ```\n", Start: 8}, {Text: "x\n", Start: 16}},
		},
		{
			name: "five or more columns after a marker start indented code",
			body: "-      a\n      ```\nx\n",
			want: []field.MarkdownLine{{Text: "-      a\n"}, {Text: "      ```\n", Start: 9}, {Text: "x\n", Start: 19}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []field.MarkdownLine
			var joined strings.Builder
			for line := range field.MarkdownLines(tc.body) {
				got = append(got, line)
				joined.WriteString(line.Text)
			}
			if got := joined.String(); got != tc.body {
				t.Errorf("joined lines = %q, want %q", got, tc.body)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("lines = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestFieldTypesAreOpaque(t *testing.T) {
	// A named string or a struct with a public field would let callers bypass validation.
	for _, typ := range []reflect.Type{
		reflect.TypeFor[field.Choice](),
		reflect.TypeFor[field.IssueRef](),
		reflect.TypeFor[field.Location](),
		reflect.TypeFor[field.Line](),
		reflect.TypeFor[field.EditLine](),
		reflect.TypeFor[field.Prose](),
		reflect.TypeFor[field.File](),
		reflect.TypeFor[field.CommitMessage](),
	} {
		if typ.Kind() != reflect.Struct {
			t.Errorf("%v is not a struct", typ)
			continue
		}
		for member := range typ.Fields() {
			if member.IsExported() {
				t.Errorf("%v exposes %s", typ, member.Name)
			}
		}
	}
}

func TestChoice(t *testing.T) {
	allowed := []string{"retry", "split"}
	choice, err := field.NewChoice("retry", allowed)
	if err != nil || choice.Value() != "retry" {
		t.Fatalf("valid choice = %q, %v", choice.Value(), err)
	}
	choice, err = field.NewChoice("retry ", allowed)
	assertRefused(t, choice, err)
}

func TestIssueRef(t *testing.T) {
	exists := func(n int) bool { return n == 7 || n == 0 }
	ref, err := field.NewIssueRef(7, exists)
	if err != nil || ref.Number() != 7 {
		t.Fatalf("valid issue reference = %d, %v", ref.Number(), err)
	}
	for _, n := range []int{-1, 0, 8} {
		ref, err := field.NewIssueRef(n, exists)
		assertRefused(t, ref, err)
	}
	ref, err = field.NewIssueRef(7, nil)
	assertRefused(t, ref, err)
}

func TestLocation(t *testing.T) {
	const present = "src/main.go"
	// A lookup that vouches for malformed paths must not bypass path validation.
	lines := func(path string) (int, bool) { return 12, path != "missing.go" }
	location, err := field.NewLocation(present, 12, lines)
	if err != nil || location.Path() != present || location.Line() != 12 {
		t.Fatalf("valid location = %q:%d, %v", location.Path(), location.Line(), err)
	}
	for _, path := range []string{"", ".", "..", "/main.go", "../main.go", "src/../main.go", "src//main.go", "./main.go", "missing.go", "a\x00.go"} {
		location, err := field.NewLocation(path, 1, lines)
		if err == nil || location != (field.Location{}) {
			t.Errorf("accepted invalid location %q: %+v, %v", path, location, err)
		}
	}
	for _, line := range []int{0, 13} {
		location, err := field.NewLocation(present, line, lines)
		assertRefused(t, location, err)
	}
	location, err = field.NewLocation(present, 1, nil)
	assertRefused(t, location, err)
}

func TestTextCapsAndCharacters(t *testing.T) {
	t.Run("Line", func(t *testing.T) {
		checkText(t, field.NewLine, 120, false)
	})
	t.Run("Edit line", func(t *testing.T) {
		checkText(t, field.NewEditLine, 4000, false)
		for _, tc := range []struct{ text, markdown string }{
			{"\t@user \t", "\t@\u200buser \t"},
			{"", ""},
		} {
			line, err := field.NewEditLine(tc.text, 8)
			if err != nil || line.Markdown() != tc.markdown {
				t.Errorf("edit line Markdown = %q, %v, want %q", line.Markdown(), err, tc.markdown)
			}
		}
		line, err := field.NewEditLine("\té", 1)
		assertRefused(t, line, err)
	})
	t.Run("Prose", func(t *testing.T) {
		checkText(t, field.NewProse, 4000, true)
	})
	t.Run("File", func(t *testing.T) {
		declared := []string{"plan.md"}
		checkText(t, func(s string, max int) (field.File, error) {
			return field.NewFile("plan.md", declared, s, max)
		}, 30000, true)
		file, err := field.NewFile("answer.md", declared, "valid text", 20)
		assertRefused(t, file, err)
		for _, blank := range []string{"", " ", "\n\t \n"} {
			file, err := field.NewFile("plan.md", declared, blank, 20)
			assertRefused(t, file, err)
		}
		const text = "\n plan \n"
		file, err = field.NewFile("plan.md", declared, text, 20)
		if err != nil || file.Markdown() != text {
			t.Fatalf("file Markdown = %q, %v, want %q", file.Markdown(), err, text)
		}
	})
}

// Multibyte input at the cap catches byte counting. An input one rune over it
// must produce a zero value and an error, even if a prefix would be valid.
func checkText[T interface {
	comparable
	Markdown() string
}](t *testing.T, makeText func(string, int) (T, error), cap int, multiline bool) {
	t.Helper()
	limit := strings.Repeat("é", cap)
	value, err := makeText(limit, cap)
	if err != nil || value.Markdown() != limit {
		t.Fatalf("text at the cap changed or was refused: %v", err)
	}
	for _, input := range []struct {
		text string
		max  int
	}{
		{limit + "é", cap},
		{"éé", 1},
		{"a", 0},
		{"a", -1},
		{"a", cap + 1},
		{"\xff", cap},
		{"\x00", cap},
		{"\r", cap},
		{"\u0085", cap},
	} {
		value, err := makeText(input.text, input.max)
		assertRefused(t, value, err)
	}
	value, err = makeText("a\n\t@user", cap)
	if multiline {
		if err != nil || value.Markdown() != "a\n\t@\u200buser" {
			t.Fatalf("multiline Markdown = %q, %v", value.Markdown(), err)
		}
	} else {
		assertRefused(t, value, err)
		value, err = makeText("@user", cap)
		if err != nil || value.Markdown() != "@\u200buser" {
			t.Fatalf("single-line Markdown = %q, %v", value.Markdown(), err)
		}
	}
}

func assertRefused[T comparable](t *testing.T, value T, err error) {
	t.Helper()
	var zero T
	if err == nil || value != zero {
		t.Fatalf("want zero value and an error, got %T (zero=%t), %v", value, value == zero, err)
	}
}

func TestNeutralise(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"@user", "@\u200buser"},
		{"@org/team", "@\u200borg/team"},
		{"Fixes #1", "Fixes \u200b#1"},
		{"Fixes GH-1", "Fixes \u200bGH-1"},
		{"closes: gh-4", "closes: \u200bgh-4"},
		{"resolved: owner/repo#2", "resolved: \u200bowner/repo#\u200b2"},
		{"CLOSES https://github.com/o/r/issues/3", "CLOSES \u200bhttps://github.com/o/r/issues/3"},
		{"fixed https://github.com/o/r/pull/5", "fixed \u200bhttps://github.com/o/r/pull/5"},
		{"<!--", "&lt;!--"},
		{"owner/re.po#4", "owner/re.po#\u200b4"},
		{"See #6 and https://github.com/o/r/issues/3", "See #6 and https://github.com/o/r/issues/3"},
		{"See GH-6", "See GH-6"},
	} {
		got := field.Neutralise(tc.in)
		if got != tc.want {
			t.Errorf("Neutralise(%q) = %q, want %q", tc.in, got, tc.want)
		}
		if twice := field.Neutralise(got); twice != tc.want {
			t.Errorf("second Neutralise(%q) = %q, want %q", tc.in, twice, tc.want)
		}
	}
}

func TestCommitMessageCapsAndCharacters(t *testing.T) {
	subject, body := strings.Repeat("é", 72), strings.Repeat("é", 4000)
	message, err := field.NewCommitMessage(subject, body)
	if err != nil || message.Subject() != subject || message.Body() != body {
		t.Fatalf("commit message at the caps changed or was refused: %v", err)
	}
	for _, tc := range []struct{ subject, body string }{
		{subject + "é", body},
		{subject, body + "é"},
		{"subject\xff", ""},
		{"subject", "body\xff"},
		{"first\nsecond", ""},
		{"first\tsecond", ""},
		{"subject", "first\rsecond"},
	} {
		message, err := field.NewCommitMessage(tc.subject, tc.body)
		assertRefused(t, message, err)
	}
}

func TestCommitMessageRefusals(t *testing.T) {
	const subject = "Change result validation"
	for _, tc := range []struct {
		name, subject, body string
		want                error
	}{
		{"mention", subject, "Thanks @org/team.", field.ErrMention},
		{"local closing reference", "Fixes #9", "", field.ErrClosing},
		{"GH closing reference in subject", "Fixes GH-12", "", field.ErrClosing},
		{"GH closing reference in body", subject, "Resolves GH-12", field.ErrClosing},
		{"URL closing reference", subject, "Closes https://github.com/o/r/pull/4", field.ErrClosing},
		{"cross-repository reference", subject, "See owner/re.po#12.", field.ErrCrossRepo},
		{"HTML comment opener", subject, "Some prose.\n\n<!-- marker -->", field.ErrCommentOpener},
		{"co-author attached to prose", subject, "Some prose.\nCo-authored-by: Name <n@example.com>", field.ErrCoAuthor},
		{"co-author in subject", "Reject CO-AUTHORED-BY here", "", field.ErrCoAuthor},
		{"skip-checks mid-body", subject, "First paragraph.\nskip-checks: true\n\nLast paragraph.", field.ErrSkipCI},
		{"skip-checks in subject", "Configure SKIP-CHECKS: false", "", field.ErrSkipCI},
		{"skip ci in subject", "Change result [skip ci] validation", "", field.ErrSkipCI},
		{"ci skip", subject, "Text [CI SKIP] text", field.ErrSkipCI},
		{"no ci", subject, "Text [no ci] text", field.ErrSkipCI},
		{"skip actions", subject, "Text [skip actions] text", field.ErrSkipCI},
		{"actions skip", subject, "Text [actions skip] text", field.ErrSkipCI},
		{"trailer inside last paragraph", subject, "Some prose.\n\nSigned-off-by: x\nContinuation.\n\t\n", field.ErrTrailer},
		{"trailer without space after colon", subject, "Some prose.\n\nReviewed-by:someone", field.ErrTrailer},
		{"trailer with space before colon", subject, "Some prose.\n\nReviewed-by : someone", field.ErrTrailer},
		{"trailer with empty value", subject, "Some prose.\n\nReviewed-by:", field.ErrTrailer},
		{"trailer with whitespace-only value", subject, "Some prose.\n\nAcked-by:\t\n", field.ErrTrailer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			message, err := field.NewCommitMessage(tc.subject, tc.body)
			assertRefused(t, message, err)
			if !errors.Is(err, tc.want) {
				t.Errorf("error = %v, want %v", err, tc.want)
			}
		})
	}
	for _, body := range []string{
		"Follows up GH-12.",
		"Note: y\n\t\nSee #7 for details.\n",
		"Note:y\n\nThe parser accepts it.\n",
		"Some prose.\n\nRatio 3:1 holds.\n",
		"Some prose.\n\nWrapped text\n  Key: continued\n",
	} {
		message, err := field.NewCommitMessage(subject, body)
		if err != nil || message.Subject() != subject || message.Body() != body {
			t.Errorf("ordinary prose %q changed or was refused: %v", body, err)
		}
	}
}
