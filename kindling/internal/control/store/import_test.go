package store_test

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	keyed "github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/store"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/roles"
)

// Rejects dropping fields or legacy usage, and rebuilding the cache without
// the addresses of displays on issues that have no startup work.
func TestImportPreservesEveryDocumentState(t *testing.T) {
	dir := t.TempDir()
	s := store.New(dir)
	t.Cleanup(func() { _ = s.Close() })
	start := time.Date(2026, 1, 2, 3, 4, 0, 0, time.UTC)
	pending := issue.Display{Destination: 7, Marker: "pending-key", Body: "Pending ledger", Pending: true}
	published := func(id int64) issue.Display {
		return issue.Display{
			ID:          id,
			Destination: 7,
			Marker:      fmt.Sprintf("key-%d", id),
			Body:        "Published record",
			URL:         fmt.Sprintf("https://example.invalid/comments/%d", id),
			CreatedAt:   start,
		}
	}
	ledgerDisplay := published(101)
	statement := ledger.Statement{
		Summary:  "Need a decision",
		Blocks:   "Delivery",
		Why:      "Requirement changed",
		Do:       "Confirm scope",
		Category: "requirement",
		Cause:    ledger.CauseNeed,
		Raised:   start,
		URL:      "https://example.invalid/statement",
	}
	followUp := issue.Draft{
		Key:            "verify-restart",
		Title:          "Verify restart",
		Body:           "Restart after import.",
		Kind:           "task",
		Areas:          []string{"area/control-plane"},
		Parent:         41,
		ParentDraft:    1,
		After:          []int{1},
		BlockedBy:      []int{45},
		Blocks:         []int{46},
		KindlingChange: true,
	}
	tokens := agent.Usage{Model: "model", Input: 20, Output: 8, CacheRead: 6, CacheWrite: 4}
	summary := "Implement the change"
	attempt := ledger.Attempt{
		Role:    config.RoleImplementer,
		Profile: "one/a/low",
		Session: "s1",
		Outcome: ledger.OutcomePushing,
		Detail:  "Checked",
		Rounds:  2,
		Plan:    true,
		Nit:     true,
		Head:    "new",
		From:    "old",
		EnvID:   "flake",
		Cost:    3,
		Started: start,
		Usage: []ledger.ModelUsage{{
			Tokens:        tokens,
			Price:         agent.Price{Input: 1, Output: 2, CacheRead: 3, CacheWrite: 4},
			FallbackModel: "fallback",
		}},
		SessionUsage: []agent.Usage{tokens},
		OtherModels:  []string{"fallback"},
		Triage: &ledger.Triage{
			Evidence:        "Observed failure",
			Action:          ledger.TriageChange,
			Reason:          "Scope changed",
			Issue:           41,
			Title:           "Follow-up",
			Body:            "Track the work.",
			Defect:          issue.DefectMerged,
			Guidance:        "Preserve the plan.",
			ReplacementBody: "Updated requirement",
			PRDisposition:   "keep",
			KindlingChange:  true,
		},
		Unchanged:     true,
		KeptPRSummary: &summary,
		KeptPRTitle:   "Extend the queue",
		PlanStarted:   start,
		TriageTarget:  &ledger.TriageTarget{SourceScope: "scope", Stop: "hold", PlanStarted: start, PR: 70, Head: "old"},
		ClosureFor:    start,
		Replan:        &ledger.ReplanCompletion{TriageStarted: start, Blocker: 41},
		Final:         true,
		Statement:     &statement,
		PR:            70,
	}
	pointer := published(114)
	pointer.Destination = 70
	requirementLink := published(117)
	requirementLink.Destination = 70
	nitLine := ledger.Location{Path: "kindling/main.go", Line: 6}
	reviewDraft := issue.Draft{Key: "review-finding-1", Title: "Verify restart", Body: "**Done when:** The runner resumes after import.", Kind: issue.DraftTask}
	reviewOrigin := issue.ReviewFollowUpOrigin{
		Head:      "old",
		Round:     1,
		Finding:   1,
		At:        ledger.Location{Path: "kindling/main.go", Line: 4},
		Exclusion: "capped-blocker",
	}
	filedRevision := filing.Revision(reviewDraft.Title, reviewDraft.Body)
	quote := "\t// Check it."
	pr := issue.PullRequestRecords{
		Labels:                []string{"kind/task", "area/control-plane"},
		LegacyClosingRecorded: true,
		Scouts: []issue.DisplayRecord[issue.ScoutReport]{{
			Value: issue.ScoutReport{
				Started:  start,
				Head:     "new",
				Searched: []string{"lease parser"},
				Candidates: []issue.Candidate{{
					Added: issue.Range{Path: "kindling/new.go", Line: 12, Lines: 3},
					Does:  "Parse a lease",
					Sites: []issue.Site{{
						At:      issue.Range{Path: "kindling/lease.go", Line: 4, Lines: 5},
						Does:    "Parse a lease",
						Used:    "Read stored leases",
						Differs: "Reports malformed fields",
					}},
				}},
			},
			Display: published(112),
		}},
		Architectures: []issue.DisplayRecord[time.Time]{{Value: start.Add(time.Minute), Display: published(113)}},
		Reviews: []issue.DisplayRecord[issue.Review]{{
			Value: issue.Review{
				PlanStarted:  start,
				Head:         "old",
				Verdict:      ledger.OutcomeApprove,
				Summary:      "Reviewed",
				Profile:      "two/b/low",
				Nits:         issue.ReviewNits{Status: issue.NitPending},
				ReviewerRole: config.RoleReviewer,
				Findings: []issue.Finding{
					{
						Location:      reviewOrigin.At,
						Severity:      issue.SeverityFollowUp,
						Body:          "Verify restart.",
						Ground:        "Restart changed",
						Carries:       1,
						Capped:        true,
						Draft:         &reviewDraft,
						DraftEvidence: &issue.ReviewDraftEvidence{Members: 1},
					},
					{
						Location:    nitLine,
						Severity:    issue.SeverityNit,
						Disposition: "nit",
						Body:        "Name the check.",
						Edits:       []issue.TemplateLineEdit{{At: nitLine, Text: &quote, Replace: []string{"\t// Check the lease."}}},
					},
				},
			},
			Display: published(102),
		}},
		MergeRequests:    []issue.DisplayRecord[issue.Ready]{{Value: issue.Ready{PlanStarted: start, Author: start}, Display: published(103)}},
		ReplanClosures:   []issue.DisplayRecord[time.Time]{{Value: start, Display: published(104)}},
		HoldPointers:     []issue.DisplayRecord[time.Time]{{Value: start, Display: pointer}},
		RequirementLinks: []issue.DisplayRecord[time.Time]{{Value: start, Display: requirementLink}},
		Interruptions:    []issue.MergeInterruption{{Head: "new", Added: start.Add(time.Minute), Group: "group", Cause: 42}},
	}
	carried := pr.Reviews[0].Value
	carried.Nits.Status = issue.NitMade
	push := donePush(2, 3, 2)
	push.Expected, push.Error = "old", "remote rejected"
	push.Carry = &issue.PushReview{PR: 70, Source: carried, Note: "The re-checker confirmed the listed edit."}
	push.Open = &issue.PullRequestText{Title: "Extend the queue", Summary: summary}
	epic := issues.IssueRef{Repository: "o/r", Number: 30}
	first := issues.IssueRef{Repository: "o/r", Number: 31}
	second := issues.IssueRef{Repository: "o/r", Number: 32}
	split := issue.EpicSplit{
		Source:     70,
		Batch:      followUp.Key,
		Key:        followUp.Key,
		Epic:       epic.Number,
		Placements: []issue.EpicPlacement{{Key: followUp.Key, Child: 41, Parent: epic.Number}},
		Snapshot: issues.SplitSnapshot{
			EpicPath:        []issues.IssueRef{epic},
			Home:            7,
			PendingChild:    issues.IssueRef{Repository: "o/r", Number: 41},
			RequiredSection: issue.DoneWhenName,
			BatchCap:        20,
			Members: []issues.SplitMember{
				{Issue: first, Parent: epic, Closed: true, Movable: true},
				{Issue: second, Parent: epic, Movable: true},
			},
		},
		Brief: "Group related children to make room.",
		Groups: []issues.SplitGroup{{
			Key:     "related",
			Title:   "Related work",
			Body:    "**Done when:** Both children are complete.",
			Members: []int{31, 32},
		}},
		Plan: issues.SplitPlan{
			Moves: []issues.SplitMove{
				{Child: first, OldParent: epic, GroupKey: "related"},
				{Child: second, OldParent: epic, GroupKey: "related"},
			},
			FreedPlaces: 1,
		},
		Applying:    true,
		Numbers:     map[string]int{"related": 43},
		Moved:       []int{31},
		Refused:     true,
		Refusals:    1,
		LastRefusal: "The second move was refused.",
	}
	completedSplit := split
	completedSplit.Moved, completedSplit.Attached = []int{31, 32}, []int{43}
	completedSplit.Refused = false
	prepare := issue.ReplacementPartKey(start, "prepare")
	publish := issue.ReplacementPartKey(start, "publish")
	replacement := &issue.ReplacementBatch{
		Grant:     start,
		Key:       prepare + "," + publish,
		Scope:     "saved-source-revision",
		Parent:    epic.Number,
		Milestone: 12,
		Origin:    issues.FilingOrigin{Generation: 2, SplitDepth: 2},
		Note:      "Replacement for issue 8.",
		Parts: []issue.ReplacementPart{
			{Draft: issue.Draft{Key: "prepare", Kind: issue.DraftTask, Title: "Prepare the queue", Body: "**Done when:** The queue is ready."}},
			{Draft: issue.Draft{Key: "publish", Kind: issue.DraftTask, Title: "Publish the queue", Body: "**Done when:** The queue is visible."}},
		},
		Creates: map[string]keyed.KeyedCreate{
			prepare: {IntentAt: start, ObjectID: 44},
			publish: {IntentAt: start, Unknown: true, NextAt: start.Add(time.Minute)},
		},
	}
	docs := []issue.Document{
		{
			EpicSplit:           &split,
			CompletedEpicSplits: []issue.EpicSplit{completedSplit},
			Ingest:              &issue.Ingestion{Asked: new(published(115)), Matched: 41, Done: true},
			Push:                push,
			Ledger: ledger.Ledger{
				Attempts: []ledger.Attempt{
					{Role: ledger.RoleKindling, Outcome: ledger.OutcomeCompleted, Completion: &ledger.Completion{PR: 69}, Started: start.Add(-time.Minute)},
					{Outcome: ledger.OutcomeDone, Started: start},
					attempt,
				},
				Writers: map[string]string{"old": "one/a/low"},
			},
			LedgerDisplay:     &ledgerDisplay,
			Plans:             []issue.DisplayRecord[issue.Plan]{{Value: issue.Plan{Started: start, Profile: "one/a/low", Text: "Keep the work."}, Display: published(105)}},
			Drafts:            []issue.DisplayRecord[issue.AttemptDrafts]{{Value: issue.AttemptDrafts{Started: start, Drafts: []issue.Draft{followUp}}, Display: published(106)}},
			Statements:        []issue.DisplayRecord[ledger.Statement]{{Value: statement, Display: published(107)}},
			Requirements:      []issue.DisplayRecord[time.Time]{{Value: start, Display: published(116)}},
			PullRequests:      map[int]issue.PullRequestRecords{70: pr},
			Blocked:           new(published(108)),
			Closing:           new(published(109)),
			Completing:        &issue.PendingCompletion{Completion: ledger.Completion{Decision: start}, Reopened: 1},
			MovedRequirements: &issue.Closing{Moved: []int{41}},
			ClosureAssessments: []issue.DisplayRecord[issue.ClosureResult]{{
				Value: issue.ClosureResult{
					Verdict: "close",
					Reason:  "Moved",
					Drafts:  []issue.Draft{followUp},
					Account: []issue.RequirementDisposition{{
						Quote:       "Verify restart",
						Disposition: "moved",
						Evidence:    "Tracked in 41",
						Issue:       41,
						Draft:       followUp.Key,
					}},
					Replacements: []issue.ClosureReplacement{{Issue: 41, Revision: "rev", Body: "Move the requirement."}},
				},
				Display: published(110),
			}},
			Duplicates:  []issue.Display{published(111)},
			Filed:       map[int]map[string]int{70: {followUp.Key: 41, "spread-lease": 42, reviewDraft.Key: 8}},
			SpreadPaths: map[int]map[string][]string{70: {"spread-lease": {"kindling/lease.go", "kindling/new.go", "kindling/store.go", "kindling/main.go"}}},
			SpreadMerges: map[int]issue.SpreadMerge{70: {
				Revision: "squash",
				Decisions: []spread.CheckedDecision{
					{
						Decision: "Register the lease",
						Sites: []spread.CheckedSite{
							{DecisionSite: roles.DecisionSite{Path: "kindling/lease.go", Line: 5}, Digest: "digest"},
						},
					},
				},
				Cohorts: map[string][]spread.HeadIdentity{"spread-lease": {{ID: "lease", Kind: spread.RepeatedEdit}}},
			}},
			ReviewFilings: map[int]map[string]issue.ReviewFiling{70: {
				reviewDraft.Key: {Origin: reviewOrigin, Revision: filedRevision},
			}},
		},
		{
			ReplacementBatch: replacement,
			Running:          []ledger.Attempt{{Role: config.RoleDesigner, Profile: "one/a/low", Started: start.Add(time.Minute)}},
			LedgerDisplay:    &pending,
			FiledReviewFollowUps: []issue.FiledReviewFollowUp{{
				SourcePR:  70,
				Key:       reviewDraft.Key,
				Origin:    reviewOrigin,
				Revision:  filedRevision,
				Exclusion: reviewOrigin.Exclusion,
			}},
		},
		{
			Suspended: &issue.SuspendedJob{
				State:    map[string]json.RawMessage{"brief": json.RawMessage(`"Apply the plan."`)},
				Kind:     "implement",
				Work:     "/state/work/issue-9/src",
				Head:     "base",
				Expected: "old",
				Brief:    "Apply the plan.",
				Attempts: []issue.SuspendedAttempt{{
					Attempt: ledger.Attempt{
						Role:         config.RoleImplementer,
						Profile:      "one/a/low",
						Started:      start.Add(2 * time.Minute),
						Session:      "s2",
						Rounds:       1,
						Cost:         3,
						SessionUsage: []agent.Usage{tokens},
					},
					Run: &issue.StoredRun{
						Session:      "s2",
						Result:       json.RawMessage(`{"status":"done"}`),
						SessionUsage: []agent.Usage{tokens},
					},
				}},
			},
		},
	}
	requirePopulatedFields(t, docs...)
	requirePopulatedFields(t, *docs[0].Ingest)
	requirePopulatedFields(t, docs[0].PullRequests[70])
	requirePopulatedFields(t, *docs[0].LedgerDisplay, *docs[1].LedgerDisplay)
	requirePopulatedFields(t, *docs[0].Push)
	requirePopulatedFields(t, *docs[0].Push.Carry)

	files := map[int][]byte{10: []byte(legacyLedgerDocument)}
	for i, doc := range docs {
		data, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		files[7+i] = data
	}
	writeLegacyStore(t, filepath.Join(dir, "store"), files)

	if created, count, err := s.Create("o/r"); err != nil || !created || count != len(files) {
		t.Fatalf("create = %t, %d documents, %v", created, count, err)
	}
	for n, original := range files {
		var source issue.Document
		if err := json.Unmarshal(original, &source); err != nil {
			t.Fatal(err)
		}
		want, err := json.Marshal(source)
		if err != nil {
			t.Fatal(err)
		}
		doc, err := s.Load(n)
		if err != nil {
			t.Fatal(err)
		}
		got, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("issue %d imported as %s, want %s", n, got, want)
		}
	}
	if _, err := s.Open("o/r"); err != nil {
		t.Fatal(err)
	}
	for id := int64(101); id <= 117; id++ {
		if !s.Published(id) {
			t.Errorf("published index is missing comment %d", id)
		}
	}
	if s.Published(0) {
		t.Error("published index includes a pending comment without an ID")
	}
}

// Reject leaving reservations for a wholly retired filing, or keeping a
// closure's parent reserved when its old account needs reassessment.
func TestStoreRetiresAcceptanceFilingReservations(t *testing.T) {
	s := store.New(t.TempDir())
	t.Cleanup(func() { _ = s.Close() })
	if _, _, err := s.Create("o/r"); err != nil {
		t.Fatal(err)
	}
	db := openTestDatabase(t, s.Path())
	t.Cleanup(func() { _ = db.Close() })
	started := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	const retired = `{"key":"old-acceptance","kind":"task","parent":20,"accepts":true}`
	const survivor = `{"key":"other-work","kind":"task","body":"Work.\n\n**Done when:** Done."}`
	doc := map[string]any{
		"ledger": ledger.Ledger{Attempts: []ledger.Attempt{{Started: started}}},
		"drafts": []map[string]any{{"value": map[string]any{
			"started": started,
			"drafts":  json.RawMessage("[" + retired + "]"),
		}}},
		"closure_assessments": []map[string]any{{
			"display": issue.Display{Marker: issue.KeyMarker(issue.KindClosure, ledger.TimeKey(started))},
			"value": map[string]any{
				"verdict": issue.ClosureClose,
				"reason":  "Transfer work",
				"account": []issue.RequirementDisposition{
					{Quote: "First requirement", Disposition: "draft", Draft: "old-acceptance"},
					{Quote: "Second requirement", Disposition: "draft", Draft: "other-work"},
				},
				"drafts": json.RawMessage("[" + retired + "," + survivor + "]"),
			},
		}},
	}
	if _, err := db.Exec("INSERT INTO issues(number, document) VALUES(7, ?)", marshal(t, doc)); err != nil {
		t.Fatal(err)
	}
	oldAuthor := store.Batch{Source: 70, Home: 7, Key: "old-acceptance"}
	oldKey, keptKey := issue.ClosureDraftKey(started, "old-acceptance"), issue.ClosureDraftKey(started, "other-work")
	oldClosure := store.Batch{Source: 7, Home: 7, Key: oldKey + "," + keptKey}
	if err := s.RegisterFiling(oldAuthor, []store.Endpoint{{Number: 20, Epic: true}, {Key: "old-acceptance"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterFiling(oldClosure, []store.Endpoint{{Number: 21, Epic: true}, {Key: oldKey}, {Key: keptKey, Number: 100}}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("PRAGMA user_version = 6"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Create("o/r"); err != nil {
		t.Fatal(err)
	}
	loaded, err := s.Load(7)
	if err != nil {
		t.Fatal(err)
	}
	if d := loaded.DraftsFor(started); d == nil || len(d.Drafts) != 0 {
		t.Fatalf("retired-only draft set = %+v", d)
	}
	assessment := loaded.ClosureAssessments[0].Value
	if len(assessment.Drafts) != 1 || answers.ValidateClosure(assessment, github.Issue{Body: "First requirement. Second requirement."}) == "" {
		t.Fatalf("obsolete closure account could still be applied: %+v", assessment)
	}
	for _, n := range []int{7, 20, 21} {
		if pending, err := s.PendingFiling(n); err != nil || pending {
			t.Errorf("#%d remains reserved: %t, %v", n, pending, err)
		}
	}
	current := store.Batch{Source: 7, Home: 7, Key: keptKey}
	if bindings, err := s.FilingBindings(current); err != nil || bindings[keptKey] != 100 {
		t.Errorf("surviving closure binding = %v, %v", bindings, err)
	}
}

func requirePopulatedFields[T any](t *testing.T, values ...T) {
	t.Helper()
	typ := reflect.TypeOf(values[0])
	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		if field.IsExported() && !slices.ContainsFunc(values, func(v T) bool {
			return !reflect.ValueOf(v).Field(i).IsZero()
		}) {
			t.Errorf("import fixture leaves %s.%s zero", typ.Name(), field.Name)
		}
	}
}

// Deliberate duplication: kindling/internal/control/store_test.go and
// record_test.go hold these for the tests that run kindling over a legacy
// store. Join them in a test support package if a third package needs one.

const legacyLedgerDocument = `{"ledger":{"attempts":[{
		"role":"implementer","profile":"one/a/low","session":"s1","outcome":"done",
		"cost":12.5,"started":"2026-12-06T00:00:00Z",
		"session_usage":[{"model":"m","input":90,"output":4,"cache_read":5,"cache_write":6}]
	}]}}`

func writeLegacyStore(t *testing.T, dir string, documents map[int][]byte) {
	t.Helper()
	issues := filepath.Join(dir, "issues")
	if err := os.MkdirAll(issues, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "store.json"), []byte(`{"repository":"o/r","version":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for n, data := range documents {
		if err := os.WriteFile(filepath.Join(issues, fmt.Sprintf("%d.json", n)), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func openTestDatabase(t *testing.T, path string) *sql.DB {
	t.Helper()
	dsn := url.URL{Scheme: "file", Path: path, RawQuery: "mode=rw"}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func marshal(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// donePush records the outcome a checked push will settle to once it lands.
func donePush(start, end, attempt int) *issue.PendingPush {
	return &issue.PendingPush{Start: start, End: end, Attempt: attempt, Outcome: ledger.OutcomeDone}
}
