package roles

import (
	"errors"
	"maps"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/agent"
)

func TestSandboxFileInstructions(t *testing.T) {
	reviewer := loadRole(t, "reviewer")
	want := reviewer.CommonBody + "\n\n" + reviewer.Body +
		"\n\nThe worktree is at /work. Read launch material from /launch, write result files to /out, and use /tmp for scratch files.\n"
	if got := reviewer.SandboxInstructions(); got != want {
		t.Fatal("instructions for a role without files changed")
	}
	washup := loadRole(t, "washup")
	_, files, found := strings.Cut(washup.SandboxInstructions(), "Declared result files:\n")
	if !found {
		t.Fatal("washup instructions have no file declarations")
	}
	for _, part := range []string{
		"washup.md",
		washup.Files()[0].Doc,
		"30000 characters",
		"Valid UTF-8",
		"no control characters but newline and tab",
		"must not exist unless status is done",
		"required when that holds",
	} {
		if !strings.Contains(files, part) {
			t.Errorf("file instructions omit %q", part)
		}
	}
}

func TestRequestInstructionsRequireRunnerSupport(t *testing.T) {
	template := loadRole(t, "implementer")
	if strings.Contains(template.Body, "request list") {
		t.Fatal("shared implementer body advertises a runner service")
	}
	if !strings.Contains(template.SandboxInstructions(), "request wait <n>") {
		t.Fatal("runner instructions do not explain how to wait for requests")
	}
	template.Limits.RequestRuntime = 0
	if strings.Contains(template.SandboxInstructions(), "request list") {
		t.Fatal("runner instructions advertise requests for a turn without request time")
	}
}

func TestRareFailureRule(t *testing.T) {
	// docs/design/delivery.md#review-convergence names these four roles.
	judges := []string{"designer", "planner", "reviewer", "triager"}
	const operator = "For a rare failure, a step the operator takes is a valid answer: if a volume is lost, the operator restores it from backup, and what changed since is lost."
	const requirement = "A requirement that forces heavy machinery to meet such a case is questioned before anything is designed to meet it."

	names := Names()
	if !slices.Contains(names, "reviewer") {
		t.Fatal("reviewer template is missing")
	}
	for _, name := range judges {
		if !slices.Contains(names, name) {
			continue
		}
		t.Run(name, func(t *testing.T) {
			body := strings.Join(strings.Fields(loadRole(t, name).Body), " ")
			for _, sentence := range []string{operator, requirement} {
				if !strings.Contains(body, sentence) {
					t.Errorf("missing rule sentence %q", sentence)
				}
			}
		})
	}
}

func TestFinderAndCheckerInstructions(t *testing.T) {
	design, err := os.ReadFile("../docs/design/delivery.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"reviewer", "spike-reviewer", "checker"} {
		body := loadRole(t, name).Body
		for _, trigger := range []string{"ordinary", "untrusted", "operator", "coinciding", "none"} {
			prefix := "- `" + trigger + "`: "
			_, definition, found := strings.Cut(string(design), prefix)
			definition, _, _ = strings.Cut(definition, "\n")
			if !found || !strings.Contains(body, prefix+definition) {
				t.Errorf("%s body omits the design's %s definition", name, trigger)
			}
		}
	}

	body := strings.Join(strings.Fields(loadRole(t, "reviewer").Body), " ")
	for _, exclusion := range []string{
		"Duplication belongs to the architectural review.",
		"Leave out anything the plan in force explicitly defers.",
		"Code with no caller yet is outside the change's reachable behaviour.",
	} {
		if !strings.Contains(body, exclusion) {
			t.Errorf("reviewer body omits %q", exclusion)
		}
	}
}

func TestReviewerNitDefinition(t *testing.T) {
	design, err := os.ReadFile("../docs/design/delivery.md")
	if err != nil {
		t.Fatal(err)
	}
	_, nits, found := strings.Cut(string(design), "\n## Nits\n")
	_, definition, hasDefinition := strings.Cut(nits, "A nit is ")
	definition, _, hasExamples := strings.Cut(definition, ":")
	definition = strings.Join(strings.Fields(definition), " ")
	body := strings.Join(strings.Fields(loadRole(t, "reviewer").Body), " ")
	if !found || !hasDefinition || !hasExamples || !strings.Contains(body, "A nit is "+definition+".") {
		t.Error("reviewer body omits the design's nit definition")
	}
}

// Every finder must use the current review contract and shared instructions.
func TestRiskyChangeReviewerParity(t *testing.T) {
	reviewer := loadRole(t, "reviewer")
	risky := loadRole(t, "risky-change-reviewer")
	spike := loadRole(t, "spike-reviewer")
	for _, finder := range []*Template{risky, spike} {
		if finder.Access != reviewer.Access || finder.Web != reviewer.Web ||
			finder.DifferFromAuthor != reviewer.DifferFromAuthor ||
			finder.AllowsWorlds() != reviewer.AllowsWorlds() ||
			!slices.Equal(finder.Paths, reviewer.Paths) || !slices.Equal(finder.Credentials, reviewer.Credentials) {
			t.Errorf("%s has different access or independence rules", finder.Role)
		}
		if finder.Limits != reviewer.Limits ||
			!reflect.DeepEqual(finder.Result, reviewer.Result) || !reflect.DeepEqual(finder.groups, reviewer.groups) {
			t.Errorf("%s has different limits or result contract", finder.Role)
		}
	}

	const heading = "\n## "
	reviewerSections := strings.Split(reviewer.Body, heading)[1:]
	riskySections := strings.Split(risky.Body, heading)[1:]
	if len(riskySections) < 2 || !strings.HasPrefix(riskySections[1], "Risky changes\n") {
		t.Fatal("risky-change reviewer needs a Risky changes section after What you have")
	}
	if !slices.Equal(slices.Delete(riskySections, 1, 2), reviewerSections) {
		t.Error("risky-change reviewer changed the shared review instructions")
	}
	spikeSections := strings.Split(spike.Body, heading)[1:]
	for _, section := range reviewerSections {
		title, _, _ := strings.Cut(section, "\n")
		switch title {
		case "Titles and criteria", "Later rounds", "Cosmetic edits":
			if !slices.Contains(spikeSections, section) {
				t.Errorf("spike reviewer changed or omitted %q", title)
			}
		}
	}
}

func TestDesignTableNamesTemplates(t *testing.T) {
	const path = "../docs/design/roles.md"
	doc, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := tableTemplates(string(doc))
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}

	names := Names()
	for _, name := range names {
		if !slices.Contains(rows[name], name) {
			t.Errorf("%s: role %q needs a row linking ../../roles/%s.md", path, name, name)
		}
	}
	for role, links := range rows {
		for _, name := range links {
			if !slices.Contains(names, name) {
				t.Errorf("%s: role %q links missing template %q", path, role, name)
			}
			if name != role {
				t.Errorf("%s: role %q links another role's template %q", path, role, name)
			}
		}
	}
}

func TestTableTemplates(t *testing.T) {
	const header = "| Role | Started by | Returns |\n| --- | --- | --- |\n"
	t.Run("ignores prose links", func(t *testing.T) {
		doc := header + "| Reviewer | Review | Verdict |\n\nSee the [template](../../roles/reviewer.md).\n"
		rows, err := tableTemplates(doc)
		if err != nil {
			t.Fatal(err)
		}
		want := map[string][]string{"reviewer": nil}
		if !maps.EqualFunc(rows, want, slices.Equal[[]string, string]) {
			t.Errorf("rows = %v, want %v", rows, want)
		}
	})
	t.Run("attributes links to their row", func(t *testing.T) {
		doc := header + "| Implementer | WorkItem | [template](../../roles/reviewer.md) |\n"
		rows, err := tableTemplates(doc)
		if err != nil {
			t.Fatal(err)
		}
		want := map[string][]string{"implementer": {"reviewer"}}
		if !maps.EqualFunc(rows, want, slices.Equal[[]string, string]) {
			t.Errorf("rows = %v, want %v", rows, want)
		}
	})
	t.Run("requires a roles table", func(t *testing.T) {
		doc := "| Name | Returns |\n| --- | --- |\n| Reviewer | Verdict |\n"
		if _, err := tableTemplates(doc); err == nil {
			t.Error("accepted a document without a roles table")
		}
	})
}

func tableTemplates(doc string) (map[string][]string, error) {
	lines := strings.Split(doc, "\n")
	templateLink := regexp.MustCompile(`\]\(\.\./\.\./roles/([a-z0-9-]+)\.md\)`)
	rows := make(map[string][]string)
	inRoleTable := false
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		cells := strings.SplitN(line, "|", 3)
		if len(cells) != 3 || cells[0] != "" {
			inRoleTable = false
			continue
		}
		cell := strings.TrimSpace(cells[1])
		if cell == "Role" {
			inRoleTable = true
			i++ // Skip the table separator.
			continue
		}
		if !inRoleTable {
			continue
		}
		role := strings.ReplaceAll(strings.ToLower(cell), " ", "-")
		var links []string
		for _, match := range templateLink.FindAllStringSubmatch(line, -1) {
			links = append(links, match[1])
		}
		rows[role] = append(rows[role], links...)
	}
	if len(rows) == 0 {
		return nil, errors.New("no roles table rows found")
	}
	return rows, nil
}

func loadRole(t *testing.T, name string) *Template {
	t.Helper()
	role, err := Load(name)
	if err != nil {
		t.Fatal(err)
	}
	return role
}

func TestParseRefuses(t *testing.T) {
	const common = "+++\n+++\nShared instructions.\n"
	const header = "role = \"example\"\naccess = \"write\"\n"
	const line = "[[result]]\nname = \"summary\"\ntype = \"Line\"\n"
	const choice = "[[result]]\nname = \"status\"\ntype = \"Choice\"\nvalues = [\"done\"]\n"
	const file = "[[result]]\nname = \"report\"\ntype = \"File\"\nfile = \"report.md\"\n"
	const group = "[[group.detail]]\nname = \"body\"\ntype = \"Prose\"\n"
	wrap := func(front string) []byte { return []byte("+++\n" + front + "+++\nRole instructions.\n") }

	good := header + choice + line + "max = 100\nlist = 5\nmin = 1\nwhen = {status = [\"done\"]}\n" + file
	if _, err := Parse("example", []byte(common), wrap(good)); err != nil {
		t.Fatalf("valid declaration refused: %v", err)
	}
	longFile := strings.Repeat("é", 128)
	cases := []struct {
		name    string
		role    string
		shared  string
		message string
	}{
		{"worlds on read role", strings.Replace(header, "write", "read", 1) + "development_worlds = true\n[limits]\nrequest_runtime = \"1h\"\n" + line, common, "development_worlds requires"},
		{"worlds without request time", header + "development_worlds = true\n" + line, common, "development_worlds requires"},
		{"unknown key", header + "unknown = true\n" + line, common, "unknown key"},
		{"unknown entry key", header + line + "unknown = true\n", common, "unknown key"},
		{"unknown limit", header + "[limits]\nunknown = 1\n" + line, common, "unknown key"},
		{"unparsable request_runtime", header + "[limits]\nrequest_runtime = \"4\"\n" + line, common, "invalid request_runtime"},
		{"unknown type", header + strings.Replace(line, "Line", "Text", 1), common, "unknown type"},
		{"unknown group", header + "[[result]]\nname = \"detail\"\ngroup = \"missing\"\n", common, "unknown group"},
		{
			"group cycle",
			header + "[[group.first]]\nname = \"next\"\ngroup = \"second\"\n" +
				"[[group.second]]\nname = \"next\"\ngroup = \"first\"\n",
			common,
			"group cycle",
		},
		{"values on Line", header + line + "values = []\n", common, "only Choice accepts values"},
		{"head on Line", header + line + "head = true\n", common, "only Location accepts head"},
		{"Choice without values", header + strings.Split(choice, "values")[0], common, "values are required for Choice"},
		{"file on Line", header + line + "file = \"\"\n", common, "only File accepts file"},
		{"File without file", header + strings.Split(file, "file =")[0], common, "a name in the output folder is required for File"},
		{
			"File with empty name",
			header + strings.Replace(file, "report.md", "", 1),
			common,
			`invalid file name "": expected a single plain path component`,
		},
		{
			"File with long name",
			header + strings.Replace(file, "report.md", longFile, 1),
			common,
			"invalid file name " + strconv.Quote(longFile) + ": 256 bytes exceeds the 255 byte limit",
		},
		{
			"File with slash",
			header + strings.Replace(file, "report.md", "dir/report.md", 1),
			common,
			`invalid file name "dir/report.md": expected a single plain path component`,
		},
		{
			"File with NUL",
			header + strings.Replace(file, "report.md", `report\u0000.md`, 1),
			common,
			`invalid file name "report\x00.md": expected a single plain path component`,
		},
		{"duplicate file", header + file + strings.Replace(file, "name = \"report\"", "name = \"another\"", 1), common, "duplicate file"},
		{"list on File", header + file + "list = 1\n", common, "list is not allowed on File"},
		{"max exceeds cap", header + line + "max = 121\n", common, "max must be between"},
		{"when names absent sibling", header + line + "when = {status = [\"done\"]}\n", common, "sibling Choice"},
		{"when names Line", header + line + choice + "when = {summary = [\"done\"]}\n", common, "sibling Choice"},
		{"when names absent value", header + choice + line + "when = {status = [\"missing\"]}\n", common, "is not in Choice"},
		{"paths on read role", strings.Replace(header, "write", "read", 1) + "paths = []\n" + line, common, "cannot declare paths"},
		{"web on independent role", header + "web = true\ndiffer_from_author = true\n" + line, common, "requires web to be false"},
		{"role mismatch", strings.Replace(header, "example", "different", 1) + line, common, "match the file name"},
		{"duplicate group", header + line + group, string(wrap(group)), "also declared in common.md"},
		{"minimum exceeds list", header + line + "list = 2\nmin = 3\n", common, "min requires a list"},
		{"minimum without list", header + line + "min = 0\n", common, "min requires a list"},
		{"common role key", header + line, string(wrap(header)), "unknown key"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse("example", []byte(tc.shared), wrap(tc.role))
			if err == nil || !strings.Contains(err.Error(), tc.message) {
				t.Errorf("want %q, got %v", tc.message, err)
			}
		})
	}
}

func TestParseAccepts255ByteFileName(t *testing.T) {
	const common = "+++\n+++\nShared instructions.\n"
	name := strings.Repeat("é", 127) + "a"
	body := "+++\nrole = \"example\"\naccess = \"write\"\n" +
		"[[result]]\nname = \"report\"\ntype = \"File\"\nfile = " + strconv.Quote(name) + "\n+++\nRole instructions.\n"
	template, err := Parse("example", []byte(common), []byte(body))
	if err != nil {
		t.Fatalf("valid file name refused: %v", err)
	}
	if files := template.Files(); len(files) != 1 || files[0].File != name {
		t.Fatalf("files = %v, want a single file named %q", files, name)
	}
}

func TestParseRoleSettings(t *testing.T) {
	reviewer := loadRole(t, "reviewer")
	if reviewer.Access != agent.ReadOnly || reviewer.Web || !reviewer.DifferFromAuthor {
		t.Errorf("unexpected reviewer access: %s, web %t, independence %t", reviewer.Access, reviewer.Web, reviewer.DifferFromAuthor)
	}
	if reviewer.Limits.RequestRuntime != 0 {
		t.Errorf("reviewer request runtime = %s, want zero", reviewer.Limits.RequestRuntime)
	}
	checker := loadRole(t, "checker")
	if checker.Access != agent.ReadOnly || checker.Web || !checker.DifferFromAuthor || checker.Limits != reviewer.Limits {
		t.Errorf("unexpected checker access %s, web %t, independence %t or limits %+v",
			checker.Access, checker.Web, checker.DifferFromAuthor, checker.Limits)
	}
	implementer := loadRole(t, "implementer")
	if implementer.Access != agent.Write || !implementer.Web || implementer.DifferFromAuthor {
		t.Errorf("unexpected implementer access: %s, web %t, independence %t", implementer.Access, implementer.Web, implementer.DifferFromAuthor)
	}
	want := Limits{
		TurnRuntime:     30 * time.Minute,
		RequestRuntime:  4 * time.Hour,
		HandoverRuntime: 5 * time.Minute,
		Compactions:     2,
		Rounds:          3,
	}
	if implementer.Limits != want {
		t.Errorf("implementer limits = %+v, want %+v", implementer.Limits, want)
	}
}

func TestLimitOverrides(t *testing.T) {
	limits := loadRole(t, "implementer").Limits

	// A partial override preserves omitted limits. An explicit zero clears a limit.
	requestRuntime := "1h"
	want := limits
	want.RequestRuntime = time.Hour
	if got, err := limits.Override(LimitOverrides{RequestRuntime: &requestRuntime}); err != nil || got != want {
		t.Errorf("request runtime override = %+v, %v, want %+v", got, err, want)
	}
	rounds := 0
	want = limits
	want.Rounds = 0
	if got, err := limits.Override(LimitOverrides{Rounds: &rounds}); err != nil || got != want {
		t.Errorf("rounds override = %+v, %v, want %+v", got, err, want)
	}

	for _, invalid := range []string{"soon", "-1m"} {
		if _, err := limits.Override(LimitOverrides{RequestRuntime: &invalid}); err == nil || !strings.Contains(err.Error(), "invalid request_runtime") {
			t.Errorf("request runtime %q: want invalid request_runtime error, got %v", invalid, err)
		}
	}
}

func TestImplementerNamesNoTargetTool(t *testing.T) {
	data, err := templates.ReadFile("implementer.md")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "katl-check") {
		t.Error("implementer.md names a target tool; the brief names the focused check")
	}
}

func TestDevelopmentWorldRoleInstructions(t *testing.T) {
	for _, name := range Names() {
		template := loadRole(t, name)
		want := name == "implementer" || name == "debugger"
		if template.AllowsWorlds() != want || strings.Contains(template.SandboxInstructions(), "world open [--nodes N]") != want {
			t.Errorf("%s development world permission or instructions differ from %t", name, want)
		}
	}
}

func TestResolverReason(t *testing.T) {
	testRebaseRoleReason(t, "resolver", "resolved")
}

func TestFixerReason(t *testing.T) {
	testRebaseRoleReason(t, "fixer", "fixed")
}

func testRebaseRoleReason(t *testing.T, role, success string) {
	t.Helper()
	template := loadRole(t, role)
	for _, tc := range []struct {
		body  string
		valid bool
	}{
		{`{"status":"` + success + `","reason":null}`, true},
		{`{"status":"` + success + `","reason":"extra"}`, false},
		{`{"status":"judgment","reason":"Choose which behaviour to keep"}`, true},
		{`{"status":"judgment","reason":null}`, false},
	} {
		if err := template.Validate([]byte(tc.body), Context{}); (err == nil) != tc.valid {
			t.Errorf("%s: %v, want valid = %t", tc.body, err, tc.valid)
		}
	}
}
