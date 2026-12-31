package roles_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/roles"
)

const ownerExample = `{"change":"behaviour","owners":[{"question":"Which disk receives the write?","owner":"storage/bind.go Bind","route":"install.Write -> Bind","agree":"resume.Write, retry.Write","varies":"device name, never bound identity"}]}`

const repairExample = `{"question":"Which disk receives the write?","owner_path":"storage/bind.go","definition":"func Bind(","retire":[{"path":"install/write.go","literal":"func resolveAgain("}],"callers":[{"path":"install/write.go","name":"Write"}],"preserve":"A retry after renaming writes to the original disk.","compatibility":"none"}`

func decodeOwnership[T any](t *testing.T, value string) T {
	t.Helper()
	var result T
	if err := json.Unmarshal([]byte(value), &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func requireOwnershipError(t *testing.T, err error, path string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), path+":") {
		t.Fatalf("error = %v, want problem at %s", err, path)
	}
}

func TestOwnershipPlanSection(t *testing.T) {
	account := decodeOwnership[roles.DecisionOwners](t, ownerExample)
	section, err := account.PlanSection()
	want := "## Decisions and owners\n- Which disk receives the write? Owner: storage/bind.go Bind. Route: install.Write -> Bind. Agree: resume.Write, retry.Write. May vary: device name, never bound identity."
	if err != nil || section != want {
		t.Fatalf("section = %q, %v, want %q", section, err, want)
	}
	mechanical := decodeOwnership[roles.DecisionOwners](t, `{"change":"mechanical","owners":[]}`)
	if section, err := mechanical.PlanSection(); err != nil || section != "" {
		t.Fatalf("mechanical section = %q, %v", section, err)
	}
	if err := (roles.DecisionOwners{}).Validate(false); err != nil {
		t.Fatal(err)
	}
	wide := strings.Repeat("界", 60)
	account.Owners = []roles.OwnerRow{
		{Question: wide + "一", Owner: wide, Route: wide, Agree: wide, Varies: wide},
		{Question: wide + "二", Owner: wide, Route: wide, Agree: wide, Varies: wide},
	}
	if _, err := account.PlanSection(); err != nil {
		t.Fatalf("plan section is within the character limit: %v", err)
	}

	// Reject validators that only check individual Lines and miss the outcome
	// requirements, row uniqueness or the limit after rendering.
	tests := []struct {
		name   string
		mutate func(*roles.DecisionOwners)
		path   string
	}{
		{"missing change", func(a *roles.DecisionOwners) { a.Change = nil }, "change"},
		{"unknown change", func(a *roles.DecisionOwners) { *a.Change = "behavior" }, "change"},
		{"empty behaviour rows", func(a *roles.DecisionOwners) { a.Owners = []roles.OwnerRow{} }, "owners"},
		{"mechanical rows", func(a *roles.DecisionOwners) { *a.Change = roles.MechanicalChange }, "owners"},
		{"null mechanical rows", func(a *roles.DecisionOwners) { *a = mechanical; a.Owners = nil }, "owners"},
		{"blank route", func(a *roles.DecisionOwners) { a.Owners[0].Route = " " }, "owners[0].route"},
		{"duplicate question", func(a *roles.DecisionOwners) { a.Owners = append(a.Owners, a.Owners[0]) }, "owners[1].question"},
		{"too many rows", func(a *roles.DecisionOwners) { a.Owners = make([]roles.OwnerRow, 11) }, "owners"},
		{
			"rendered section too long",
			func(a *roles.DecisionOwners) {
				for i := range 2 {
					full := strings.Repeat("界", 120)
					a.Owners = append(a.Owners, roles.OwnerRow{
						Question: fmt.Sprint(i) + strings.Repeat("界", 119),
						Owner:    full,
						Route:    full,
						Agree:    full,
						Varies:   full,
					})
				}
			},
			"owners",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			a := decodeOwnership[roles.DecisionOwners](t, ownerExample)
			test.mutate(&a)
			_, err := a.PlanSection()
			requireOwnershipError(t, err, test.path)
		})
	}
	requireOwnershipError(t, mechanical.Validate(false), "change")
}

func TestOwnershipAuthorRepairs(t *testing.T) {
	a := decodeOwnership[roles.AuthorOwnership](t, strings.TrimSuffix(ownerExample, "}")+`,"repairs":[`+repairExample+`]}`)
	const heading = "Done when"
	if err := a.Validate(true, heading); err != nil {
		t.Fatal(err)
	}
	a.Repairs[0].Definition = ""
	requireOwnershipError(t, a.Validate(true, heading), "repairs[0].definition")
	a.Repairs = make([]roles.OwnershipRepair, 11)
	requireOwnershipError(t, a.Validate(true, heading), "repairs")
	a.Repairs = nil
	requireOwnershipError(t, a.Validate(true, heading), "repairs")
	a.Repairs = []roles.OwnershipRepair{}
	if err := a.Validate(true, heading); err != nil {
		t.Fatal(err)
	}
	a.DecisionOwners = roles.DecisionOwners{}
	requireOwnershipError(t, a.Validate(false, heading), "repairs")
	a.Repairs = nil
	if err := a.Validate(false, heading); err != nil {
		t.Fatal(err)
	}
}

func TestOwnershipRepairTask(t *testing.T) {
	// Reject a draft whose intake section loses callers or the retirement
	// search, since an intake match may keep only that section.
	r := decodeOwnership[roles.OwnershipRepair](t, repairExample)
	r.Callers = append(r.Callers, roles.RepairCaller{Path: "resume/run.go", Name: "Retry"})
	r.Retire = append(r.Retire, roles.RepairRetirement{Path: "retry/write.go", Literal: "resolve(`disk`)"})
	const heading = "Acceptance criteria"
	title, body, err := r.Task(heading)
	if err != nil || title != "Unify Which disk receives the write?" {
		t.Fatalf("title = %q, error = %v", title, err)
	}
	criteria, ok := issues.Section(body, heading)
	if !ok || issues.HasSection(body, "Done when") {
		t.Fatalf("missing target acceptance section in %s", body)
	}
	for _, want := range []string{
		"`install/write.go` — `Write`, `resume/run.go` — `Retry` use `storage/bind.go`.",
		r.Preserve,
		"`func Bind(` once in `storage/bind.go` and zero occurrences",
		"`func resolveAgain(` (source: `install/write.go`), " + field.CodeSpan(r.Retire[1].Literal) + " (source: `retry/write.go`)",
	} {
		if !strings.Contains(criteria, want) {
			t.Errorf("acceptance criteria %q lack %q", criteria, want)
		}
	}
	r.Question = strings.Repeat("界", field.LineCap)
	title, body, err = r.Task(heading)
	if err != nil || !utf8.ValidString(title) || utf8.RuneCountInString(title) != field.LineCap || !strings.Contains(body, r.Question) {
		t.Fatalf("title clipping lost the full question or cut a rune: title = %q, body = %q, error = %v", title, body, err)
	}
}

func TestOwnershipRepairRejectsInvalidEvidence(t *testing.T) {
	// Reject path traversal and globbing, as well as evidence that cannot
	// distinguish the new definition or be filed as a complete draft.
	tests := []struct {
		name   string
		mutate func(*roles.OwnershipRepair)
		path   string
	}{
		{"blank question", func(r *roles.OwnershipRepair) { r.Question = " " }, "repair.question"},
		{"blank compatibility", func(r *roles.OwnershipRepair) { r.Compatibility = "" }, "repair.compatibility"},
		{"multiline preserve", func(r *roles.OwnershipRepair) { r.Preserve = "retry\nresume" }, "repair.preserve"},
		{"absolute owner", func(r *roles.OwnershipRepair) { r.OwnerPath = "/storage/bind.go" }, "repair.owner_path"},
		{"retirement traversal", func(r *roles.OwnershipRepair) { r.Retire[0].Path = "install/../write.go" }, "repair.retire[0].path"},
		{"caller glob", func(r *roles.OwnershipRepair) { r.Callers[0].Path = "install/*.go" }, "repair.callers[0].path"},
		{"empty caller name", func(r *roles.OwnershipRepair) { r.Callers[0].Name = "" }, "repair.callers[0].name"},
		{"missing callers", func(r *roles.OwnershipRepair) { r.Callers = nil }, "repair.callers"},
		{"too many callers", func(r *roles.OwnershipRepair) { r.Callers = make([]roles.RepairCaller, 51) }, "repair.callers"},
		{"missing retirements", func(r *roles.OwnershipRepair) { r.Retire = nil }, "repair.retire"},
		{"too many retirements", func(r *roles.OwnershipRepair) { r.Retire = make([]roles.RepairRetirement, 11) }, "repair.retire"},
		{"blank literal", func(r *roles.OwnershipRepair) { r.Retire[0].Literal = " " }, "repair.retire[0].literal"},
		{"same definition", func(r *roles.OwnershipRepair) { r.Retire[0].Literal = r.Definition }, "repair.retire[0].literal"},
		{"repeated retirement", func(r *roles.OwnershipRepair) { r.Retire = append(r.Retire, r.Retire[0]) }, "repair.retire[1]"},
		{"repeated caller pair", func(r *roles.OwnershipRepair) { r.Callers = append(r.Callers, r.Callers[0]) }, "repair.callers[1]"},
		{
			"rendered task too long",
			func(r *roles.OwnershipRepair) {
				for i := range 20 {
					r.Callers = append(r.Callers, roles.RepairCaller{Path: "install/write.go", Name: fmt.Sprintf("%03d%s", i, strings.Repeat("x", 117))})
				}
			},
			"repair",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			r := decodeOwnership[roles.OwnershipRepair](t, repairExample)
			test.mutate(&r)
			_, _, err := r.Task("Done when")
			requireOwnershipError(t, err, test.path)
		})
	}
}

func ownershipClass(path string) spread.Class {
	return spread.Classify(strings.HasSuffix(path, ".go"), strings.HasSuffix(path, "_test.go"), strings.HasPrefix(path, "docs/"))
}

func TestOwnershipReviewDisposition(t *testing.T) {
	// Reject per-role counts or per-caller counts that charge the same
	// production file several times and include overlapping test/doc paths.
	r := decodeOwnership[roles.OwnershipRepair](t, repairExample)
	r.Callers = append(r.Callers,
		roles.RepairCaller{Path: r.OwnerPath, Name: "Retry"},
		roles.RepairCaller{Path: "install/write.go", Name: "Resume"},
		roles.RepairCaller{Path: "boot/install.go", Name: "Install"},
		roles.RepairCaller{Path: "boot/install_test.go", Name: "TestInstall"},
		roles.RepairCaller{Path: "docs/example.go", Name: "Example"},
	)
	judgment := roles.ReviewOwnership{Relation: "duplicate", Risk: "latent", Decision: "consolidate", Repair: &r}
	const heading = "Done when"
	if err := judgment.Validate(heading, ownershipClass); err != nil {
		t.Fatal(err)
	}
	judgment.Decision = "issue"
	requireOwnershipError(t, judgment.Validate(heading, ownershipClass), "decision")
	r.Retire = append(r.Retire, roles.RepairRetirement{Path: "boot/legacy.go", Literal: "func locateAgain("})
	if err := judgment.Validate(heading, ownershipClass); err != nil {
		t.Fatal(err)
	}
	judgment.Decision = "consolidate"
	requireOwnershipError(t, judgment.Validate(heading, ownershipClass), "decision")
}

func TestOwnershipReviewAgreement(t *testing.T) {
	leave := decodeOwnership[roles.ReviewOwnership](t, `{"relation":"duplicate","risk":"latent","decision":"leave","agreement":{"path":"storage/bind_test.go","line":23},"repair":null}`)
	const heading = "Done when"
	if err := leave.Validate(heading, ownershipClass); err != nil {
		t.Fatal(err)
	}
	without := leave
	without.Agreement = nil
	requireOwnershipError(t, without.Validate(heading, ownershipClass), "agreement")
	without.Relation, without.Risk = "similar", "present"
	if err := without.Validate(heading, ownershipClass); err != nil {
		t.Fatal(err)
	}
	without.Agreement = leave.Agreement
	requireOwnershipError(t, without.Validate(heading, ownershipClass), "agreement")
	badLocation := leave
	badLocation.Agreement = &roles.Location{Path: "../outside.go", Line: 23}
	requireOwnershipError(t, badLocation.Validate(heading, ownershipClass), "agreement")
	badLocation.Agreement = &roles.Location{Path: "storage/bind_test.go", Line: 0}
	requireOwnershipError(t, badLocation.Validate(heading, ownershipClass), "agreement")
	leave.Risk = "present"
	requireOwnershipError(t, leave.Validate(heading, ownershipClass), "decision")
	leave.Risk = "latent"
	r := decodeOwnership[roles.OwnershipRepair](t, repairExample)
	leave.Repair = &r
	requireOwnershipError(t, leave.Validate(heading, ownershipClass), "repair")
	leave.Decision = "consolidate"
	requireOwnershipError(t, leave.Validate(heading, ownershipClass), "agreement")
	leave.Repair = nil
	requireOwnershipError(t, leave.Validate(heading, ownershipClass), "repair")
}
