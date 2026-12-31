package target

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseUpOutputAcceptsDesignExample(t *testing.T) {
	data, err := os.ReadFile("testdata/up-output.json")
	if err != nil {
		t.Fatal(err)
	}
	out, err := ParseUpOutput(data)
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, p := range out.Positions {
		kinds = append(kinds, p.Name+":"+p.Kind)
	}
	if got := strings.Join(kinds, " "); got != "operator:user world:world root:setup" {
		t.Errorf("positions = %s", got)
	}
}

func position(name, kind, tools string) string {
	return `{"name":"` + name + `","kind":"` + kind + `","exec":["run"],"tools":[` + tools + `]}`
}

func doc(positions ...string) string {
	return `{"positions":[` + strings.Join(positions, ",") + `],"docs":[]}`
}

func TestParseUpOutputAcceptsUserPositionAfterOthers(t *testing.T) {
	input := doc(position("w", "world", `"a"`), position("u", "user", `"b"`))
	if _, err := ParseUpOutput([]byte(input)); err != nil {
		t.Fatal(err)
	}
}

func TestParseUpOutputRejects(t *testing.T) {
	user := position("u", "user", `"a"`)
	for _, tt := range []struct{ name, input, want string }{
		{"no user position", doc(position("w", "world", `"a"`)), "user"},
		{"no positions", doc(), "user"},
		{"duplicate name", doc(user, position("u", "world", `"a"`)), "duplicate"},
		{"open", doc(user, position("open", "world", `"a"`)), "positions[1].name"},
		{"close", doc(user, position("close", "world", `"a"`)), "positions[1].name"},
		{"slash in name", doc(user, position("a/b", "world", `"a"`)), "positions[1].name"},
		{"empty name", doc(user, position("", "world", `"a"`)), "positions[1].name"},
		{"unknown kind", doc(user, position("w", "admin", `"a"`)), "positions[1].kind"},
		{"slash in second position's tool", doc(user, position("w", "world", `"a","bin/b"`)), "positions[1].tools[1]"},
		{"empty tool", doc(user, position("w", "world", `""`)), "positions[1].tools[0]"},
		{"empty tools", doc(user, position("w", "world", ``)), "positions[1].tools"},
		{"empty exec", doc(user, `{"name":"w","kind":"world","exec":[],"tools":["a"]}`), "positions[1].exec"},
		{"unknown field", `{"positions":[` + user + `],"docs":[],"extra":1}`, "extra"},
		{"parent docs path", `{"positions":[` + user + `],"docs":["../x"]}`, "docs[0]"},
		{"absolute docs path", `{"positions":[` + user + `],"docs":["/etc"]}`, "docs[0]"},
		{"docs omitted", `{"positions":[` + user + `]}`, "docs"},
		{"docs null", `{"positions":[` + user + `],"docs":null}`, "docs"},
		{"null docs element", `{"positions":[` + user + `],"docs":[null]}`, "docs[0]"},
		{"null exec argument", doc(user, `{"name":"w","kind":"world","exec":["run",null],"tools":["a"]}`), "positions[1].exec[1]"},
		{"null tool", doc(user, `{"name":"w","kind":"world","exec":["run"],"tools":[null]}`), "positions[1].tools[0]"},
		{"trailing data", doc(user) + `{}`, "after the document"},
		{"not json", `positions`, "journeys.up output"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := ParseUpOutput([]byte(tt.input)); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %v, want one naming %q", err, tt.want)
			}
		})
	}
}

func TestUpInputValidate(t *testing.T) {
	for _, tt := range []struct {
		name    string
		in      UpInput
		wantErr bool
	}{
		{"journey", UpInput{Purpose: "journey", StateDir: "/vm/1"}, false},
		{"develop with absolute source", UpInput{Purpose: "develop", Source: "/home/u/wt", StateDir: "/vm/1"}, false},
		{"unknown purpose", UpInput{Purpose: "play", StateDir: "/vm/1"}, true},
		{"develop without source", UpInput{Purpose: "develop", StateDir: "/vm/1"}, true},
		{"develop with relative source", UpInput{Purpose: "develop", Source: "wt", StateDir: "/vm/1"}, true},
		{"journey with source", UpInput{Purpose: "journey", Source: "/wt", StateDir: "/vm/1"}, true},
		{"journey without state directory", UpInput{Purpose: "journey"}, true},
		{"develop with relative state directory", UpInput{Purpose: "develop", Source: "/wt", StateDir: "vm/1"}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.in.Validate(); (err != nil) != tt.wantErr {
				t.Fatalf("Validate() = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestParseUpOutputKeepsEmptyArgumentsAndDocs(t *testing.T) {
	input := `{"positions":[{"name":"u","kind":"user","exec":["run",""],"tools":["a"]}],"docs":[]}`
	out, err := ParseUpOutput([]byte(input))
	if err != nil {
		t.Fatal(err)
	}
	if got := out.Positions[0].Exec; len(got) != 2 || got[1] != "" {
		t.Errorf("exec = %q, want the empty argument kept", got)
	}
}

func TestParseBuildOutputRequiresAnExistingArtifactUnderOutput(t *testing.T) {
	outside := t.TempDir()
	folder := t.TempDir()
	for _, path := range []string{filepath.Join(folder, "image"), filepath.Join(outside, "secret")} {
		if err := os.WriteFile(path, []byte("fixture"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(outside, "secret"), filepath.Join(folder, "escape")); err != nil {
		t.Fatal(err)
	}
	if got, err := ParseBuildOutput([]byte(`{"artifacts":["image"]}`), folder); err != nil || len(got) != 1 || got[0] != "image" {
		t.Fatalf("valid artifact = %q, %v", got, err)
	}
	for _, data := range []string{
		`{"artifacts":["escape"]}`,
		`{"artifacts":["../secret"]}`,
		`{"artifacts":["/etc/passwd"]}`,
		`{"artifacts":["missing"]}`,
		`{"artifacts":[null]}`,
		`{}`,
		`{"artifacts":[]} false`,
	} {
		if _, err := ParseBuildOutput([]byte(data), folder); err == nil {
			t.Errorf("invalid build output accepted: %s", data)
		}
	}
}

func TestJourneyOutputsShareFraming(t *testing.T) {
	folder := t.TempDir()
	if err := os.WriteFile(filepath.Join(folder, "image"), []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	user := position("u", "user", `"a"`)
	for _, parser := range []struct {
		name   string
		valid  string
		decode func([]byte) error
	}{
		{
			"build",
			`{"artifacts":["image"]}`,
			func(data []byte) error {
				_, err := ParseBuildOutput(data, folder)
				return err
			},
		},
		{
			"up",
			doc(user),
			func(data []byte) error {
				_, err := ParseUpOutput(data)
				return err
			},
		},
	} {
		t.Run(parser.name, func(t *testing.T) {
			prefix := "journeys." + parser.name + " output:"
			for _, tt := range []struct{ name, input, want string }{
				{"unknown field", strings.TrimSuffix(parser.valid, "}") + `,"extra":1}`, "extra"},
				{"second document", parser.valid + " {}", "after the document"},
				{"stray bracket", parser.valid + " ]", "after the document"},
				{"stray brace", parser.valid + " }", "after the document"},
				{"trailing boolean", parser.valid + " false", "after the document"},
				{"empty input", "", "EOF"},
				{"trailing whitespace", parser.valid + " \n\t", ""},
			} {
				t.Run(tt.name, func(t *testing.T) {
					err := parser.decode([]byte(tt.input))
					if tt.want == "" {
						if err != nil {
							t.Fatalf("trailing whitespace rejected: %v", err)
						}
						return
					}
					if err == nil || !strings.HasPrefix(err.Error(), prefix) || !strings.Contains(err.Error(), tt.want) {
						t.Fatalf("error = %v, want prefix %q and text %q", err, prefix, tt.want)
					}
				})
			}
		})
	}
}
