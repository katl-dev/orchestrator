package control

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/implement"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
	rolefiles "github.com/katl-dev/orchestrator/kindling/roles"
	"github.com/katl-dev/orchestrator/roles"
)

func behaviourOwners(owner string) roles.DecisionOwners {
	return roles.DecisionOwners{
		Change: new(roles.BehaviourChange),
		Owners: []roles.OwnerRow{{
			Question: "How often may a caller retry?",
			Owner:    owner,
			Route:    "send -> limit",
			Agree:    "resume",
			Varies:   "the delay between tries",
		}},
	}
}

const ownersSection = "## Decisions and owners\n- How often may a caller retry? Owner: limit.go limit. Route: send -> limit. Agree: resume. May vary: the delay between tries."

// retryRepair is small enough to finish in the change that reports it.
func retryRepair() roles.OwnershipRepair {
	return roles.OwnershipRepair{
		Question:      "How often may a caller retry?",
		OwnerPath:     "limit.go",
		Definition:    "func limit(",
		Retire:        []roles.RepairRetirement{{Path: "send.go", Literal: "func sendLimit("}},
		Callers:       []roles.RepairCaller{{Path: "send.go", Name: "send"}},
		Preserve:      "A send is tried eight times.",
		Compatibility: "none",
	}
}

// deadlineRepair spans four production paths, so it is left for filing.
func deadlineRepair() roles.OwnershipRepair {
	return roles.OwnershipRepair{
		Question:      "When does a request expire?",
		OwnerPath:     "deadline.go",
		Definition:    "func deadline(",
		Retire:        []roles.RepairRetirement{{Path: "one.go", Literal: "func oneDeadline("}, {Path: "two.go", Literal: "func twoDeadline("}},
		Callers:       []roles.RepairCaller{{Path: "one.go", Name: "one"}, {Path: "three.go", Name: "three"}},
		Preserve:      "A request expires after a minute.",
		Compatibility: "none",
	}
}

const (
	oldSend = "package a\n\nfunc sendLimit() int { return 8 }\n\nfunc send() int { return sendLimit() }\n"
	// Shell commands that add the owner alone, and that finish the repair.
	addLimit = `printf 'package a\n\nfunc limit() int { return 8 }\n' > limit.go`
	unify    = `printf 'package a\n\nfunc send() int { return limit() }\n' > send.go` + "\n" + addLimit
)

func reporting(owners roles.DecisionOwners, repairs ...roles.OwnershipRepair) roles.AuthorOwnership {
	return roles.AuthorOwnership{DecisionOwners: owners, Repairs: append([]roles.OwnershipRepair{}, repairs...)}
}

func authorResult(t *testing.T, account roles.AuthorOwnership) string {
	t.Helper()
	return templated(t, author.ImplementerResult{AuthorOwnership: account, Status: ledger.OutcomeDone, Summary: "Share the limit.", CommitSubject: "Share the limit"})
}

func mechanicalResult(t *testing.T, account roles.AuthorOwnership) string {
	t.Helper()
	return marshal(t, map[string]any{"status": "done", "change": account.Change, "owners": account.Owners, "repairs": account.Repairs})
}

// ownershipFixture holds the competing implementations on the default branch.
func ownershipFixture(t *testing.T, results []string, scripts ...string) (*fixture, *scriptedReviewer) {
	t.Helper()
	f, h := replanFixture(t, results, scripts...)
	f.s.config().Architecture = config.Architecture{
		Code:     []string{"**/*.go"},
		Tests:    []string{"**/*_test.go"},
		Comments: []string{"//"},
		MinAdded: 1,
	}
	f.s.config().Roles[config.RoleResolver] = config.RoleSpec{Profiles: []string{"two/c/low"}}
	f.s.config().Roles[config.RoleFixer] = config.RoleSpec{Profiles: []string{"two/d/low"}}
	f.repo.Commit("main", map[string]string{
		"send.go":     oldSend,
		"deadline.go": "package a\n\nfunc deadline() int { return 60 }\n",
		"one.go":      "package a\n\nfunc oneDeadline() int { return 60 }\n\nfunc one() int { return oneDeadline() }\n",
		"two.go":      "package a\n\nfunc twoDeadline() int { return 60 }\n",
		"three.go":    "package a\n\nfunc three() int { return 60 }\n",
	}, "competing owners")
	return f, h
}

func (f *fixture) observed() observe.Observation {
	f.t.Helper()
	o, err := f.s.reader.Read(f.t.Context(), 7)
	if err != nil {
		f.t.Fatal(err)
	}
	return o
}

// deliveredAccount reads the account in force from the stored ledger.
func (f *fixture) deliveredAccount() *ledger.OwnershipAccount {
	f.t.Helper()
	f.reopenStore()
	return f.document().Ledger.Ownership(f.issueBranchHead())
}

func requireRepairs(t *testing.T, account *ledger.OwnershipAccount, want ...string) {
	t.Helper()
	if account == nil {
		t.Fatal("no account in force")
	}
	var got []string
	for _, r := range account.Repairs {
		got = append(got, r.Question+" "+string(r.Observed.Status)+" "+r.Observed.SourceRevision)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("repairs = %q, want %q", got, want)
	}
}

func requireRefusal(t *testing.T, h *scriptedReviewer, launch int, want string) {
	t.Helper()
	if len(h.specs) <= launch || !strings.Contains(h.specs[launch].Brief, want) {
		t.Fatalf("launch %d does not repair a result refused for %q, of %d launches", launch+1, want, len(h.specs))
	}
}

// Reject a plan without an account, one that duplicates the section or keeps
// it only as text, and a second planner attempt in place of the repair turn.
func TestPlanCarriesDecisionOwners(t *testing.T) {
	const approach = "Extend the limit."
	plan := func(text string, owners roles.DecisionOwners) string {
		return marshal(t, plannerResult{DecisionOwners: owners, Status: "plan", Plan: text})
	}
	behaviour := behaviourOwners("limit.go limit")
	need := plannerSplitNeed()
	oversize := behaviourOwners("limit.go limit")
	for i := range 6 {
		oversize.Owners = append(oversize.Owners, roles.OwnerRow{
			Question: fmt.Sprintf("What does caller %d keep?", i),
			Owner:    strings.Repeat("x", 110),
			Route:    strings.Repeat("y", 110),
			Agree:    "none",
			Varies:   "none",
		})
	}
	for _, tc := range []struct {
		name    string
		results []string
		refusal string
		want    string
	}{
		{"behaviour", []string{plan(approach, behaviour)}, "", approach + "\n\n" + ownersSection},
		{"mechanical", []string{plan(approach, mechanicalOwners)}, "", approach},
		{"missing", []string{plan(approach, roles.DecisionOwners{}), plan(approach, behaviour)}, "- change: ", approach + "\n\n" + ownersSection},
		{"oversized", []string{plan(approach, oversize), plan(approach, behaviour)}, "at most 1200 characters", approach + "\n\n" + ownersSection},
		{"section already written", []string{plan(approach+"\n\n"+ownersSection, behaviour), plan(approach, behaviour)}, "- plan: ", approach + "\n\n" + ownersSection},
		{"heading with a closing sequence", []string{plan(approach+"\n\n## Decisions and owners ##", behaviour), plan(approach, behaviour)}, "- plan: ", approach + "\n\n" + ownersSection},
		{"underlined heading", []string{plan(approach+"\n\nDecisions and owners\n--------------------", behaviour), plan(approach, behaviour)}, "- plan: ", approach + "\n\n" + ownersSection},
		{"open fence", []string{plan(approach+"\n\n~~~go\nfunc limit() {}", behaviour), plan(approach, behaviour)}, "close the code fence", approach + "\n\n" + ownersSection},
		{"heading inside a closed fence", []string{plan(approach+"\n\n~~~text\n## Decisions and owners ##\n~~~", behaviour)}, "", approach + "\n\n~~~text\n## Decisions and owners ##\n~~~\n\n" + ownersSection},
		{
			"account on a need",
			[]string{
				marshal(t, plannerResult{DecisionOwners: behaviour, Status: ledger.OutcomeStopped, Need: need}),
				marshal(t, plannerResult{Status: ledger.OutcomeStopped, Need: need}),
			},
			"- change: ",
			"",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, h := ownershipFixture(t, tc.results)
			o := f.observed()
			if err := runPlan(f.s, t.Context(), jobOf(o), o); err != nil {
				t.Fatal(err)
			}
			if len(h.specs) != len(tc.results) || len(f.ledger()) != 1 {
				t.Fatalf("%d launches in ledger %q, want %d in one attempt", len(h.specs), f.outcomes(), len(tc.results))
			}
			if tc.refusal != "" {
				requireRefusal(t, h, 1, tc.refusal)
			}
			f.reopenStore()
			d := f.document()
			got := d.LatestPlan()
			if tc.want == "" {
				if got != nil {
					t.Fatalf("plan = %+v, want none", got)
				}
				return
			}
			if got == nil || got.Text != tc.want || got.Owners == nil {
				t.Fatalf("plan = %+v, want text %q with its account", got, tc.want)
			}
			if posted := f.commentsOn(7, "**Kindling plan**"); len(posted) != 1 || strings.Count(posted[0], "## Decisions and owners") != strings.Count(tc.want, "## Decisions and owners") {
				t.Fatalf("published plan = %q", posted)
			}
		})
	}
}

// Reject delivering a code change without its account or with a surviving local
// retirement, and dropping or re-sourcing repair evidence when a later author
// replaces the account or a rebase rewrites the head.
func TestAuthorOwnershipAcrossDeliveries(t *testing.T) {
	behaviour := behaviourOwners("limit.go limit")
	revised := behaviourOwners("limit.go limit, bounded by the caller")
	f, h := ownershipFixture(t, []string{
		authorResult(t, roles.AuthorOwnership{}),
		authorResult(t, reporting(behaviour, retryRepair(), deadlineRepair())),
		authorResult(t, reporting(revised)),
	}, addLimit, unify, "printf '// bounded\n' >> limit.go")
	base := f.repo.Run(f.repo.Origin, "rev-parse", "main")

	if err := f.runAuthor(); err != nil {
		t.Fatal(err)
	}
	requireRefusal(t, h, 1, `changes production code ("limit.go")`)
	want := []string{
		"How often may a caller retry? passed " + base,
		"When does a request expire? failed " + base,
	}
	requireRepairs(t, f.deliveredAccount(), want...)

	f.repo.Commit("main", map[string]string{"notes.txt": "moved\n"}, "move base")
	if err := f.rebaseOwnership(); err != nil {
		t.Fatal(err)
	}
	requireRepairs(t, f.deliveredAccount(), want...)

	o := f.observed()
	if err := f.fixOwnership(o, &issue.Fix{Head: o.PR.Head.SHA}); err != nil {
		t.Fatal(err)
	}
	if len(h.specs) != 3 {
		t.Fatalf("%d launches, want no preflight or extra attempt; ledger %q", len(h.specs), f.outcomes())
	}
	for _, text := range []string{"## Decision owners in force", "send -> limit", "func oneDeadline("} {
		if !strings.Contains(h.specs[2].Brief, text) {
			t.Errorf("the fix brief lacks %q", text)
		}
	}
	account := f.deliveredAccount()
	requireRepairs(t, account, want...)
	if account.Owners[0].Owner != revised.Owners[0].Owner {
		t.Errorf("owners = %+v, want the replacement", account.Owners)
	}
}

// Reject checking repair citations only in the restored patch when a retry
// delivers a repair already completed by the failed attempt.
func TestAuthorOwnershipWithKeptWork(t *testing.T) {
	done := authorResult(t, reporting(behaviourOwners("limit.go limit"), retryRepair()))
	handover := templated(t, author.ImplementerResult{
		Status: ledger.OutcomeStopped,
		Need: ledger.Need{
			Kind:    ledger.NeedHandover,
			Summary: "Check still fails",
			What:    "Finished replacing the send limit",
			Why:     "The ready file is missing",
			State:   "The limit is shared",
			Suggest: "retry",
		},
	})
	f, h := ownershipFixture(t, []string{done, handover, done}, unify, "", "test -f limit.go && touch ready")
	f.s.config().Limits.Rounds = 1
	f.s.config().Commands.Check = []string{"bash", "-ec", "test -f ready"}
	base := f.repo.Run(f.repo.Origin, "rev-parse", "main")
	if err := f.runAuthor(); err != nil {
		t.Fatal(err)
	}
	if a := f.lastAttempt(config.RoleImplementer); a.Outcome != ledger.OutcomeChecksFailed || a.Head != "" {
		t.Fatalf("first attempt = %+v, want a failed check before delivery", a)
	}
	f.reopenStore()
	if err := f.runAuthor(); err != nil {
		t.Fatal(err)
	}
	if len(h.specs) != 3 || !strings.Contains(h.specs[2].Brief, "work is applied to /work, uncommitted") {
		t.Fatalf("%d launches, want the retry to deliver the kept work in one turn, ledger %q", len(h.specs), f.outcomes())
	}
	requireRepairs(t, f.deliveredAccount(), "How often may a caller retry? passed "+base)
}

// Reject a check that accepts a claimed small repair whose old definition or
// owner is wrong, or trusts a citation the source lacks.
func TestAuthorRepairIsCheckedInTheTree(t *testing.T) {
	uncited, absentCaller := retryRepair(), retryRepair()
	uncited.Retire[0].Literal = "func neverThere("
	absentCaller.Callers[0].Path = "missing.go"
	behaviour := behaviourOwners("limit.go limit")
	for _, tc := range []struct {
		name, script, refusal string
		repair                roles.OwnershipRepair
		next                  string
	}{
		{"surviving retirement", addLimit, `still holds "func sendLimit(", 1 at send.go:3`, retryRepair(), unify},
		{"missing owner", unify + "\nmv limit.go other.go", `"limit.go"; found 1 at other.go:3`, retryRepair(), "mv other.go limit.go"},
		{"uncited source", unify, `repairs[0].retire[0]: "send.go" does not hold "func neverThere("`, uncited, ""},
		{"absent caller", unify, `repairs[0].callers[0]: "missing.go" does not exist`, absentCaller, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, h := ownershipFixture(t, []string{
				authorResult(t, reporting(behaviour, tc.repair)),
				authorResult(t, reporting(behaviour, retryRepair())),
			}, tc.script, tc.next)
			if err := f.runAuthor(); err != nil {
				t.Fatal(err)
			}
			if a := f.lastAttempt(config.RoleImplementer); a.Outcome != ledger.OutcomeDone || a.Ownership == nil || len(a.Ownership.Repairs) != 1 {
				t.Fatalf("attempt ended %s: %s, account %+v", a.Outcome, a.Detail, a.Ownership)
			}
			if len(h.specs) != 2 {
				t.Fatalf("%d launches, want one repair turn", len(h.specs))
			}
			requireRefusal(t, h, 1, tc.refusal)
		})
	}
}

// Reject blocking a new caller of the existing owner until its larger repair
// lands, or dropping the evidence of the larger repair when the change ships.
func TestAuthorCanDeferLargeOwnershipRepair(t *testing.T) {
	repair := deadlineRepair()
	owners := roles.DecisionOwners{
		Change: new(roles.BehaviourChange),
		Owners: []roles.OwnerRow{{
			Question: repair.Question,
			Owner:    "deadline.go deadline",
			Route:    "newRequest -> deadline",
			Agree:    "one, three",
			Varies:   "when the request starts",
		}},
	}
	f, h := ownershipFixture(t, []string{authorResult(t, reporting(owners, repair))},
		"printf 'package a\n\nfunc newRequest() int { return deadline() }\n' > request.go")
	base := f.repo.Run(f.repo.Origin, "rev-parse", "main")
	if err := f.runAuthor(); err != nil {
		t.Fatal(err)
	}
	account := f.deliveredAccount()
	requireRepairs(t, account, "When does a request expire? failed "+base)
	matches := account.Repairs[0].Observed.Matches
	if len(h.specs) != 1 || matches["func deadline("].Count != 1 || matches["func oneDeadline("].Count != 1 {
		t.Fatalf("%d launches, matches %+v, want delivery using the existing owner with retirement still deferred", len(h.specs), matches)
	}
	if text := f.repo.Run(f.repo.Origin, "show", f.issueBranchHead()+":request.go"); !strings.Contains(text, "return deadline()") {
		t.Fatalf("the new caller did not use the owner: %s", text)
	}
}

// Reject checking only the tree the author left, when the configured fix
// command brings the retired definition back.
func TestRepairIsCheckedAfterFixCommands(t *testing.T) {
	result := authorResult(t, reporting(behaviourOwners("limit.go limit"), retryRepair()))
	f, h := ownershipFixture(t, []string{result, result}, unify, "rm restore old.go")
	f.repo.Commit("main", map[string]string{"restore": ""}, "restore the old definition")
	f.s.config().Limits.Rounds = 1
	f.s.config().Commands.Fix = [][]string{{"bash", "-ec", "if [ -e restore ]; then printf 'func sendLimit() {}\n' > old.go; else rm -f old.go; fi"}}
	if err := f.runAuthor(); err != nil {
		t.Fatal(err)
	}
	requireRefusal(t, h, 1, `still holds "func sendLimit(", 1 at old.go:1`)
	if a := f.lastAttempt(config.RoleImplementer); a.Outcome != ledger.OutcomeDone || a.FixRounds == nil || *a.FixRounds != 0 {
		t.Fatalf("final attempt = %+v, want a successful result repair at the round limit", a)
	}
}

// Reject consuming the rebase fixer's only ordinary round when a fix command
// invalidates the result after the author has retired the old definition.
func TestRebaseFixerGetsOwnershipRepairAtRoundLimit(t *testing.T) {
	account := reporting(behaviourOwners("limit.go limit"), retryRepair())
	f, h := ownershipFixture(t, []string{
		authorResult(t, account),
		mechanicalResult(t, account),
		mechanicalResult(t, account),
	}, unify, "touch ready", "rm old.go")
	base := f.repo.Run(f.repo.Origin, "rev-parse", "main")
	if err := f.runAuthor(); err != nil {
		t.Fatal(err)
	}
	f.repo.Commit("main", map[string]string{".gitignore": ".restored\n"}, "move base")
	f.s.config().Commands.Check = []string{"bash", "-ec", "test -f ready"}
	f.s.config().Commands.Fix = [][]string{{
		"bash",
		"-ec",
		`
if [ -f ready ] && [ ! -f .restored ]; then
  touch .restored
  printf 'func sendLimit() {}\n' > old.go
fi`,
	}}
	if err := f.rebaseOwnership(); err != nil {
		t.Fatal(err)
	}
	requireRefusal(t, h, 2, `still holds "func sendLimit(", 1 at old.go:1`)
	if a := f.lastAttempt(config.RoleFixer); a.Outcome != ledger.OutcomeDone || a.Rounds != 2 ||
		a.FixRounds == nil || *a.FixRounds != 0 {
		t.Fatalf("fixer = %+v, want a successful result repair after one ordinary round", a)
	}
	requireRepairs(t, f.deliveredAccount(), "How often may a caller retry? passed "+base)
}

// Reject forgetting source-checked repairs when a replacement result omits
// them after either a project check failure or an ownership refusal.
func TestOwnershipEvidenceSurvivesInnerRounds(t *testing.T) {
	behaviour := behaviourOwners("limit.go limit")
	revised := behaviourOwners("limit.go limit, bounded by the caller")
	t.Run("deferred before check failure", func(t *testing.T) {
		f, h := ownershipFixture(t, []string{
			authorResult(t, reporting(behaviour, deadlineRepair())),
			authorResult(t, reporting(revised)),
		}, addLimit, "touch ready")
		base := f.repo.Run(f.repo.Origin, "rev-parse", "main")
		f.s.config().Limits.Rounds = 2
		f.s.config().Commands.Check = []string{"bash", "-ec", "test -f ready || { echo missing ready; exit 1; }"}
		if err := f.runAuthor(); err != nil {
			t.Fatal(err)
		}
		requireRefusal(t, h, 1, "missing ready")
		account := f.deliveredAccount()
		requireRepairs(t, account, "When does a request expire? failed "+base)
		if account.Owners[0] != revised.Owners[0] {
			t.Fatalf("owners = %+v, want the replacement", account.Owners)
		}
	})
	for _, tc := range []struct {
		name string
		edit string
	}{
		{"local remains after refusal", ""},
		{"local completed after refusal", unify},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, h := ownershipFixture(t, []string{
				authorResult(t, reporting(behaviour, retryRepair())),
				authorResult(t, reporting(revised)),
			}, addLimit, tc.edit)
			base := f.repo.Run(f.repo.Origin, "rev-parse", "main")
			if err := f.runAuthor(); err != nil {
				t.Fatal(err)
			}
			requireRefusal(t, h, 1, `still holds "func sendLimit("`)
			if tc.edit == "" {
				if a := f.lastAttempt(config.RoleImplementer); a.Outcome != ledger.OutcomeChecksFailed || !strings.Contains(a.Detail, "earlier repair") {
					t.Fatalf("attempt ended %s: %s, want refusal for the omitted retirement", a.Outcome, a.Detail)
				}
				return
			}
			requireRepairs(t, f.deliveredAccount(), "How often may a caller retry? passed "+base)
		})
	}
}

// Reject a resolver or fixer that delivers without the account, reduces it to a
// mechanical claim, or loses what the resolver reported in the same rebase.
func TestRebaseRolesReplaceOwnership(t *testing.T) {
	behaviour := behaviourOwners("limit.go limit")
	resolved := reporting(behaviourOwners("limit.go limit, as resolved"), retryRepair(), deadlineRepair())
	f, h := ownershipFixture(t, []string{
		authorResult(t, reporting(behaviour, retryRepair())),
		mechanicalResult(t, roles.AuthorOwnership{}),
		mechanicalResult(t, resolved),
		mechanicalResult(t, mechanicalAccount),
		mechanicalResult(t, reporting(behaviour)),
	}, unify+"\nprintf 'pull request\n' > a.txt", "printf 'resolved\n' > a.txt", "", "printf 'repair\n' > repair.txt", "")
	if err := f.runAuthor(); err != nil {
		t.Fatal(err)
	}
	base := f.repo.Run(f.repo.Origin, "rev-parse", "main")
	f.repo.Commit("main", map[string]string{"a.txt": "main\n", ".gitignore": ".checked\n"}, "move base")
	f.s.config().Commands.Check = []string{"bash", "-ec", "if [ ! -e .checked ]; then : > .checked; exit 1; fi"}
	if err := f.rebaseOwnership(); err != nil {
		t.Fatal(err)
	}
	if len(h.specs) != 5 {
		t.Fatalf("%d launches, ledger %q", len(h.specs), f.outcomes())
	}
	requireRefusal(t, h, 2, "changes production code")
	requireRefusal(t, h, 4, "whose account in the brief is behaviour")
	if !strings.Contains(h.specs[1].Brief, "Decision owners in force") || !strings.Contains(h.specs[3].Brief, "limit.go limit, as resolved") {
		t.Error("a mechanical role was not shown the account it replaces")
	}
	account := f.deliveredAccount()
	resolver := f.lastAttempt(config.RoleResolver)
	if resolver.Ownership == nil || len(resolver.Ownership.Repairs) != 2 {
		t.Fatalf("resolver did not record both repairs: %+v", resolver.Ownership)
	}
	source := resolver.Ownership.Repairs[1].Observed.SourceRevision
	requireRepairs(t, account,
		"How often may a caller retry? passed "+base,
		"When does a request expire? failed "+source)
	if account.Owners[0].Owner != "limit.go limit" {
		t.Errorf("owners = %+v, want the fixer's", account.Owners)
	}
}

// Reject pushing the resolver's stale passing observation when a configured
// fix command restores a retirement. A failed fixer must leave the committed
// resolution intact.
func TestResolvedOwnershipAfterCheckCommands(t *testing.T) {
	for _, success := range []bool{true, false} {
		t.Run(fmt.Sprintf("fixer succeeds=%t", success), func(t *testing.T) {
			owners := behaviourOwners("limit.go limit")
			resolved := reporting(owners, retryRepair())
			revised := reporting(behaviourOwners("limit.go limit, checked again"), deadlineRepair())
			var fixer, edit string
			if success {
				fixer = mechanicalResult(t, revised)
				edit = "rm old.go"
			} else {
				fixer = marshal(t, map[string]any{
					"status": "stopped",
					"need": ledger.Need{
						Kind:    ledger.NeedDesign,
						Summary: "Choose",
						What:    "The choice",
						Why:     "It is open",
					},
				})
			}
			f, h := ownershipFixture(t, []string{
				authorResult(t, resolved),
				mechanicalResult(t, resolved),
				fixer,
			}, unify+"\nprintf 'pull request\n' > a.txt", "printf 'resolved\n' > a.txt", edit)
			base := f.repo.Run(f.repo.Origin, "rev-parse", "main")
			if err := f.runAuthor(); err != nil {
				t.Fatal(err)
			}
			f.repo.Commit("main", map[string]string{"a.txt": "main\n", ".gitignore": ".checked\n"}, "move base")
			f.s.config().Commands.Fix = [][]string{{
				"bash",
				"-ec",
				`
if [ ! -f .checked ]; then
  touch .checked
  printf 'func sendLimit() {}\n' > old.go
else
  rm -f old.go
fi`,
			}}
			if err := f.rebaseOwnership(); err != nil {
				t.Fatal(err)
			}
			requireRefusal(t, h, 2, `still holds "func sendLimit(", 1 at old.go:1`)
			head := f.issueBranchHead()
			if files := f.repo.Run(f.repo.Origin, "ls-tree", "--name-only", head, "old.go"); files != "" {
				t.Fatalf("published a retired definition: %q", files)
			}
			account := f.deliveredAccount()
			if !success {
				requireRepairs(t, account, "How often may a caller retry? passed "+base)
				return
			}
			fixed := f.lastAttempt(config.RoleFixer)
			if fixed.Outcome != ledger.OutcomeDone || fixed.Ownership == nil || account == nil ||
				!slices.Equal(account.Owners, revised.Owners) || len(account.Repairs) != 2 ||
				account.Repairs[0].Question != deadlineRepair().Question ||
				account.Repairs[1].Observed.SourceRevision != base {
				t.Fatalf("fixer = %+v, delivered account = %+v", fixed, account)
			}
		})
	}
}

// Reject losing a successful fixer's corrected account when the check passes
// and the fixer leaves the worktree as it found it.
func TestRebaseOwnershipFromFixerWithoutEdits(t *testing.T) {
	owners := behaviourOwners("limit.go limit")
	resolved := reporting(owners, retryRepair())
	revised := reporting(behaviourOwners("limit.go limit, after rebase"), deadlineRepair())
	f, h := ownershipFixture(t, []string{
		authorResult(t, resolved),
		mechanicalResult(t, resolved),
		mechanicalResult(t, revised),
	}, unify+"\nprintf 'pull request\n' > a.txt", "printf 'resolved\n' > a.txt", "")
	if err := f.runAuthor(); err != nil {
		t.Fatal(err)
	}
	f.repo.Commit("main", map[string]string{"a.txt": "main\n"}, "move base")
	f.s.config().Commands.Check = []string{"bash", "-ec", "if [ ! -e checked.txt ]; then printf 'checked\n' > checked.txt; exit 1; fi"}
	if err := f.rebaseOwnership(); err != nil {
		t.Fatal(err)
	}
	account := f.deliveredAccount()
	fixer := f.lastAttempt(config.RoleFixer)
	if len(h.specs) != 3 || fixer.Outcome != ledger.OutcomeDone || fixer.Head != "" ||
		account == nil || !slices.Equal(account.Owners, revised.Owners) ||
		len(account.Repairs) != 2 || account.Repairs[0].Question != deadlineRepair().Question {
		t.Fatalf("fixer ended %s at %q, delivered account %+v, launches %d", fixer.Outcome, fixer.Head, account, len(h.specs))
	}
	resolver := f.lastAttempt(config.RoleResolver)
	if head := f.issueBranchHead(); resolver.Head != head || f.repo.Run(f.repo.Origin, "show", head+":checked.txt") != "checked" {
		t.Fatalf("resolver head %q, branch %q, want the check's edit on the resolver's delivery", resolver.Head, head)
	}
}

// Reject looking for every resolver citation in one input commit when the
// replayed starting tree combines the two inputs.
func TestResolverOwnershipUsesReplayedSource(t *testing.T) {
	owners := behaviourOwners("send.go send")
	repair := retryRepair()
	repair.OwnerPath, repair.Definition = "send.go", "func send("
	repair.Retire = []roles.RepairRetirement{
		{Path: "from-pr.go", Literal: "func pullRequest("},
		{Path: "from-main.go", Literal: "func defaultBranch("},
	}
	f, _ := ownershipFixture(t, []string{
		authorResult(t, reporting(owners)),
		mechanicalResult(t, reporting(owners, repair)),
	}, "printf 'pull request\n' > a.txt\nprintf 'package a\nfunc pullRequest() {}\n' > from-pr.go",
		"printf 'resolved\n' > a.txt\nrm from-pr.go from-main.go")
	if err := f.runAuthor(); err != nil {
		t.Fatal(err)
	}
	f.repo.Commit("main", map[string]string{"a.txt": "main\n", "from-main.go": "package a\nfunc defaultBranch() {}\n"}, "move base")
	if err := f.rebaseOwnership(); err != nil {
		t.Fatal(err)
	}
	account := f.deliveredAccount()
	if account == nil || len(account.Repairs) != 1 {
		t.Fatalf("resolver did not deliver the repair: ledger %q, account %+v", f.outcomes(), account)
	}
	observation := account.Repairs[0].Observed
	if observation.Status != "passed" || len(observation.Source) != 2 ||
		observation.Source[0].Matches.Count != 1 || observation.Source[1].Matches.Count != 1 {
		t.Fatalf("repair verification = %+v, want both citations checked on the replay", observation)
	}
}

// Reject requiring a repair in an ordinary fix or a replacement plan after
// the author removes its entire diff and keeps the independent change.
func TestAuthorWithdrawsPublishedRepair(t *testing.T) {
	owners := behaviourOwners("limit.go limit")
	revised := behaviourOwners("send.go sendLimit")
	for _, route := range []string{"ordinary fix", "replacement plan"} {
		t.Run(route, func(t *testing.T) {
			f, h := ownershipFixture(t, []string{
				authorResult(t, reporting(owners, retryRepair())),
				authorResult(t, reporting(revised)),
			}, sendWithRepair, sendWithoutRepair)
			if err := f.runAuthor(); err != nil {
				t.Fatal(err)
			}
			o := f.observed()
			var fix *issue.Fix
			if route == "ordinary fix" {
				fix = &issue.Fix{
					Head: o.PR.Head.SHA,
					Review: &issue.Review{
						Head:    o.PR.Head.SHA,
						Verdict: "changes",
						Summary: "Take the send limit repair out of scope.",
					},
				}
			} else {
				o.Replan = &ledger.Attempt{}
				o.Plan = &issue.Plan{Started: time.Now(), Text: "Keep the behaviour change to send only."}
			}
			if err := f.fixOwnership(o, fix); err != nil {
				t.Fatal(err)
			}
			if len(h.specs) != 2 {
				t.Fatalf("%d launches, want the withdrawal delivered in one turn, ledger %q", len(h.specs), f.outcomes())
			}
			requireRepairs(t, f.deliveredAccount())
			if head := f.issueBranchHead(); head == o.PR.Head.SHA ||
				f.repo.Run(f.repo.Origin, "ls-tree", "--name-only", head, "limit.go") != "" ||
				!strings.Contains(f.repo.Run(f.repo.Origin, "show", head+":send.go"), "return sendLimit() + 1") {
				t.Fatalf("published head %s did not remove the repair and keep the independent edit", head)
			}
		})
	}
}

var (
	sendWithRepair    = unify + "\nsed -i 's/return limit()/return limit() + 1/' send.go"
	sendWithoutRepair = "rm limit.go\ncat > send.go <<'EOF'\n" + strings.Replace(oldSend, "return sendLimit()", "return sendLimit() + 1", 1) + "EOF"
)

// Reject treating an earlier round's repair as mandatory after the author
// restores its original decisions while keeping the change to the same caller.
func TestAuthorWithdrawsRepairDuringChecks(t *testing.T) {
	for _, tc := range []struct {
		name, script string
		partial      bool
	}{
		{name: "full withdrawal", script: sendWithoutRepair},
		{name: "new owner survives", script: sendWithoutRepair + "\n" + addLimit, partial: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			revised := authorResult(t, reporting(behaviourOwners("send.go sendLimit")))
			f, h := ownershipFixture(t, []string{
				authorResult(t, reporting(behaviourOwners("limit.go limit"), retryRepair())),
				revised,
				revised,
			}, sendWithRepair, tc.script, "rm limit.go")
			f.s.config().Limits.Rounds = 2
			f.s.config().Commands.Check = []string{"bash", "-ec", "test ! -e limit.go || { echo undo the limit repair; exit 1; }"}
			if err := f.runAuthor(); err != nil {
				t.Fatal(err)
			}
			requireRefusal(t, h, 1, "undo the limit repair")
			launches := 2
			if tc.partial {
				requireRefusal(t, h, 2, `earlier repair "How often may a caller retry?", missing from repairs`)
				launches++
			}
			requireRepairs(t, f.deliveredAccount())
			if len(h.specs) != launches || !strings.Contains(f.repo.Run(f.repo.Origin, "show", f.issueBranchHead()+":send.go"), "return sendLimit() + 1") {
				t.Fatalf("check repair did not deliver the independent edit in %d launches", launches)
			}
		})
	}
}

// Reject exposing a merged account larger than the validator accepts on the
// next turn, while preserving previously checked evidence after the refusal.
func TestOwnershipLimitIncludesCarriedRepairs(t *testing.T) {
	var repairs []roles.OwnershipRepair
	for i := range 11 {
		repair := deadlineRepair()
		repair.Question = fmt.Sprintf("When does request %d expire?", i)
		repair.Definition = fmt.Sprintf("func deadline%d(", i)
		repairs = append(repairs, repair)
	}
	owners := behaviourOwners("limit.go limit")
	f, h := ownershipFixture(t, []string{
		authorResult(t, reporting(owners, repairs[:10]...)),
		authorResult(t, reporting(owners, repairs[10])),
		authorResult(t, reporting(owners, repairs[:10]...)),
	}, addLimit, "printf '// bounded\n' >> limit.go")
	if err := f.runAuthor(); err != nil {
		t.Fatal(err)
	}
	o := f.observed()
	if err := f.fixOwnership(o, &issue.Fix{Head: o.PR.Head.SHA}); err != nil {
		t.Fatal(err)
	}
	requireRefusal(t, h, 2, "repairs: must have at most 10 entries")
	if account := f.deliveredAccount(); account == nil || len(account.Repairs) != 10 {
		t.Fatalf("delivered account = %+v, want ten repairs", account)
	}
}

// Reject checking only additions when deciding whether an author needs an
// account. A deleted production entry point changes a caller's available route.
func TestOwnershipRequiredForProductionDeletion(t *testing.T) {
	owners := roles.DecisionOwners{
		Change: new(roles.BehaviourChange),
		Owners: []roles.OwnerRow{{
			Question: "Which entry point sends a request?",
			Owner:    "request.go request (new)",
			Route:    "request replaces send",
			Agree:    "none",
			Varies:   "none",
		}},
	}
	f, h := ownershipFixture(t, []string{
		authorResult(t, roles.AuthorOwnership{}),
		authorResult(t, reporting(owners)),
	}, "rm send.go", "printf 'package a\\n\\nfunc request() int { return 8 }\\n' > request.go")
	if err := f.runAuthor(); err != nil {
		t.Fatal(err)
	}
	requireRefusal(t, h, 1, `changes production code ("send.go")`)
	account := f.deliveredAccount()
	if account == nil || !slices.Equal(account.Owners, owners.Owners) {
		t.Fatalf("account = %+v, want the replacement entry point's owner", account)
	}
}

// Reject demanding an account where no production code changes, accepting one
// from a job that delivers no code, and clearing an account on either.
func TestOwnershipOutsideCode(t *testing.T) {
	f, h := ownershipFixture(t, []string{authorResult(t, roles.AuthorOwnership{})},
		"printf 'package a\n' > send_test.go\nprintf '// End.\n' >> three.go")
	if err := f.runAuthor(); err != nil {
		t.Fatal(err)
	}
	if a := f.lastAttempt(config.RoleImplementer); a.Outcome != ledger.OutcomeDone || a.Ownership != nil || len(h.specs) != 1 {
		t.Fatalf("attempt = %+v, want a delivery without ownership for a test and comment change", a)
	}
	stopped := templated(t, author.ImplementerResult{
		AuthorOwnership: mechanicalAccount,
		Status:          ledger.OutcomeStopped,
		Need:            ledger.Need{Kind: ledger.NeedDesign, Summary: "Choose", What: "The choice", Why: "It is open"},
	})
	if _, problems := author.DecodeImplementer(implementerTemplate(t), json.RawMessage(stopped), nil); len(problems) == 0 {
		t.Fatal("a stopped result kept an account")
	}
}

// Records written before accounts existed load, and a rewrite with none never
// hides the account before it.
func TestLegacyOwnershipRecords(t *testing.T) {
	var plan issue.Plan
	if err := json.Unmarshal([]byte(`{"started":"2026-12-03T20:00:00Z","profile":"p","text":"Do it."}`), &plan); err != nil || plan.Owners != nil || plan.Text != "Do it." {
		t.Fatalf("plan = %+v, %v", plan, err)
	}
	var legacy ledger.Attempt
	if err := json.Unmarshal([]byte(`{"role":"implementer","outcome":"done","head":"legacy"}`), &legacy); err != nil {
		t.Fatal(err)
	}
	account := &ledger.OwnershipAccount{DecisionOwners: behaviourOwners("limit.go limit")}
	author := decidetest.DoneRow(config.RoleImplementer, decidetest.WithHead("new"))
	author.Ownership = account
	l := ledger.Ledger{Attempts: []ledger.Attempt{
		legacy,
		decidetest.RebasedRow("legacy", "legacy-rebased"),
		author,
		decidetest.FixDone("new", "fixed"),
		decidetest.RebasedRow("fixed", "rebased"),
	}}
	if got := l.Ownership("legacy-rebased"); got != nil {
		t.Errorf("legacy account = %+v", got)
	}
	if got := l.Ownership("rebased"); got != account {
		t.Errorf("account = %+v, want the author's", got)
	}
	resolver := decidetest.DoneRow(config.RoleResolver, decidetest.WithFrom("maintainer"), decidetest.WithHead("resolved"))
	resolver.Ownership = account
	l.Attempts = append(l.Attempts, resolver, decidetest.RebasedRow("resolved", "rebased-resolution"))
	if got := l.Ownership("rebased-resolution"); got != account {
		t.Errorf("account = %+v, want the resolver's after an unrecorded commit", got)
	}
}

// Reject a role whose instructions or schema show a form that the result
// decoder refuses.
func TestOwnershipFormsShownToRoles(t *testing.T) {
	block := regexp.MustCompile("(?s)```json\n(.*?)```")
	for role, repairs := range map[string]bool{
		config.RolePlanner:     false,
		config.RoleImplementer: true,
		config.RoleFixer:       true,
		config.RoleResolver:    true,
	} {
		text, err := rolefiles.Files.ReadFile(role + ".md")
		if err != nil {
			t.Fatal(err)
		}
		var shown int
		for _, match := range block.FindAllSubmatch(text, -1) {
			var a roles.AuthorOwnership
			if err := json.Unmarshal(match[1], &a); err != nil || a.Change == nil {
				continue
			}
			shown++
			if repairs {
				err = a.Validate(true, issue.DoneWhenName)
			} else {
				err = a.DecisionOwners.Validate(true)
			}
			if err != nil || repairs != (len(a.Repairs) > 0) && *a.Change == roles.BehaviourChange {
				t.Errorf("%s shows %s: %v", role, match[1], err)
			}
		}
		if shown != 2 {
			t.Errorf("%s shows %d accounts, want a behaviour and a mechanical one", role, shown)
		}
	}
}

func (f *fixture) rebaseOwnership() error {
	f.repo.Fetch()
	o := f.observed()
	return runRebase(f.s, f.t.Context(), jobOf(o), o, decide.Action{})
}

func (f *fixture) fixOwnership(o observe.Observation, fix *issue.Fix) error {
	job := f.s.jobs.Implement.With(implement.Order{Fix: fix})
	return f.s.perform(job, o)(f.t.Context(), jobOf(o))
}
