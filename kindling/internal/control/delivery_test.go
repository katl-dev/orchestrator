package control

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
)

// A retry that leaves its checkout unchanged must still pass the earlier
// patch to the next attempt, even if the retry started with other changes.
func TestDeliveryPreservesUnappliedKeptWork(t *testing.T) {
	for _, name := range []string{"clean checkout", "dirty checkout"} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.s.config().Models, f.s.config().Roles = independenceConfig()
			n := templateNeed{
				Kind: needPrerequisite, Missing: "A dependency must land",
				Blocks: new("The upstream API is missing"), Why: new("It belongs to another change"),
			}
			stop := mustJSON(implementerTemplateResult{Status: outcomeStopped, Need: &n})
			h := &scriptedReviewer{results: []string{stop, stop}}
			f.fakeDelivery(h)

			ctx := context.Background()
			f.repo.fetch()
			work, err := f.s.ws.checkout(ctx, 7, "origin/main")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(work, "partial.txt"), []byte("unfinished\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := f.s.ws.keep(ctx, work, 7); err != nil {
				t.Fatal(err)
			}
			base := f.repo.commit("main", map[string]string{"base.txt": "new base\n"}, "move base")
			f.repo.fetch()

			for i := range 2 {
				work, err := f.s.ws.checkout(ctx, 7, base)
				if err != nil {
					t.Fatal(err)
				}
				if name == "dirty checkout" {
					if err := os.WriteFile(filepath.Join(work, "replayed.txt"), []byte("replayed work\n"), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				if err := f.s.deliver(ctx, observed{issue: openIssue()}, delivery{work: work, profile: "two/c/low"}); err != nil {
					t.Fatal(err)
				}
				if len(h.specs) != i+1 {
					t.Fatalf("after attempt %d, got %d harness launches", i+1, len(h.specs))
				}
				patch, err := os.ReadFile(filepath.Join(h.specs[i].LaunchHostDir, "kept.patch"))
				if err != nil || !strings.Contains(string(patch), "+unfinished\n") {
					t.Fatalf("attempt %d received kept.patch = %q, err = %v", i+1, patch, err)
				}
			}
		})
	}
}

// The environment stop must leave both HEAD and the branch alone. The model
// resumes with the report while the check runs only after it reports done.
func TestDeliveryReloadsWithoutCheckingOrCommitting(t *testing.T) {
	f := newFixture(t)
	f.s.config().Models, f.s.config().Roles = independenceConfig()
	f.s.config().Limits.Reloads = 2
	base := f.approvedPR(write(t, "prior.txt"))
	n := environmentNeed()
	h := &scriptedReviewer{
		results: []string{mustJSON(implementerTemplateResult{Status: outcomeStopped, Need: &templateNeed{
			Kind: n.Kind, Missing: n.Summary, Commands: n.Tools,
		}}), replanDelivery},
		scripts: []string{
			"printf unfinished > delivery.txt",
			fmt.Sprintf("test -f delivery.txt && test ! -e checked && test \"$(git rev-parse HEAD)\" = %s && "+
				"test \"$(git ls-remote origin refs/heads/%s | cut -f1)\" = %s", base, branchName(7), base),
		},
	}
	f.fakeDelivery(h)
	f.s.config().Commands.Check = []string{"bash", "-ec", "touch checked"}

	ctx := context.Background()
	o, err := f.s.observe(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}
	work, err := f.s.ws.checkout(ctx, 7, base)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.s.deliver(ctx, o, delivery{work: work, profile: "two/c/low", expected: base, resume: "s1"}); err != nil {
		t.Fatal(err)
	}
	if len(h.specs) != 2 || h.specs[1].Resume != "s1" ||
		!strings.Contains(h.specs[1].Brief, "bash: provided") ||
		!strings.Contains(h.specs[1].Brief, "kindling-test-tool: not on PATH") {
		t.Fatalf("harness turns = %+v", h.specs)
	}
	got := f.document().Ledger.last()
	if got == nil || got.Outcome != outcomeDone || !got.Resumed || got.Rounds != 1 {
		t.Fatalf("attempt = %+v, want a resumed delivery with one round", got)
	}
	if content := f.repo.run(f.repo.origin, "show", branchName(7)+":delivery.txt"); content != "unfinished" {
		t.Errorf("pushed file = %q", content)
	}
}

// The next fresh delivery receives both the ledger handover and the stopped
// attempt's uncommitted files. A successful push then deletes the snapshot.
func TestDeliveryKeepsStoppedWorkUntilPush(t *testing.T) {
	f := newFixture(t)
	f.s.config().Models, f.s.config().Roles = independenceConfig()
	base := f.approvedPR(write(t, "prior.txt"))
	n := templateNeed{
		Kind: needHandover, Missing: "Partial implementation", Tried: new("Wrote the first part"),
		Concluded: new("More work remains"), State: new("partial.txt exists"), Suggest: new("retry"),
	}
	h := &scriptedReviewer{
		results: []string{mustJSON(implementerTemplateResult{Status: outcomeStopped, Need: &n}), replanDelivery},
		scripts: []string{
			"printf unfinished > partial.txt",
			fmt.Sprintf("test \"$(cat partial.txt)\" = unfinished && test \"$(git rev-parse HEAD)\" = %s && test -z \"$(git ls-files -- partial.txt)\"", base),
		},
	}
	f.fakeDelivery(h)

	ctx := context.Background()
	const ref = "refs/kindling/kept/issue-7"
	for i := range 2 {
		o, err := f.s.observe(ctx, 7)
		if err != nil {
			t.Fatal(err)
		}
		work, err := f.s.ws.checkout(ctx, 7, base)
		if err != nil {
			t.Fatal(err)
		}
		brief, err := f.s.implementBrief(ctx, o, &fixInput{head: base})
		if err != nil {
			t.Fatal(err)
		}
		if err := f.s.deliver(ctx, o, delivery{work: work, expected: base, profile: "two/c/low", brief: brief}); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			if got := f.repo.run(f.repo.origin, "rev-parse", branchName(7)); got != base {
				t.Fatalf("stopped attempt pushed %s, want the original %s", got, base)
			}
			if content := f.repo.run(f.repo.ws.mirror(), "show", ref+":partial.txt"); content != "unfinished" {
				t.Fatalf("kept file = %q", content)
			}
		}
	}
	if len(h.specs) != 2 || h.specs[1].Resume != "" || !strings.Contains(h.specs[1].Brief, *n.Tried) ||
		!strings.Contains(h.specs[1].Brief, "work is applied to /work, uncommitted") {
		t.Fatalf("harness turns = %+v", h.specs)
	}
	if content := f.repo.run(f.repo.origin, "show", branchName(7)+":partial.txt"); content != "unfinished" {
		t.Errorf("pushed file = %q", content)
	}
	if got := f.repo.run(f.repo.ws.mirror(), "for-each-ref", "--format=%(refname)", ref); got != "" {
		t.Errorf("kept ref survived push: %s", got)
	}
	if got := f.document().Ledger.last(); got == nil || got.Outcome != outcomeDone || got.Role != config.RoleImplementer {
		t.Errorf("last attempt = %+v", got)
	}
}
