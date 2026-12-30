package control

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// independenceConfig declares families that do not follow harness boundaries.
func independenceConfig() (map[string]config.Model, map[string]config.RoleSpec) {
	models := map[string]config.Model{
		"one/a": {Family: "x"}, "one/b": {Family: "y"},
		"two/c": {Family: "x"}, "two/d": {Family: "y"},
	}
	judges := config.RoleSpec{Profiles: []string{"one/a/low", "one/b/low"}}
	return models, map[string]config.RoleSpec{
		config.RoleReviewer:      judges,
		config.RoleRiskyReviewer: {Profiles: []string{"two/c/low", "two/d/low"}},
		config.RoleRechecker:     judges,
		config.RoleChecker:       {Profiles: []string{"two/c/low", "two/d/low"}},
	}
}

// judged reconciles once with a free slot and returns the job reconcile
// started and the profile it chose: that of the first agent it asked for, or,
// for a recheck that settled without one, that of its recorded attempt.
func judged(f *fixture) (kind, profile string) {
	f.t.Helper()
	asked := make(chan [2]string, 1)
	h := &judgeProbe{fixture: f, asked: asked}
	harnesses := maps.Clone(f.harnesses)
	if _, err := os.Stat(f.ca); err != nil {
		f.fakeDelivery(h)
	}
	f.useHarnesses(map[string]agent.Harness{"one": h, "two": h})
	defer f.useHarnesses(harnesses)
	f.s.setSlots(1)
	f.must()
	f.s.jobs.Wait()
	select {
	case got := <-asked:
		return got[0], got[1]
	default:
	}
	attempts := f.ledger()
	if last := attempts[len(attempts)-1]; last.Role == config.RoleRechecker {
		return "recheck", last.Profile
	}
	f.t.Fatalf("no agent was asked; ledger %q", f.outcomes())
	return "", ""
}

// judgeProbe reports which job first asked for an agent, and launches none.
type judgeProbe struct {
	agent.Harness
	fixture *fixture
	asked   chan [2]string
}

func (*judgeProbe) Capabilities() agent.Capabilities { return agent.Capabilities{Resume: true} }

func (*judgeProbe) Name() string { return "one" }

func (h *judgeProbe) Prepare(spec agent.Spec) (agent.Launch, error) {
	s := h.fixture.s
	s.mu.Lock()
	kind := s.running[7].Kind
	s.mu.Unlock()
	p := spec.Profile
	select {
	case h.asked <- [2]string{kind, p.Harness + "/" + p.Model + "/" + p.Effort}:
	default:
	}
	return agent.Launch{}, errors.New("the probe launches no agent")
}

// A clean rebase keeps the subject and title, preserves the writer's family,
// and leaves the writer unknown for a maintainer's push.
func TestCleanRebaseRecordsTheProfileItsHeadIsJudgedAgainst(t *testing.T) {
	for _, tc := range []struct {
		name, writer, reviewer string
	}{
		{"with writer", "two/c/low", "one/b/low"},
		{"no writer", "", "one/a/low"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.s.config().Models, f.s.config().Roles = independenceConfig()
			f.fakeDelivery(deliveryHarness{})
			from := f.approvedPR(write(t, "file.txt"))
			subject := f.repo.Run(f.repo.Origin, "log", "-1", "--format=%s", from)
			f.edit(func(st *ghState) {
				st.Issue.Title, st.PRTitle, st.TrackPR = "File is missing", subject, true
			})
			f.clearReviews()
			if tc.writer == "" {
				f.record()
			} else {
				f.record(doneRow(config.RoleImplementer, withProfile(tc.writer), withHead(from)))
			}
			f.repo.Commit("main", map[string]string{"base.txt": "main\n"}, "move base")

			ctx := context.Background()
			o, err := f.s.observe(ctx, 7)
			if err != nil {
				t.Fatal(err)
			}
			if err := runRebase(f.s, ctx, jobOf(o), o, action{}); err != nil {
				t.Fatal(err)
			}
			head := f.repo.Run(f.repo.Origin, "rev-parse", "refs/heads/"+issue.BranchName(7))
			if head == from {
				t.Fatal("rebase did not move the remote head")
			}
			if got := f.repo.Run(f.repo.Origin, "log", "-1", "--format=%s", head); got != subject {
				t.Errorf("rebased subject = %q, want %q", got, subject)
			}
			if got := f.state().PRTitle; got != subject {
				t.Errorf("title after rebase = %q, want %q", got, subject)
			}
			l := f.document().Ledger
			if last := l.Last(); last == nil || last.Outcome != ledger.OutcomeRebased || last.Head != head || last.From != from || last.Profile != tc.writer {
				t.Fatalf("last attempt = %+v, want rebase from %s to %s on %q", last, from, head, tc.writer)
			}
			writer := l.Writer(head)
			if tc.writer == "" && writer != nil || tc.writer != "" && (writer == nil || *writer != tc.writer) {
				t.Errorf("writer = %v, want %q", writer, tc.writer)
			}
			if row := fmt.Sprintf("| kindling | `%s` | rebased |  |  | No recorded rates | $0.00 |", tc.writer); !strings.Contains(issue.RenderLedger(l), row) {
				t.Errorf("ledger display is missing %q", row)
			}

			f.edit(func(st *ghState) { st.PR.Head.SHA = head })
			if job, profile := judged(f); job != "review" || profile != tc.reviewer {
				t.Errorf("started %s on %s, want review on %s", job, profile, tc.reviewer)
			}
		})
	}
}

// Each mark can trigger review on its own. A risky head must get an
// independent profile even if it already has an ordinary approval.
func TestRiskyHeadGetsTheRiskyChangeReviewer(t *testing.T) {
	for _, tc := range []struct {
		name, path, approval, job, profile string
		issueLabel, prLabel                bool
	}{
		{name: "path", path: "risky/x.go", job: "risky-review", profile: "two/d/low"},
		{name: "issue label", issueLabel: true, job: "risky-review", profile: "two/d/low"},
		{name: "PR label", prLabel: true, job: "risky-review", profile: "two/d/low"},
		{name: "ordinary", job: "review", profile: "one/b/low"},
		{name: "ordinary approval", approval: "ordinary", issueLabel: true, job: "risky-review", profile: "two/d/low"},
		{name: "risky approval", approval: "risky", issueLabel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.s.config().Models, f.s.config().Roles = independenceConfig()
			f.s.config().Risk = config.Risk{Paths: []string{"risky/"}, Label: "risk"}
			path := tc.path
			if path == "" {
				path = "file.txt"
			}
			head := f.approvedPR(write(t, path))
			f.clearReviews()
			f.record(doneRow(config.RoleImplementer, withProfile("two/c/low"), withHead(head)))
			if tc.approval != "" {
				f.seedReview(issue.Review{Head: head, Verdict: ledger.OutcomeApprove, Risky: tc.approval == "risky"})
			}
			f.edit(func(st *ghState) {
				if tc.issueLabel {
					st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: "risk"})
				}
				if tc.prLabel {
					st.PR.Labels = append(st.PR.Labels, github.Label{Name: "risk"})
				}
			})
			if tc.approval == "risky" {
				requireNext(t, f, actMerge)
			} else if job, profile := judged(f); job != tc.job || profile != tc.profile {
				t.Errorf("started %s on %s, want %s on %s", job, profile, tc.job, tc.profile)
			}
		})
	}
}

// An ordinary rejection must not make new blocking findings on the same head
// become nits in the first risky review.
func TestRiskyReviewIsAFirstReviewAfterAnOrdinaryOne(t *testing.T) {
	f := newFixture(t, "risk")
	f.s.config().Limits.FiledDrafts = 20
	f.s.config().Models, f.s.config().Roles = independenceConfig()
	f.s.config().Risk.Label = "risk"
	finding := blockingAt("file.txt", 1, issue.GroundRegression, 0)
	raw := reviewResultJSON(ledger.OutcomeChanges, finding)
	h := &scriptedReviewer{results: []string{raw, confirmReview(raw)}}
	f.fakeDelivery(h)
	head := f.approvedPR(write(t, "file.txt"))
	f.clearReviews()
	f.seedReview(issue.Review{Head: head, Verdict: ledger.OutcomeChanges})

	ctx := context.Background()
	o, err := f.s.observe(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}
	if o.Review != nil || o.ReviewRole() != config.RoleRiskyReviewer {
		t.Fatalf("review = %+v, role = %s, want a first risky review", o.Review, o.ReviewRole())
	}
	if err := runReviewJob(f.s, ctx, jobOf(o), o, "two/d/low", "two/c/low"); err != nil {
		t.Fatal(err)
	}
	doc := f.document()
	review := doc.PullRequests[70].LatestReview()
	if review == nil || !review.Risky || review.Verdict != ledger.OutcomeChanges {
		t.Fatalf("review = %+v, want a risky rejection", review)
	}
	if attempts := doc.Ledger.Attempts; len(attempts) != 3 || attempts[1].Role != config.RoleRiskyReviewer || attempts[2].Role != config.RoleChecker {
		t.Errorf("attempts = %+v, want a risky-change reviewer followed by the checker", attempts)
	}
	if got := f.commentsOn(70, "**Kindling risky-change review**"); len(got) != 1 {
		t.Errorf("risky review displays = %q, want one", got)
	}
	if len(h.specs) != 2 || h.specs[0].Web || string(h.specs[0].ResultSchema) != string(reviewerTemplate.Schema()) ||
		!strings.Contains(h.specs[0].Brief, "## Risk") || !strings.Contains(h.specs[0].Brief, `carries the "risk" label`) {
		t.Error("want one review turn with the reviewer schema, risk brief and web tools disabled")
	}
}

// The roles that judge a head differ in family from the attempt that wrote it,
// not from whoever first wrote the change. The writer shares the first
// candidate's family, so both following rewrites back to the implementer and
// starting the first profile are rejected, as is counting a failed attempt.
func TestJudgesDifferFromTheHeadsWriter(t *testing.T) {
	for _, writer := range []string{config.RoleResolver, config.RoleFixer} {
		for _, judge := range []string{"review", "recheck"} {
			t.Run(writer+" "+judge, func(t *testing.T) {
				f := newFixture(t)
				f.s.config().Models, f.s.config().Roles = independenceConfig()
				head := f.approvedPR(write(t, "file.txt"))
				f.clearReviews()
				// A recheck needs a review of the head this one rewrote.
				if judge == "recheck" {
					f.approve("h1")
				}
				f.record(
					doneRow(config.RoleImplementer, withProfile("two/d/low"), withHead("h1")),
					doneRow(writer, withProfile("two/c/low"), withFrom("h1"), withHead(head)),
					endedRow(config.RoleFixer, ledger.OutcomeChecksFailed, withProfile("two/d/low"), withFrom(head), withHead(head)),
				)
				if job, profile := judged(f); job != judge || profile != "one/b/low" {
					t.Errorf("started %s on %s, want %s on one/b/low", job, profile, judge)
				}
			})
		}
	}
}

// Refusing GitHub requests as soon as the remote ref moves prevents delivery
// from recording anything after the push. The exposed head must already have
// its writer, even if delivery stops before it records the completed attempt.
func TestWriterSurvivesACrashAfterThePush(t *testing.T) {
	f := newFixture(t)
	f.s.config().Models, f.s.config().Roles = independenceConfig()
	f.fakeDelivery(deliveryHarness{
		"c": "printf 'revised\n' > revision.txt",
	})
	old := f.approvedPR(write(t, "file.txt"))
	f.clearReviews()

	ctx := context.Background()
	o, err := f.s.observe(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}
	work, err := f.s.ws.Checkout(ctx, 7, old)
	if err != nil {
		t.Fatal(err)
	}

	interrupted := errors.New("delivery interrupted after the push")
	var exposed string
	restore := f.transport.use(fakeGitHub{
		file: f.file, origin: f.repo.Origin,
		beforeRequest: func() error {
			head := f.repo.Run(f.repo.Origin, "rev-parse", "refs/heads/"+issue.BranchName(7))
			if head == old {
				return nil
			}
			exposed = head
			return interrupted
		},
	})
	err = runDelivery(f.s, ctx, jobOf(o), o, work, author.Delivery{Expected: old, Profile: "two/c/low"})
	if !errors.Is(err, interrupted) || exposed == "" {
		t.Fatalf("delivery returned %v with exposed head %q, want interruption after push", err, exposed)
	}
	if got := f.repo.Run(f.repo.Origin, "show", exposed+":revision.txt"); got != "revised" {
		t.Errorf("pushed revision.txt = %q, want revised", got)
	}
	l := f.document().Ledger
	if got := l.Writer(exposed); got == nil || *got != "two/c/low" {
		t.Fatalf("ledger at push = %+v, want writer two/c/low for %s", l, exposed)
	}
	if got := l.Writer("pushed by the maintainer"); got != nil {
		t.Errorf("writer of an unrecorded head = %q", *got)
	}

	restore()
	f.edit(func(st *ghState) { st.PR.Head.SHA = exposed })
	if job, profile := judged(f); job != "review" || profile != "one/b/low" {
		t.Errorf("started %s on %s, want review on one/b/low", job, profile)
	}
}

// The first check modifies a tracked file and fails once. A successful fixer
// that leaves the files alone must not take credit for that change, while a
// successful fixer that adds a file becomes the writer.
func TestRebaseAttributesMechanicalChangesToTheRightWriter(t *testing.T) {
	for _, tc := range []struct {
		name, fix, writer, rechecker string
	}{
		{"fixer leaves files alone", ":", "two/c/low", "one/b/low"},
		{"fixer adds a file", "printf 'repair\n' > repair.txt", "two/d/low", "one/a/low"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.s.config().Models, f.s.config().Roles = independenceConfig()
			f.s.config().Roles[config.RoleResolver] = config.RoleSpec{Profiles: []string{"two/c/low"}}
			f.s.config().Roles[config.RoleFixer] = config.RoleSpec{Profiles: []string{"two/d/low"}}
			f.fakeDelivery(deliveryHarness{
				"c": "printf 'resolved\n' > a.txt",
				"d": tc.fix,
			})
			f.s.setSlots(1)
			f.s.config().Commands.Fix = [][]string{{"bash", "-ec", "printf 'generated\n' > b.txt"}}
			f.s.config().Commands.Check = []string{"bash", "-ec", "if [ ! -e .checked ]; then : > .checked; exit 1; fi"}
			f.approvedPR(write(t, "a.txt"))
			f.repo.Commit("main", map[string]string{"a.txt": "main\n", ".gitignore": ".checked\n"}, "move base")

			ctx := context.Background()
			o, err := f.s.observe(ctx, 7)
			if err != nil {
				t.Fatal(err)
			}
			if err := runRebase(f.s, ctx, jobOf(o), o, action{}); err != nil {
				t.Fatal(err)
			}
			head := f.repo.Run(f.repo.Origin, "rev-parse", "refs/heads/"+issue.BranchName(7))
			if got := f.repo.Run(f.repo.Origin, "show", head+":b.txt"); got != "generated" {
				t.Errorf("pushed b.txt = %q, want generated", got)
			}
			l := f.document().Ledger
			if last := l.Attempts[len(l.Attempts)-1]; last.Role != config.RoleFixer || last.Outcome != ledger.OutcomeDone {
				t.Fatalf("last attempt = %+v, want a successful fixer", last)
			}
			if actual := l.Writer(head); actual == nil || *actual != tc.writer {
				t.Errorf("ledger = %+v, want writer %s for %s", l, tc.writer, head)
			}
			f.edit(func(st *ghState) { st.PR.Head.SHA = head })
			if job, profile := judged(f); job != "recheck" || profile != tc.rechecker {
				t.Errorf("started %s on %s, want recheck on %s", job, profile, tc.rechecker)
			}
		})
	}
}

// deliveryHarness runs deterministic edits instead of calling a model.
type deliveryHarness map[string]string

func (deliveryHarness) Name() string                     { return "two" }
func (deliveryHarness) Capabilities() agent.Capabilities { return agent.Capabilities{} }

func (h deliveryHarness) Prepare(spec agent.Spec) (agent.Launch, error) {
	script, ok := h[spec.Profile.Model]
	if !ok {
		return agent.Launch{}, fmt.Errorf("no fake attempt for %s", spec.Profile)
	}
	// The implementer's result has the template's shape, every other role's the
	// drafting schema's.
	done := "done"
	if bytes.Contains(spec.ResultSchema, []byte(`"follow_ups"`)) {
		done = "done-template"
	}
	return agent.Launch{Argv: []string{"bash", "-ec", script + "\nprintf '" + done + "\\n'"}}, nil
}

func (deliveryHarness) Decode(stream io.Reader, emit func(agent.Event) error) error {
	out, err := io.ReadAll(stream)
	if err != nil {
		return err
	}
	result := json.RawMessage("{\"status\":\"done\",\"commit_subject\":\"Revise the change\"}")
	switch string(out) {
	case "done\n":
	case "done-template\n":
		result = json.RawMessage(mustTemplated(author.ImplementerResult{Status: ledger.OutcomeDone, Summary: "Revised it.", CommitSubject: "Revise the change"}))
	default:
		return fmt.Errorf("fake attempt did not finish: %q", out)
	}
	if err := emit(agent.Event{Kind: agent.EventResult, Result: result}); err != nil {
		return err
	}
	return emit(agent.Event{Kind: agent.EventEnd})
}

// Keep delivery on the real Git and ledger paths. The subprocess stubs give
// its commands the check shell's tools without evaluating Nix or needing
// namespaces.
func (f *fixture) fakeDelivery(h agent.Harness) {
	f.t.Helper()
	f.useHarnesses(map[string]agent.Harness{h.Name(): h})
	f.s.config().Limits.AttemptTimeout.Duration = time.Minute
	f.s.config().Commands.Check = []string{"bash", "-ec", ":"}
	f.repo.Commit("main", map[string]string{"flake.lock": "{\"version\":7}\n"}, "fixture lock")

	if err := os.WriteFile(f.ca, []byte("fixture trust roots\n"), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func writeDeliveryTools(bin, path string) error {
	quotedPath, err := json.Marshal(path)
	if err != nil {
		return err
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		return err
	}
	env, err := exec.LookPath("env")
	if err != nil {
		return err
	}
	bashRoot := filepath.Dir(filepath.Dir(bash))
	envRoot := filepath.Dir(filepath.Dir(env))
	nix := fmt.Sprintf(`#!%s
case "$1" in
  config) printf 'fixture-linux\n' ;;
  --version) printf 'nix fixture\n' ;;
  hash) printf 'sha256-fixture\n' ;;
  path-info) printf '%%s\n' %q %q ;;
  print-dev-env)
    shift
    while (( $# )); do
      case "$1" in
        --profile) profile=$2; shift ;;
        --expr)
          [[ "$2" == 'builtins.getFlake "path:'* ]] || exit 1
          source=${2#*path:}; source=${source%%\?*}; shift ;;
      esac
      shift
    done
    if [[ ! -f "$source/flake.lock" || -e "$source/.git" ]]; then
      echo 'error: expected a source snapshot' >&2
      exit 1
    fi
    if [[ -e "$source/broken-shell" ]]; then
      echo 'error: Cannot build the shell' >&2
      exit 1
    fi
    ln -s %q "$profile-1-link" && ln -s profile-1-link "$profile" || exit 1
    setting=old
    if [[ -e "$source/updated-shell" ]]; then setting=new; fi
    printf '{"variables":{"PATH":{"type":"exported","value":%s},"SHELL_SETTING":{"type":"exported","value":"%%s"}}}\n' "$setting"
    ;;
  *) exit 1 ;;
esac
`, bash, bashRoot, envRoot, bashRoot, quotedPath)
	bwrap := "#!" + bash + "\n" + `
[[ "$1:$2:$3" == '--args:3:--' ]] || exit 1
shift 3
mapfile -d '' -t options <&3
exec 3<&-
for ((i = 0; i < ${#options[@]}; i++)); do
  case "${options[i]}" in
    --bind|--ro-bind)
      if [[ "${options[i+2]}" == /work ]]; then work=${options[i+1]}; export KINDLING_TEST_WORK_MOUNT=${options[i]}; fi
      if [[ "${options[i+2]}" == /references/* ]]; then export KINDLING_TEST_REFERENCES="${KINDLING_TEST_REFERENCES:+$KINDLING_TEST_REFERENCES }${options[i]}:${options[i+1]}:${options[i+2]}"; fi
      if [[ "${options[i+2]}" == /scratch/* || "${options[i+2]}" == /sign-in/* ]]; then export KINDLING_TEST_MOUNTS="${KINDLING_TEST_MOUNTS:+$KINDLING_TEST_MOUNTS }${options[i]}:${options[i+2]}"; fi
      if [[ "${options[i+2]}" == /nix/store/* ]]; then export KINDLING_TEST_STORE_BINDS="${KINDLING_TEST_STORE_BINDS} ${options[i]}:${options[i+2]} "; fi
      ((i += 2)) ;;
    --setenv) export "${options[i+1]}=${options[i+2]}"; ((i += 2)) ;;
  esac
done
cd "$work" && exec "$@"
`
	for name, script := range map[string]string{"nix": nix, "bwrap": bwrap} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
			return err
		}
	}
	return nil
}

func TestRemovedAuthorAliasUsesTheFirstProfile(t *testing.T) {
	f := newFixture(t)
	f.s.config().Models, f.s.config().Roles = independenceConfig()
	head := f.approvedPR(write(t, "file.txt"))
	// Leave the head unreviewed, written by a profile no longer configured.
	f.clearReviews()
	f.record(doneRow(config.RoleImplementer, withProfile("gone/e/low"), withHead(head)))

	if job, profile := judged(f); job != "review" || profile != "one/a/low" {
		t.Errorf("started %s on %s, want review on one/a/low", job, profile)
	}
	assertNoStatements(t, f)
	assertNotHeld(t, f)
}

func TestSameFamilyJudgesWhenNoOtherIsConfigured(t *testing.T) {
	for _, judge := range []string{"review", "recheck"} {
		t.Run(judge, func(t *testing.T) {
			f := newFixture(t)
			f.s.config().Models, f.s.config().Roles = independenceConfig()
			for _, role := range []string{config.RoleReviewer, config.RoleRechecker} {
				f.s.config().Roles[role] = config.RoleSpec{Profiles: []string{"one/a/low", "two/c/low"}}
			}
			head := f.approvedPR(write(t, "file.txt"))
			f.clearReviews()
			if judge == "recheck" {
				f.approve("h1")
			}
			f.record(
				doneRow(config.RoleImplementer, withProfile("two/d/low"), withHead("h1")),
				doneRow(config.RoleFixer, withProfile("two/c/low"), withFrom("h1"), withHead(head)),
			)

			if job, profile := judged(f); job != judge || profile != "one/a/low" {
				t.Errorf("started %s on %s, want %s on one/a/low", job, profile, judge)
			}
			assertNoStatements(t, f)
			assertNotHeld(t, f)
		})
	}
}

func TestPostedReviewDisclosesModelFamily(t *testing.T) {
	for _, tc := range []struct {
		name, writer, checker, wantNote string
		oneFamily, checkerSame          bool
	}{
		{name: "same family", writer: "two/c/low", checker: "two/d/low", wantNote: "**Same model family.**", oneFamily: true},
		{name: "other family", writer: "two/c/low", checker: "two/d/low"},
		{name: "only checker shares family", writer: "two/c/low", checker: "two/c/low", checkerSame: true},
		{name: "one configured family differs from writer", writer: "two/d/low", checker: "two/c/low", oneFamily: true},
		{name: "unknown family", writer: "gone/e/low", checker: "two/c/low", wantNote: "**Model family unknown.**"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := reviewResultJSON(ledger.OutcomeApprove, nitAt("a.go", 1))
			h := &scriptedReviewer{results: []string{raw, confirmReview(raw)}}
			f, head := reviewFixture(t, h, false, "")
			f.s.config().Models, f.s.config().Roles = independenceConfig()
			f.harnesses["one"] = h
			if tc.oneFamily {
				f.s.config().Roles[config.RoleReviewer] = config.RoleSpec{Profiles: []string{"one/a/low", "two/c/low"}}
			}
			if tc.checkerSame {
				f.s.config().Roles[config.RoleChecker] = config.RoleSpec{Profiles: []string{tc.checker}}
			}
			f.record(doneRow(config.RoleImplementer, withProfile(tc.writer), withHead(head)))

			f.s.setSlots(1)
			f.must()
			f.s.jobs.Wait()
			if got := f.lastAttempt(config.RoleChecker).Profile; got != tc.checker {
				t.Errorf("checker used %s on a head written by %s, want %s", got, tc.writer, tc.checker)
			}

			var reviews []string
			for _, c := range f.state().Comments[70] {
				if strings.Contains(c.Body, issue.MarkerPrefix(issue.KindReview)) {
					reviews = append(reviews, c.Body)
				}
			}
			if len(reviews) != 1 {
				t.Fatalf("posted %d reviews, want one; ledger %q", len(reviews), f.outcomes())
			}
			body := reviews[0]
			if strings.Contains(body, "**Checker used the author's model family.**") != tc.checkerSame {
				t.Errorf("unexpected checker family disclosure in review:\n%s", body)
			}
			for _, note := range []string{"**Same model family.**", "**Model family unknown.**"} {
				if strings.Contains(body, note) != (note == tc.wantNote) {
					t.Errorf("unexpected presence or absence of %q in review:\n%s", note, body)
				}
			}
			if tc.wantNote != "" && !strings.Contains(body, "`"+tc.writer+"`, which wrote the head") {
				t.Errorf("review does not name the writer %q:\n%s", tc.writer, body)
			}
		})
	}
}

// A judge whose role has no profile fails as a job: the pass succeeds, so the
// issue's failed reconciles are not counted, no attempt is recorded, and the
// next resync starts it again. Reject choosing the profile in the pass, and
// asking a finder before knowing what will check it.
func TestJudgeWithoutAProfileFailsItsJob(t *testing.T) {
	for _, role := range []string{config.RoleReviewer, config.RoleChecker} {
		t.Run(role, func(t *testing.T) {
			h := &scriptedReviewer{}
			f, _ := reviewFixture(t, h, false, "")
			onlyProfile(f.s, config.RoleReviewer, "two/c/low")
			onlyProfile(f.s, config.RoleChecker, "two/c/low")
			delete(f.s.config().Roles, role)
			f.s.setSlots(1)
			var logs strings.Builder
			f.logs.capture(&logs, slog.LevelError)
			before := f.outcomes()

			for range 2 {
				f.s.seen = nil
				f.must()
				f.s.jobs.Wait()
			}

			if got := strings.Count(logs.String(), `msg="job failed" issue=7 job=review err="no profile is configured"`); got != 2 {
				t.Errorf("failed review jobs = %d, logs %s", got, &logs)
			}
			if f.s.failures[7] != 0 || f.outcomes() != before || len(h.specs) != 0 {
				t.Errorf("failures = %d, ledger = %q (was %q), agents asked = %d", f.s.failures[7], f.outcomes(), before, len(h.specs))
			}
		})
	}
}

// Recheck and architecture choose before they open a checkout or ask anything.
func TestRecheckAndArchitectureChooseAProfileFirst(t *testing.T) {
	f := newFixture(t)
	f.s.config().Roles = nil
	o := observed{Snapshot: issue.Snapshot{Issue: openIssue(), PR: openPR("head", true), Review: &issue.Review{Head: "reviewed"}}}

	for name, m := range map[string]jobs.Job{"recheck": f.s.recheck, "architecture": f.s.archReview} {
		update, err := m.Run(t.Context(), nil, o.Snapshot)
		if update != nil || err == nil || err.Error() != "no profile is configured" {
			t.Errorf("%s: update = %v, err = %v, want only the failed choice", name, update, err)
		}
	}
}
