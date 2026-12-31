package workitem

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/filing"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/internal/githubtest"
	"github.com/katl-dev/orchestrator/controlplane/internal/holdtest"
	journeyjudge "github.com/katl-dev/orchestrator/controlplane/judge"
	"github.com/katl-dev/orchestrator/controlplane/release"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/measures"
)

type journeyBatchRecorder struct {
	batches []filing.Batch
	state   filing.State
	after   time.Duration
	issues  []int
}

func (f *journeyBatchRecorder) File(_ context.Context, batch filing.Batch) (filing.Result, time.Duration, error) {
	f.batches = append(f.batches, batch)
	result := filing.Result{State: f.state, Issues: f.issues}
	if f.state == filing.Filed && f.issues == nil {
		for i := range batch.Drafts {
			result.Issues = append(result.Issues, 100+i)
		}
	}
	return result, f.after, nil
}

func (*journeyBatchRecorder) StrongOpenIssues(context.Context, filing.Batch) ([][]issues.Issue, error) {
	return nil, nil
}

func (*journeyBatchRecorder) Workflows(context.Context, int) (filing.IssueWorkflows, error) {
	return filing.IssueWorkflows{}, nil
}

func (f *reviewFixture) useRealFiler() *githubtest.Server {
	f.t.Helper()
	api, client := githubtest.New(f.t)
	cache := github.NewCache(client, nil, nil)
	holds, err := decisions.New(f.store, holdtest.NewGitHub(), nil, decisions.Config{Prefix: "kindling", Now: f.reconciler.now})
	if err != nil {
		f.t.Fatal(err)
	}
	f.filer, err = filing.New(f.store, client, cache, groomAdmitter{}, holds, filing.Config{Now: f.reconciler.now})
	if err != nil {
		f.t.Fatal(err)
	}
	return api
}

const foundWorkConfig = `
[scope]
milestone = "next-release"
[release]
scheme = "calendar"
branch = "release/{version}"
environment = "release"
found_filed = 1
[release.cut]
workflow = ".github/workflows/cut.yml"
ref = "main"
inputs = { version = "{version}" }
[release.publish]
workflow = ".github/workflows/release.yml"
retry_input = "retry"
decide_job = "Decide"
`

const foundWorkReleaseKey = "8-0"

func (f *reviewFixture) fillReleaseFilingLimit() *githubtest.Server {
	f.t.Helper()
	api := f.useRealFiler()
	data, err := json.Marshal(release.Record{Key: foundWorkReleaseKey, Milestone: 8})
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.store.Write(f.t.Context(), controlplane.Key{Kind: controlplane.Release, ID: foundWorkReleaseKey}, controlplane.Change{
		Phase: string(release.Working),
		Data:  data,
		Cause: "release opened",
	}); err != nil {
		f.t.Fatal(err)
	}
	draft := filing.Draft{
		Key:   "registry",
		Title: reviewLine("Container registry credentials"),
		Body:  reviewProse("**Done when:** Registry credentials renew before expiration."),
		Kind:  "task",
	}
	result, after, err := f.filer.File(f.t.Context(), filing.Batch{
		Source: 60,
		Home:   issueNumber,
		Found:  true,
		Drafts: []filing.Draft{draft},
	})
	if err != nil || result.State != filing.Filed || after != 0 || len(result.Issues) != 1 || result.Issues[0] <= 0 {
		f.t.Fatalf("fill release filing limit = %+v, %s, %v", result, after, err)
	}
	return api
}

// Stop the controller after the filer has saved the created issue.
type interruptJourneyFiling struct {
	draftFiler
	err error
}

func (f interruptJourneyFiling) File(ctx context.Context, batch filing.Batch) (filing.Result, time.Duration, error) {
	result, after, err := f.draftFiler.File(ctx, batch)
	if err == nil && result.State == filing.Filed {
		err = f.err
	}
	return result, after, err
}

const (
	realJourneyVerdict  = `{"judgements":[{"surprise":"1","answer":"real","reason":"The warning reproduced.","calls":[]}],"cause":null}`
	faultJourneyVerdict = `{"judgements":[
		{"surprise":"1","answer":"environment","reason":"The runner timed out.","calls":[]},
		{"surprise":"2","answer":"environment","reason":"The runner refused the next call.","calls":[]}
	],"cause":null}`
)

func (f *reviewFixture) judgeJourney(g controlplane.LeaseGrant, outcomes, surprises, verdict string) {
	f.t.Helper()
	f.endJourney(g, journeyReportBody(outcomes, surprises, journeyFailedState))
	f.pass()
	f.pass()
	judge := f.grant(journeyjudge.Role, g.Generation+1)
	f.endReview(judge, verdict)
	f.pass()
	f.requireState(judge, measures.StateSettled)
}

// Reject creating the same issue again when the item has yet to record its pass,
// and leaving cited evidence out or including unrelated calls.
func TestJourneyFilingFollowUp(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart %t", restart), func(t *testing.T) {
			f := setupJourney(t, plannedJourney, true, journeyConfig)
			api := f.useRealFiler()
			g := f.startJourney()
			f.recordJourneyCall(g, apitransport.WorldCall{Number: 2, Kind: "user", Tool: "parse", Arguments: []string{"sample.txt"}})
			f.recordJourneyCall(g, apitransport.WorldCall{Number: 3, Kind: "user", Tool: "uncited"})
			surprise := strings.Replace(journeyNonblocking, `"call":"1"`, `"call":"2"`, 1)
			f.judgeJourney(g, journeyPass, surprise, realJourneyVerdict)
			if restart {
				filer := f.filer
				lost := errors.New("interrupted before saving the work item")
				f.filer = interruptJourneyFiling{draftFiler: filer, err: lost}
				if _, err := f.reconcile(t.Context(), f.key); !errors.Is(err, lost) {
					t.Fatalf("reconcile error = %v, want interruption", err)
				}
				if run := f.requireJourneyRuns(journeyFailed)[0]; run.Filing != "" || len(api.Created) != 1 {
					t.Fatalf("interrupted filing = %q, issues created = %d", run.Filing, len(api.Created))
				}
				f.filer = filer
				f.restartJourneyController()
			}
			f.pass()
			f.pass()
			f.noJourneyGrant()
			f.requireJourneyRuns(journeyPassed)
			if len(api.Created) != 1 {
				t.Fatalf("created %d issues, want one", len(api.Created))
			}
			issue := api.Created[0]
			if issue.Title != "Journey: There was a warning." ||
				!strings.Contains(issue.Body, `Call 2`) || !strings.Contains(issue.Body, `"parse" ["sample.txt"]`) ||
				strings.Contains(issue.Body, "Call 1") || strings.Contains(issue.Body, "Call 3") {
				t.Fatalf("wrong follow-up: %+v", issue)
			}
		})
	}
}

// Rejects blocking a passing journey or its environment retry when filing
// has settled without a standing issue.
func TestJourneyFilingOverReleaseLimit(t *testing.T) {
	for _, environment := range []bool{false, true} {
		t.Run(fmt.Sprintf("environment %t", environment), func(t *testing.T) {
			f := setupJourney(t, plannedJourney, true, journeyConfig, foundWorkConfig)
			api := f.fillReleaseFilingLimit()
			g := f.startJourney()
			if environment {
				f.recordJourneyCall(g, apitransport.WorldCall{Number: 2, Kind: "user", Tool: "status", Error: "host unreachable"})
				outcomes := strings.Replace(journeyFail, `"calls":["1"]`, `"calls":["2"]`, 1)
				f.judgeJourney(g, outcomes, journeyBlocking+","+journeyNonblocking, faultJourneyVerdict)
				f.pass()
				runs := f.requireJourneyRuns(journeyFailed, journeyPending)
				if runs[0].Filing != string(filing.Filed) {
					t.Fatalf("environment filing = %q", runs[0].Filing)
				}
				f.journeyGrant(3)
			} else {
				f.judgeJourney(g, journeyPass, journeyNonblocking, realJourneyVerdict)
				f.pass()
				run := f.requireJourneyRuns(journeyPassed)[0]
				if run.Filing != string(filing.Filed) {
					t.Fatalf("surprise filing = %q", run.Filing)
				}
			}
			f.pass()
			work, err := f.store.FoundWork(t.Context(), foundWorkReleaseKey)
			api.Mu.Lock()
			created := len(api.Created)
			api.Mu.Unlock()
			if err != nil || work.Filed != 1 || len(work.OverLimit) != 1 || created != 1 {
				t.Fatalf("journey filings = %+v, %v, created %d issues total", work, err, created)
			}
		})
	}
}

// Reject passing a run merely because its real surprise was filed.
func TestJourneyFilingDoesNotPassOtherFailures(t *testing.T) {
	for _, outcomes := range []string{journeyPass, journeyFail} {
		t.Run(outcomes, func(t *testing.T) {
			f := setupJourney(t, plannedJourney, true, journeyConfig)
			first, answer := journeyNonblocking, "flake"
			if outcomes == journeyFail {
				first, answer = journeyBlocking, "real"
			}
			verdict := fmt.Sprintf(`{"judgements":[{"surprise":"1","answer":%q,"reason":"The parser stopped.","calls":[]},{"surprise":"2","answer":"real","reason":"The warning reproduced.","calls":[]}],"cause":null}`, answer)
			f.judgeJourney(f.startJourney(), outcomes, first+","+journeyNonblocking, verdict)
			f.pass()
			if run := f.requireJourneyRuns(journeyFailed)[0]; run.Filing != string(filing.Filed) {
				t.Fatalf("filing = %q, want filed", run.Filing)
			}
		})
	}
}

// Reject stopping calls at the first Filed, or withholding a pass while watching.
func TestJourneyFilingWatchesStandingIssue(t *testing.T) {
	for _, final := range []filing.State{filing.Filed, filing.Refused} {
		t.Run(string(final), func(t *testing.T) {
			f := setupJourney(t, plannedJourney, true, journeyConfig)
			recorder := &journeyBatchRecorder{state: filing.Filed, after: time.Second}
			f.filer = recorder
			f.judgeJourney(f.startJourney(), journeyPass, journeyNonblocking, realJourneyVerdict)
			if after, err := f.reconcile(t.Context(), f.key); err != nil || after != time.Second {
				t.Fatalf("reconcile = %s, %v, want the filing delay", after, err)
			}
			if run := f.requireJourneyRuns(journeyPassed)[0]; run.Filing != journeyFilingStanding {
				t.Fatalf("filing = %q, want standing", run.Filing)
			}
			f.restartJourneyController()
			f.pass()
			recorder.state, recorder.after = final, 0
			f.pass()
			f.pass()
			if run := f.requireJourneyRuns(journeyPassed)[0]; run.Filing != string(filing.Filed) || len(recorder.batches) != 3 {
				t.Fatalf("filing = %q after %d calls, want filed after 3 calls", run.Filing, len(recorder.batches))
			}
		})
	}
}

// Reject rerunning on the faulty runner while a capable alternative is busy,
// and waiting indefinitely when no alternative can run the journey.
func TestJourneyFilingFaultReruns(t *testing.T) {
	for _, alternative := range []bool{false, true} {
		t.Run(fmt.Sprintf("alternative %t", alternative), func(t *testing.T) {
			f := setupJourney(t, plannedJourney, true, journeyConfig)
			recorder := &journeyBatchRecorder{state: filing.Filed, after: time.Second}
			f.filer = recorder
			g := f.startJourney()
			f.recordJourneyCall(g, apitransport.WorldCall{Number: 2, Kind: "user", Tool: "status", Error: "host unreachable"})
			outcomes := strings.Replace(journeyFail, `"calls":["1"]`, `"calls":["2"]`, 1)
			f.judgeJourney(g, outcomes, journeyBlocking+","+journeyNonblocking, faultJourneyVerdict)
			syncOther := func(free map[string]int) []controlplane.LeaseGrant {
				t.Helper()
				answer, err := f.leases.Sync(t.Context(), "backup", controlplane.SyncReport{
					Labels:                     []string{"fixture", "images"},
					SupportsScreenedWorldCalls: true,
					FreeSlots:                  free,
					TotalSlots:                 map[string]int{"agent": 1, "vm": 2},
				})
				if err != nil {
					t.Fatal(err)
				}
				return answer.Granted
			}
			if alternative {
				if grants := syncOther(nil); len(grants) != 0 {
					t.Fatalf("busy runner got grants: %+v", grants)
				}
			}
			f.pass()
			f.requireJourneyRuns(journeyFailed, journeyPending)
			if alternative {
				f.noJourneyGrant()
				grants := syncOther(map[string]int{"agent": 1, "vm": 2})
				if len(grants) != 1 || grants[0].Role != journeyRunner || grants[0].Generation != 3 {
					t.Fatalf("backup grants = %+v, want a journey retry", grants)
				}
			} else {
				f.journeyGrant(3)
			}
			recorder.after = 0
			f.pass()
			f.pass()
			f.requireAttempts(3)
			if len(recorder.batches) != 2 {
				t.Fatalf("filed %d batches, want initial filing and one watch", len(recorder.batches))
			}
			for _, batch := range recorder.batches {
				if batch.Source != 42 || batch.Home != issueNumber || len(batch.Drafts) != 1 {
					t.Fatalf("fault batch = %+v", batch)
				}
				draft := batch.Drafts[0]
				if draft.Defect || draft.Kind != "task" || draft.Key != "journey-1-environment" ||
					draft.Title.Markdown() != "Journey environment failure on runner worker" {
					t.Fatalf("fault draft = %+v", draft)
				}
				body := draft.Body.Markdown()
				if !strings.Contains(body, "Call 1") || !strings.Contains(body, "Call 2") ||
					!strings.Contains(body, `error "host unreachable"`) || !strings.Contains(body, "Surprise 2") {
					t.Fatalf("fault is missing evidence: %s", body)
				}
			}
		})
	}
}

// Reject splitting one run across multiple batches or filing a fault as a defect.
func TestJourneyFilingBatchesRealSurprisesBeforeFault(t *testing.T) {
	f := setupJourney(t, plannedJourney, true, journeyConfig)
	config := strings.Replace(fixtureTarget, `options = ["p0"]`, `options = ["p0", "p1"]`, 1)
	if err := f.store.RecordTarget([]byte(config+journeyLabels+journeyConfig), defaultHead); err != nil {
		t.Fatal(err)
	}
	recorder := &journeyBatchRecorder{state: filing.Filed}
	f.filer = recorder
	verdict := `{"judgements":[
		{"surprise":"1","answer":"environment","reason":"The host stopped responding.","calls":[]},
		{"surprise":"2","answer":"real","reason":"The warning reproduced.","calls":[]}
	],"cause":null}`
	f.judgeJourney(f.startJourney(), journeyFail, journeyBlocking+","+journeyNonblocking, verdict)
	f.pass()
	if len(recorder.batches) != 1 || len(recorder.batches[0].Drafts) != 2 {
		t.Fatalf("expected one batch with two drafts, got %+v", recorder.batches)
	}
	real, fault := recorder.batches[0].Drafts[0], recorder.batches[0].Drafts[1]
	if real.Key != "journey-1-surprise-2" || !real.Defect || real.Priority != "p1" ||
		fault.Key != "journey-1-environment" || fault.Defect || fault.Priority != "p1" {
		t.Fatalf("expected a defect then a fault, both at found-work priority: %+v", recorder.batches)
	}
}

// Reject recording a pass or dispatching a rerun before every draft has an issue.
func TestJourneyFilingWaitsForStandingIssues(t *testing.T) {
	for _, state := range []filing.State{filing.Held, filing.Filing, filing.Refused, filing.Filed} {
		for _, fault := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s fault %t", state, fault), func(t *testing.T) {
				f := setupJourney(t, plannedJourney, true, journeyConfig)
				recorder := &journeyBatchRecorder{state: state, issues: []int{0}}
				f.filer = recorder
				outcomes, surprises, verdict := journeyPass, journeyNonblocking, realJourneyVerdict
				if fault {
					outcomes, surprises, verdict = journeyFail, journeyBlocking+","+journeyNonblocking, faultJourneyVerdict
				}
				f.judgeJourney(f.startJourney(), outcomes, surprises, verdict)
				for range 2 {
					_, err := f.reconcile(t.Context(), f.key)
					if state == filing.Filed {
						if err == nil || !strings.Contains(err.Error(), "no standing issue") {
							t.Fatalf("accepted Filed without an issue: %v", err)
						}
					} else if err != nil {
						t.Fatal(err)
					}
					f.noJourneyGrant()
					want := ""
					if state == filing.Refused {
						want = string(filing.Refused)
					}
					if run := f.requireJourneyRuns(journeyFailed)[0]; run.Filing != want {
						t.Fatalf("filing = %q, want %q", run.Filing, want)
					}
					f.restartJourneyController()
				}
				if state == filing.Refused && len(recorder.batches) != 1 {
					t.Fatalf("retried a refused filing: %+v", recorder.batches)
				}
			})
		}
	}
}

// Reject treating a filed machine fault as permission to hide a blocking defect
// behind a later run on a queued head.
func TestJourneyFilingQueuedBlockingDefect(t *testing.T) {
	f := setupJourney(t, plannedJourney, true, journeyConfig)
	if err := WriteMerge(t.Context(), f.store, f.key, controlplane.Resource{}, MergeRecord{PR: 42, Head: "head"}, MergeQueued, "", "queued"); err != nil {
		t.Fatal(err)
	}
	verdict := strings.Replace(faultJourneyVerdict, `"answer":"environment"`, `"answer":"real"`, 1)
	f.judgeJourney(f.startJourney(), journeyFail, journeyBlocking+","+journeyNonblocking, verdict)
	f.pass()
	f.phase(Queued)
	run := f.requireJourneyRuns(journeyFailed)[0]
	if !run.issuesStand() || !run.Judgements[0].blockingReal() {
		t.Fatalf("fault not filed alongside the defect: %+v", run)
	}
	f.noJourneyGrant()
}

// Reject separate retry budgets for invalid runs and judged machine faults.
func TestJourneyFilingFaultCountsTowardLimit(t *testing.T) {
	f := setupJourney(t, plannedJourney, true, journeyConfig)
	invalid := journeyReportBody(strings.Replace(journeyPass, `"1"`, `"2"`, 1), "", "null")
	first := f.startJourney()
	f.endJourney(first, invalid)
	f.pass()
	f.pass()
	f.judgeJourney(f.journeyGrant(2), journeyFail, journeyBlocking+","+journeyNonblocking, faultJourneyVerdict)
	f.pass()
	f.endJourney(f.journeyGrant(4), invalid)
	f.pass()
	f.pass()
	f.noJourneyGrant()
	f.requireJourneyRuns(journeyError, journeyFailed, journeyError)
	f.repo.prs[0].HeadOID = "next"
	f.approveJourneyHead(2)
	f.pass()
	if g := f.journeyGrant(5); g.StartHead != "next" {
		t.Fatalf("new run tested %q, want next", g.StartHead)
	}
}

// Reject limiting filing to items eligible for dispatch.
func TestJourneyFilingAfterMerge(t *testing.T) {
	f := setupJourney(t, plannedJourney, true, journeyConfig)
	recorder := &journeyBatchRecorder{state: filing.Filed}
	f.filer = recorder
	g := f.startJourney()
	f.repo.prs[0].Merged, f.repo.prs[0].State = true, "MERGED"
	f.repo.state = "CLOSED"
	f.judgeJourney(g, journeyFail, journeyBlocking+","+journeyNonblocking, faultJourneyVerdict)
	f.pass()
	f.pass()
	if run := f.requireJourneyRuns(journeyFailed, journeyPending)[0]; !run.issuesStand() || len(recorder.batches) != 1 {
		t.Fatalf("merged filing = %q after %d calls", run.Filing, len(recorder.batches))
	}
	f.journeyGrant(3)
}

// Reject invalid or truncated evidence at the real intake boundary for both
// targets that require an acceptance section and targets that use a plain body.
func TestJourneyFilingRendersForIntake(t *testing.T) {
	for _, section := range []string{"Done when", ""} {
		for _, name := range []string{"long descriptions", "unclosed fence", "control characters", "long call", "twenty surprises"} {
			t.Run(fmt.Sprintf("%s section %q", name, section), func(t *testing.T) {
				f := setupJourney(t, plannedJourney, true, journeyConfig)
				if section == "" {
					config := strings.Replace(fixtureTarget, "required_section = \"Done when\"", "", 1) + journeyLabels + journeyConfig
					if err := f.store.RecordTarget([]byte(config), defaultHead); err != nil {
						t.Fatal(err)
					}
				}
				api := f.useRealFiler()
				cfg, _, _ := f.store.Target()
				var report journeyReport
				var judgements []journeyJudgement
				var calls []apitransport.WorldCall
				count := 2
				if name == "twenty surprises" {
					count = 20
				}
				for i := 1; i <= count; i++ {
					n := strconv.Itoa(i)
					observed, expected, reason := "The runner timed out.", "The command finishes.", "The test host stopped responding."
					if name == "long descriptions" || name == "twenty surprises" {
						observed, expected, reason = strings.Repeat("界", 1000), strings.Repeat("e", 1000), strings.Repeat("r", 1500)
					}
					if name == "unclosed fence" {
						reason = "The runner logged this input:\n```text\ntimeout"
					}
					report.Surprises = append(report.Surprises, journeySurprise{Call: &n, Observed: observed, Expected: expected, Repeated: "no"})
					judgements = append(judgements, journeyJudgement{Surprise: i, Answer: "environment", Reason: reason})
					call := apitransport.WorldCall{Number: uint64(i), Position: "node", Kind: "user", Tool: "parse", Arguments: []string{"sample.txt"}}
					if i == 1 && name == "control characters" {
						call.Arguments = []string{"A\x7fB\x00C\nD"}
						call.TimedOut, call.Withheld, call.Refusal, call.Error = true, true, "no\x7f", "host\x00"
					}
					if i == 1 && name == "long call" {
						call.Arguments = []string{strings.Repeat("界", 9000)}
						call.Error = "host unreachable"
					}
					calls = append(calls, call)
				}
				run := journeyRun{Generation: 1, PR: 42, Head: "head"}
				draft := journeyDraft(run, "worker", report, calls, judgements, cfg, true)
				result, _, err := f.filer.File(t.Context(), filing.Batch{Source: run.PR, Home: issueNumber, Drafts: []filing.Draft{draft}})
				if err != nil || result.State != filing.Filed || len(api.Created) != 1 {
					t.Fatalf("filing = %+v, %v, created %d issues", result, err, len(api.Created))
				}
				body := api.Created[0].Body
				rendered := draft.Body.Markdown()
				if count := utf8.RuneCountInString(rendered); count > field.ProseCap {
					t.Fatalf("draft is %d runes, want at most %d", count, field.ProseCap)
				}
				if !strings.Contains(body, "The runner can execute the reported journey without the machine fault.") ||
					section != "" && !issues.HasSection(body, section) ||
					section == "" && strings.Contains(body, "**:**") {
					t.Fatalf("missing acceptance sentence: %s", body)
				}
				for i := 1; i <= count; i++ {
					if !strings.Contains(body, fmt.Sprintf("> Call %d (", i)) || !strings.Contains(body, fmt.Sprintf("> Surprise %d (", i)) {
						t.Fatalf("missing evidence %d: %s", i, body)
					}
				}
				if name == "long call" && !strings.Contains(body, `error "host unreachable"`) {
					t.Fatalf("long call hid the fault: %s", body)
				}
				if name == "control characters" {
					for _, want := range []string{`"A\x7fB\x00C\nD"`, `"timed out"`, `"withheld"`, `refusal "no\x7f"`, `error "host\x00"`} {
						if !strings.Contains(body, want) {
							t.Fatalf("missing %q in %s", want, body)
						}
					}
				}
			})
		}
	}
}
