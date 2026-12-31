package controlplane

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/internal/buildidentity"
	"github.com/katl-dev/orchestrator/internal/spreadread"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/roles"
)

// ErrUnknownAttempt means the store holds no lease with that attempt ID.
var ErrUnknownAttempt = errors.New("unknown attempt")

const attemptGrantedCause = "granted"

// Grant holds the facts fixed when the control plane grants a lease.
type Grant struct {
	Runner         string        `json:"runner"`
	Grace          time.Duration `json:"grace"`
	WorkItem       string        `json:"work_item"`
	Role           string        `json:"role"`
	TemplateDigest string        `json:"template_digest"`
	Profile        string        `json:"profile"`
	WritesBranch   bool          `json:"writes_branch"`
	// Build identities describe the processes at grant, even after a reconnect.
	ControlPlaneBuild string `json:"control_plane_build"`
	RunnerBuild       string `json:"runner_build"`
	// Branch is the WorkItem's pull request branch that a passing round moves.
	Branch string `json:"branch"`
	// InitialBranchHead overrides the first branch compare when the checkout
	// starts from the default branch. An empty value expects an absent ref.
	InitialBranchHead *string `json:"initial_branch_head,omitempty"`
	// JourneyRequestGeneration identifies work on a missing spec, separate from delivery.
	JourneyRequestGeneration int64 `json:"journey_request_generation,omitempty"`
	// ReviewAttempt identifies the held reviewer result a checker was granted to verify.
	ReviewAttempt string `json:"review_attempt,omitempty"`
	// BriefPR and BriefPRHead identify the pull request the attempt concerns.
	// They are fixed with the grant even when the pull request changes later.
	BriefPR      int                    `json:"brief_pr,omitempty"`
	BriefPRHead  string                 `json:"brief_pr_head,omitempty"`
	Triage       *TriageInput           `json:"triage,omitempty"`
	Charged      []int                  `json:"charged"`
	StartHead    string                 `json:"start_head"`
	ReviewedHead string                 `json:"reviewed_head,omitempty"`
	Rates        map[string]agent.Price `json:"rates"`
	Inputs       LeaseInputs            `json:"inputs,omitempty"`
	// OpenIssues are the open issue matches listed for each checker finding.
	OpenIssues [][]int `json:"open_issues,omitempty"`
	// SpikeDependants are the spike's open dependants that an Investigator's
	// brief listed, and SpikeFiledByLoop whether the control loop filed the
	// spike. They are fixed with the grant, which settlement validates against.
	SpikeDependants  []SpikeDependant `json:"spike_dependants,omitempty"`
	SpikeFiledByLoop bool             `json:"spike_filed_by_loop,omitempty"`
}

// TriageInput binds a triage lease to the scope and stop shown in its brief.
// BriefPR and BriefPRHead on the same grant identify the open PR, if any.
type TriageInput struct {
	SourceRevision  string        `json:"source_revision"`
	RewriteRevision string        `json:"rewrite_revision,omitempty"`
	Plan            int64         `json:"plan,omitempty"`
	Stop            string        `json:"stop"`
	PRBase          string        `json:"pr_base,omitempty"`
	PriorMergedPRs  []int         `json:"prior_merged_prs,omitempty"`
	Mode            TriageMode    `json:"mode,omitempty"`
	Limits          *TriageLimits `json:"limits,omitempty"`
	// Nil is a legacy grant. An empty list records that no scope choice was offered.
	ScopeChoices []string `json:"scope_choices"`
}

type TriageMode string

const (
	TriageFinal      TriageMode = "final"
	TriageRestricted TriageMode = "restricted"
)

// TriageLimits records the filing origin and allowance before this grant.
// Ordinary triage has an empty mode, including grants made before accounting.
type TriageLimits struct {
	OriginKey      string              `json:"origin_key,omitempty"`
	Origin         issues.FilingOrigin `json:"origin"`
	OrdinaryUsed   int                 `json:"ordinary_used"`
	OrdinaryLimit  int                 `json:"ordinary_limit"`
	FinalLinksUsed int                 `json:"final_links_used"`
}

func (l TriageLimits) DivisionAllowance() issues.DivisionAllowance {
	return issues.DivisionAllowance{
		OrdinarySlotsRemaining: max(0, l.OrdinaryLimit-l.OrdinaryUsed),
		FinalLinksUsed:         l.FinalLinksUsed,
	}
}

// SpikeDependant is an open issue blocked by a spike. Title is empty when
// admission withheld it from the brief.
type SpikeDependant struct {
	Number int    `json:"number"`
	Title  string `json:"title,omitempty"`
}

// AttemptRecord holds the lease and its result. Pushes are read separately.
type AttemptRecord struct {
	Grant
	ID                  string                                     `json:"id"`
	Generation          int64                                      `json:"generation"`
	State               measures.State                             `json:"state"`
	Settlement          measures.Settlement                        `json:"settlement"`
	Outcome             measures.Outcome                           `json:"outcome"`
	Need                string                                     `json:"need"`
	Verdict             string                                     `json:"verdict"`
	Stop                string                                     `json:"stop"`
	Granted             time.Time                                  `json:"granted"`
	Renewed             time.Time                                  `json:"renewed"`
	Ended               time.Time                                  `json:"ended"`
	Usage               map[string]agent.Tokens                    `json:"usage"`
	UsageSequence       int64                                      `json:"usage_sequence"`
	UsageFinal          bool                                       `json:"usage_final"`
	Compactions         int                                        `json:"compactions"`
	CompactionsObserved bool                                       `json:"compactions_observed"`
	Loads               map[agent.LoadKind]map[string]agent.Tokens `json:"loads"`
	LoadsObserved       bool                                       `json:"loads_observed"`
	Session             string                                     `json:"session,omitempty"`
	Result              json.RawMessage                            `json:"result,omitempty"`
	// EnvironmentError is the log of a default-branch shell that did not
	// realise. Such an attempt never ran and counts against no limit.
	EnvironmentError string             `json:"environment_error,omitempty"`
	GateResult       *GateResult        `json:"gate_result,omitempty"`
	RebaseResult     *RebaseResult      `json:"rebase_result,omitempty"`
	SpreadResult     *spreadread.Report `json:"spread_result,omitempty"`
	Turns            []TurnRecord       `json:"turns,omitempty"`
}

// TurnRecord holds a rebase turn's own grant and latest accepted usage.
type TurnRecord struct {
	TurnGrant
	UsageSnapshot
	Final bool `json:"usage_final"`
}

// AttemptResult is the final report from a runner.
type AttemptResult struct {
	Kind                LeaseKind
	Outcome             measures.Outcome
	Need                string
	Verdict             string
	Usage               map[string]agent.Tokens
	UsageSequence       int64
	UsageFinal          bool
	Compactions         int
	CompactionsObserved bool
	Loads               map[agent.LoadKind]map[string]agent.Tokens
	LoadsObserved       bool
	Session             string
	Body                json.RawMessage
	EnvironmentError    string
	Gate                *GateResult
	Rebase              *RebaseResult
	Spread              *spreadread.Report
}

// RebaseResult records the answer from one mechanical rebase.
type RebaseResult struct {
	Status      string           `json:"status"`
	Commit      string           `json:"commit,omitempty"`
	Conflicts   []RebaseConflict `json:"conflicts,omitempty"`
	Omitted     int64            `json:"omitted,omitempty"`
	Log         string           `json:"log,omitempty"`
	Report      string           `json:"report,omitempty"`
	FixerFolded bool             `json:"fixer_folded,omitempty"`
}

type RebaseConflict struct {
	Path      string `json:"path"`
	Text      string `json:"text"`
	Truncated bool   `json:"truncated,omitempty"`
}

// PushKind distinguishes a passing round from a salvage copy.
type PushKind string

const (
	PushPassing PushKind = "passing"
	PushSalvage PushKind = "salvage"
)

// Push is a numbered report of a commit on the attempt ref.
type Push struct {
	AttemptID string
	Number    int64
	Commit    string
	Replaces  string
	Kind      PushKind
	// Environment is input to RecordPush. Pushes and pending pushes leave it
	// empty. CommitEnvironment reads the recorded identity by commit.
	Environment string
}

// PushOutcome records what happened to the WorkItem branch.
type PushOutcome string

const (
	PushPending       PushOutcome = "pending"
	PushMoved         PushOutcome = "moved"
	PushHeld          PushOutcome = "held"
	PushCompareFailed PushOutcome = "compare_failed"
)

// PushRecord holds the original push report and its recorded outcome.
type PushRecord struct {
	Push
	Outcome PushOutcome
}

type fenceFacts struct {
	state            measures.State
	stopped          bool
	writesBranch     bool
	generation       int64
	latestWriter     int64
	push             int64 // zero when judging a result
	highestOtherPush int64
}

func fenceAdmits(f fenceFacts) bool {
	if f.state != measures.StateOpen || f.stopped {
		return false
	}
	if f.push == 0 && !f.writesBranch {
		return true
	}
	return f.writesBranch && f.generation == f.latestWriter &&
		(f.push == 0 || f.push > f.highestOtherPush)
}

func maxGeneration(ctx context.Context, tx *sql.Tx, workItem string, writersOnly bool) (int64, error) {
	query := `SELECT COALESCE(MAX(json_extract(data, '$.generation')), 0)
		FROM attempts WHERE json_extract(data, '$.work_item') = ?`
	if writersOnly {
		query += " AND json_extract(data, '$.writes_branch') = 1"
	}
	var generation int64
	err := tx.QueryRowContext(ctx, query, workItem).Scan(&generation)
	return generation, err
}

func attemptFenceFacts(ctx context.Context, tx *sql.Tx, record AttemptRecord, push int64) (fenceFacts, error) {
	facts := fenceFacts{
		state:        record.State,
		stopped:      record.Stop != "",
		writesBranch: record.WritesBranch,
		generation:   record.Generation,
		push:         push,
	}
	if record.WritesBranch {
		latest, err := maxGeneration(ctx, tx, record.WorkItem, true)
		if err != nil {
			return fenceFacts{}, err
		}
		facts.latestWriter = latest
	}
	if push != 0 {
		// The report is already stored. Only other pushes can supersede it.
		if err := tx.QueryRowContext(ctx, `
			SELECT COALESCE(MAX(number), 0) FROM attempt_pushes
			WHERE attempt_id = ? AND number <> ?
		`, record.ID, push).Scan(&facts.highestOtherPush); err != nil {
			return fenceFacts{}, err
		}
	}
	return facts, nil
}

func readAttempt(ctx context.Context, q rowQuerier, id string) (AttemptRecord, error) {
	resource, err := readResource(ctx, q, Key{Kind: Attempt, ID: id})
	if err != nil {
		return AttemptRecord{}, err
	}
	if resource.Revision == 0 {
		return AttemptRecord{}, ErrUnknownAttempt
	}
	record, err := decodeAttempt(resource.Data)
	if err != nil {
		return AttemptRecord{}, fmt.Errorf("decode attempt %q: %w", id, err)
	}
	return record, nil
}

func decodeAttempt(data []byte) (AttemptRecord, error) {
	var record AttemptRecord
	if err := json.Unmarshal(data, &record); err != nil {
		return record, err
	}
	record.ControlPlaneBuild = buildidentity.Normalize(record.ControlPlaneBuild)
	record.RunnerBuild = buildidentity.Normalize(record.RunnerBuild)
	if record.Inputs.KindInputs == nil {
		var legacy struct {
			Gate *GateRun `json:"gate_run"`
			Onto string   `json:"onto"`
			Role string   `json:"role"`
		}
		if err := json.Unmarshal(data, &legacy); err != nil {
			return record, err
		}
		record.Inputs = LeaseInputs{legacyInputs(legacy.Gate, legacy.Onto, legacy.Role)}
	}
	return record, nil
}

// Attempt returns the store's record for the attempt.
func (s *Store) Attempt(ctx context.Context, id string) (AttemptRecord, error) {
	return readAttempt(ctx, s.db, id)
}

// Measure returns the recorded inputs used for usage and spend calculations.
func (r AttemptRecord) Measure() measures.Attempt {
	return measures.Attempt{
		ID:                  r.ID,
		Generation:          r.Generation,
		Role:                r.Role,
		Profile:             r.Profile,
		Issues:              r.Charged,
		State:               r.State,
		Settlement:          r.Settlement,
		Outcome:             r.Outcome,
		Need:                r.Need,
		Granted:             r.Granted,
		Ended:               r.Ended,
		Usage:               r.Usage,
		UsageSequence:       r.UsageSequence,
		UsageFinal:          r.UsageFinal,
		Rates:               r.Rates,
		Compactions:         r.Compactions,
		CompactionsObserved: r.CompactionsObserved,
		Loads:               r.Loads,
		LoadsObserved:       r.LoadsObserved,
	}
}

// SpendRecords returns ledger views for the attempt and for each reported turn.
// The turn views carry the parent attribution and lifecycle without counting as leases.
func (r AttemptRecord) SpendRecords() []AttemptRecord {
	if len(r.Turns) == 0 {
		return []AttemptRecord{r}
	}
	records := make([]AttemptRecord, 1, 1+len(r.Turns))
	records[0] = r
	for _, turn := range r.Turns {
		records = append(records, turn.spendRecord(r))
	}
	return records
}

func (t TurnRecord) spendRecord(parent AttemptRecord) AttemptRecord {
	parent.ID += "/" + t.Role
	parent.Inputs = LeaseInputs{RoleInputs{}}
	parent.Role, parent.Profile, parent.Rates = t.Role, t.Profile, t.Rates
	parent.Usage, parent.UsageSequence, parent.UsageFinal = t.Usage, t.Sequence, t.Final
	parent.Compactions, parent.CompactionsObserved = t.Compactions, t.CompactionsObserved
	parent.Loads, parent.LoadsObserved = t.Loads, t.LoadsObserved
	parent.WritesBranch = false
	parent.Turns, parent.RebaseResult = nil, nil
	return parent
}

func (s *Store) measureAttempts(ctx context.Context) ([]measures.Attempt, error) {
	records, err := s.Attempts(ctx)
	if err != nil {
		return nil, err
	}
	var attempts []measures.Attempt
	for _, record := range records {
		for _, view := range record.SpendRecords() {
			if leaseKinds[view.Kind()].measured {
				attempts = append(attempts, view.Measure())
			}
		}
	}
	return attempts, nil
}

// Attempts reads the current records in a stable order for spend sums.
func (s *Store) Attempts(ctx context.Context) ([]AttemptRecord, error) {
	return readAttempts(ctx, s.db)
}

// WorkItemAttempts returns the item's attempts in generation order.
func (s *Store) WorkItemAttempts(ctx context.Context, workItem string) ([]AttemptRecord, error) {
	return queryAttempts(ctx, s.db, `
		SELECT data FROM attempts WHERE json_extract(data, '$.work_item') = ?
		ORDER BY json_extract(data, '$.generation')
	`, workItem)
}

type attemptQuerier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func readAttempts(ctx context.Context, q attemptQuerier) ([]AttemptRecord, error) {
	return queryAttempts(ctx, q, "SELECT data FROM attempts ORDER BY id")
}

func queryAttempts(ctx context.Context, q attemptQuerier, query string, args ...any) ([]AttemptRecord, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var attempts []AttemptRecord
	for rows.Next() {
		var data []byte
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		record, err := decodeAttempt(data)
		if err != nil {
			return nil, fmt.Errorf("decode attempt record: %w", err)
		}
		attempts = append(attempts, record)
	}
	return attempts, rows.Err()
}

func (s *Store) commitAttempt(tx *sql.Tx, record AttemptRecord) error {
	if err := tx.Commit(); err != nil {
		return err
	}
	s.notify(Key{Kind: Attempt, ID: record.ID}, Key{Kind: WorkItem, ID: record.WorkItem})
	return nil
}

func updateAttempt(ctx context.Context, tx *sql.Tx, record AttemptRecord) error {
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "UPDATE attempts SET revision = revision + 1, phase = ?, data = ? WHERE id = ?",
		record.State, string(data), record.ID)
	return err
}

func transitionAttempt(ctx context.Context, tx *sql.Tx, record *AttemptRecord, state measures.State, cause string) error {
	previous := record.State
	record.State = state
	if err := updateAttempt(ctx, tx, *record); err != nil {
		return err
	}
	return appendPhaseEvent(ctx, tx, Key{Kind: Attempt, ID: record.ID}, string(previous), string(state), cause)
}

// GrantAttempt creates an open attempt and assigns its generation atomically.
// The caller checks whether a previous reconcile already granted the lease.
func (s *Store) GrantAttempt(ctx context.Context, grant Grant) (AttemptRecord, error) {
	return s.grantAttempt(ctx, grant, time.Now(), nil, nil, nil)
}

func validateGrant(grant Grant) error {
	if err := leaseKinds[grant.Kind()].validate(grant); err != nil {
		return err
	}
	if grant.WorkItem == "" {
		return errors.New("attempt grant requires a WorkItem and a role or gate")
	}
	if grant.WritesBranch && grant.Branch == "" {
		return errors.New("attempt grant that writes the branch requires its name")
	}
	return nil
}

// admit runs under the store mutex at commit, after prepare has checked the
// candidate's identity and space in the reply.
func (s *Store) grantAttempt(ctx context.Context, grant Grant, at time.Time, terms map[int]SpendTerms, prepare func(AttemptRecord) bool, admit func() bool) (AttemptRecord, error) {
	if err := validateGrant(grant); err != nil {
		return AttemptRecord{}, err
	}
	grant.ControlPlaneBuild = buildidentity.Normalize(grant.ControlPlaneBuild)
	grant.RunnerBuild = buildidentity.Normalize(grant.RunnerBuild)
	if grant.Inputs.KindInputs == nil {
		grant.Inputs = LeaseInputs{RoleInputs{}}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return AttemptRecord{}, err
	}
	defer func() { _ = tx.Rollback() }()

	generation, err := maxGeneration(ctx, tx, grant.WorkItem, false)
	if err != nil {
		return AttemptRecord{}, err
	}
	id, err := randomID()
	if err != nil {
		return AttemptRecord{}, fmt.Errorf("generate attempt ID: %w", err)
	}
	record := AttemptRecord{
		Grant:      grant,
		ID:         id,
		Generation: generation + 1,
		State:      measures.StateOpen,
		Granted:    at.UTC(),
	}
	if prepare != nil && !prepare(record) {
		return AttemptRecord{}, nil
	}
	if len(terms) != 0 {
		allowed, err := admitIssueSpend(ctx, tx, record, terms)
		if err != nil {
			return AttemptRecord{}, err
		}
		if !allowed {
			// The rejected grant has no ceiling fact. Keep any binding or
			// risk raise observed for grants that already exist.
			_, err := s.commitIfAdmitted(tx, admit)
			return AttemptRecord{}, err
		}
	}
	data, err := json.Marshal(record)
	if err != nil {
		return AttemptRecord{}, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO attempts (id, revision, phase, data) VALUES (?, 1, ?, ?)",
		id, record.State, string(data)); err != nil {
		return AttemptRecord{}, err
	}
	if err := appendPhaseEvent(ctx, tx, Key{Kind: Attempt, ID: id}, "", string(record.State), attemptGrantedCause); err != nil {
		return AttemptRecord{}, err
	}
	committed, err := s.commitIfAdmitted(tx, admit)
	if !committed {
		return AttemptRecord{}, err
	}
	s.notify(Key{Kind: Attempt, ID: record.ID}, Key{Kind: WorkItem, ID: record.WorkItem})
	return record, nil
}

// ExpireAttempt closes an open lease. Any later state makes a retry a no-op.
func (s *Store) ExpireAttempt(ctx context.Context, id string) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	record, err := readAttempt(ctx, tx, id)
	if err != nil || record.State != measures.StateOpen {
		return false, err
	}
	record.Ended = time.Now().UTC()
	if err := transitionAttempt(ctx, tx, &record, measures.StateExpired, "lease expired"); err != nil {
		return false, err
	}
	err = s.commitAttempt(tx, record)
	return err == nil, err
}

// EndAttempt records the first result and says whether to apply its effects.
// An ended attempt resumes from the stored result. A settled attempt needs
// only acknowledgement.
func (s *Store) EndAttempt(ctx context.Context, id string, result AttemptResult) (AttemptRecord, bool, error) {
	return s.endAttempt(ctx, id, result, nil)
}

// recordUsageRates fixes the rates of newly observed models alongside the
// accepted usage. Cumulative usage retains a key even for an unpriced model.
func recordUsageRates(record *AttemptRecord, usage map[string]agent.Tokens, rate func(Grant, string) (agent.Price, bool)) {
	if rate == nil {
		return
	}
	for model := range usage {
		if _, seen := record.Usage[model]; seen {
			continue
		}
		if _, priced := record.Rates[model]; priced {
			continue
		}
		if price, ok := rate(record.Grant, model); ok {
			if record.Rates == nil {
				record.Rates = make(map[string]agent.Price)
			}
			record.Rates[model] = price
		}
	}
}

func (s *Store) endAttempt(ctx context.Context, id string, result AttemptResult, rate func(Grant, string) (agent.Price, bool)) (AttemptRecord, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return AttemptRecord{}, false, err
	}
	defer func() { _ = tx.Rollback() }()

	record, err := readAttempt(ctx, tx, id)
	if err != nil {
		return AttemptRecord{}, false, err
	}
	def := leaseKinds[record.Kind()]
	if (result.Kind != "" && result.Kind != record.Kind()) ||
		(result.Spread != nil && def.validateResult == nil) ||
		(def.validateResult != nil && !def.validateResult(record.Grant, result)) {
		return AttemptRecord{}, false, ErrResultMismatch
	}
	switch record.State {
	case measures.StateEnded:
		return record, true, nil
	case measures.StateSettled:
		return record, false, nil
	case measures.StateOpen, measures.StateExpired:
	default:
		return AttemptRecord{}, false, fmt.Errorf("cannot end attempt in state %q", record.State)
	}

	facts, err := attemptFenceFacts(ctx, tx, record, 0)
	if err != nil {
		return AttemptRecord{}, false, err
	}
	apply := fenceAdmits(facts)
	if record.Role == roles.ArchitectureRole {
		if result.Outcome == measures.OutcomeDone || result.Outcome == measures.OutcomeStopped {
			if err := validateArchitectureReport(record, result); err != nil {
				slog.Warn("refused architectural judgment", "attempt", id, "error", err)
				result.Outcome, result.Need = measures.OutcomeFailed, ""
			}
		}
		result.Verdict = ""
	}
	record.Outcome = result.Outcome
	record.Need = result.Need
	record.Verdict = result.Verdict
	recordUsageRates(&record, result.Usage, rate)
	record.Usage = result.Usage
	record.UsageSequence = result.UsageSequence
	record.UsageFinal = result.UsageFinal
	record.Compactions = result.Compactions
	record.CompactionsObserved = result.CompactionsObserved
	record.Loads = result.Loads
	record.LoadsObserved = result.LoadsObserved
	record.Result = result.Body
	record.Session = result.Session
	record.EnvironmentError = result.EnvironmentError
	if apply && result.Outcome == measures.OutcomeDone {
		def.accept(&record, result)
	}
	// Expiry already sets the end time when a lease ends before its result arrives.
	if record.Ended.IsZero() {
		record.Ended = time.Now().UTC()
	}
	if err := transitionAttempt(ctx, tx, &record, measures.StateEnded, "result"); err != nil {
		return AttemptRecord{}, false, err
	}
	if !apply {
		record.Settlement = measures.SettlementFenced
		if err := transitionAttempt(ctx, tx, &record, measures.StateSettled, "fenced"); err != nil {
			return AttemptRecord{}, false, err
		}
	} else if def.settlesOnReport || record.Role == roles.DecisionRole {
		// The attempt row is the entire effect of a spread read or Decision ask.
		// A replay finds the settled row through the same lease ID and generation.
		record.Settlement = measures.SettlementApplied
		if err := transitionAttempt(ctx, tx, &record, measures.StateSettled, "applied"); err != nil {
			return AttemptRecord{}, false, err
		}
	}
	if err := s.commitAttempt(tx, record); err != nil {
		return AttemptRecord{}, false, err
	}
	return record, apply, nil
}

// SettleApplied marks an ended attempt's effects as complete.
// A repeated settlement leaves the record unchanged.
func (s *Store) SettleApplied(ctx context.Context, id string) (bool, error) {
	return s.settleApplied(ctx, id, "")
}

// SettleFailed applies a failed outcome when an ended result is rejected,
// preserving the reported result and usage. A repeated settlement is a no-op.
func (s *Store) SettleFailed(ctx context.Context, id string) (bool, error) {
	return s.settleApplied(ctx, id, measures.OutcomeFailed)
}

func (s *Store) settleApplied(ctx context.Context, id string, outcome measures.Outcome) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	record, err := readAttempt(ctx, tx, id)
	if err != nil {
		return false, err
	}
	switch record.State {
	case measures.StateSettled:
		return false, nil
	case measures.StateEnded:
	default:
		return false, fmt.Errorf("cannot settle applied attempt in state %q", record.State)
	}

	record.Settlement = measures.SettlementApplied
	if outcome != "" {
		record.Outcome = outcome
	}
	if err := transitionAttempt(ctx, tx, &record, measures.StateSettled, "applied"); err != nil {
		return false, err
	}
	err = s.commitAttempt(tx, record)
	return err == nil, err
}

// RecordPush commits a report before the caller can move the branch. A repeat
// is detected by the (attempt, number) key. A pending repeat can resume the
// move if the lease fence still admits it.
func (s *Store) RecordPush(ctx context.Context, push Push) (PushOutcome, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", false, err
	}
	defer func() { _ = tx.Rollback() }()

	record, err := readAttempt(ctx, tx, push.AttemptID)
	if err != nil {
		return "", false, err
	}
	var commit string
	var kind PushKind
	var outcome PushOutcome
	err = tx.QueryRowContext(ctx, `
		SELECT commit_hash, kind, outcome FROM attempt_pushes WHERE attempt_id = ? AND number = ?
	`, push.AttemptID, push.Number).Scan(&commit, &kind, &outcome)
	newPush := errors.Is(err, sql.ErrNoRows)
	switch {
	case newPush:
		kind = push.Kind
		now := time.Now().UnixNano()
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO attempt_pushes (attempt_id, number, commit_hash, replaces, kind, outcome, recorded_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)
		`, push.AttemptID, push.Number, push.Commit, push.Replaces, kind, PushPending, now); err != nil {
			return "", false, err
		}
		if kind == PushPassing && push.Environment != "" {
			// The push key detects a repeated report. The commit key keeps
			// the first identity if a later push names the same commit.
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO commit_environments (commit_hash, environment, recorded_at) VALUES (?, ?, ?)
				ON CONFLICT(commit_hash) DO NOTHING
			`, push.Commit, push.Environment, now); err != nil {
				return "", false, err
			}
		}
	case err != nil:
		return "", false, err
	case commit != push.Commit:
		const reason = "push number reused"
		if record.Stop == reason {
			return PushHeld, false, nil
		}
		record.Stop = reason
		if err := updateAttempt(ctx, tx, record); err != nil {
			return "", false, err
		}
		if err := s.commitAttempt(tx, record); err != nil {
			return "", false, err
		}
		return PushHeld, false, nil
	case outcome != PushPending:
		return outcome, false, nil
	}

	move := false
	if kind == PushPassing {
		facts, err := attemptFenceFacts(ctx, tx, record, push.Number)
		if err != nil {
			return "", false, err
		}
		move = fenceAdmits(facts)
	}
	if move && !newPush {
		return PushPending, true, nil
	}
	outcome = PushPending
	if !move {
		outcome = PushHeld
		if _, err := resolvePendingPush(ctx, tx, push.AttemptID, push.Number, outcome); err != nil {
			return "", false, err
		}
	}
	if err := s.commitAttempt(tx, record); err != nil {
		return "", false, err
	}
	return outcome, move, nil
}

// CommitEnvironment reads the first environment recorded by a passing push
// for commit. known is false if no identity was recorded.
func (s *Store) CommitEnvironment(ctx context.Context, commit string) (identity string, known bool, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT environment FROM commit_environments WHERE commit_hash = ?`, commit).Scan(&identity)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return identity, err == nil, err
}

func resolvePendingPush(ctx context.Context, tx *sql.Tx, attemptID string, number int64, outcome PushOutcome) (bool, error) {
	result, err := tx.ExecContext(ctx, `
		UPDATE attempt_pushes SET outcome = ? WHERE attempt_id = ? AND number = ? AND outcome = ?
	`, outcome, attemptID, number, PushPending)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	return changed != 0, err
}

// RecordPushOutcome resolves a pending push as moved, held or compare_failed.
// A retry finds the push already resolved and leaves its outcome unchanged.
// Only a failed compare stops the attempt.
func (s *Store) RecordPushOutcome(ctx context.Context, attemptID string, number int64, outcome PushOutcome) error {
	switch outcome {
	case PushMoved, PushHeld, PushCompareFailed:
	default:
		return fmt.Errorf("push outcome %q is not a resolution", outcome)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	record, err := readAttempt(ctx, tx, attemptID)
	if err != nil {
		return err
	}
	changed, err := resolvePendingPush(ctx, tx, attemptID, number, outcome)
	if err != nil || !changed {
		return err
	}
	const reason = "compare failed"
	if outcome == PushCompareFailed && record.Stop != reason {
		record.Stop = reason
		if err := updateAttempt(ctx, tx, record); err != nil {
			return err
		}
	}
	return s.commitAttempt(tx, record)
}

// PendingPush is a passing round whose branch move is not yet decided.
type PendingPush struct {
	Push
	Branch, ExpectedHead string
}

// pendingPushes lists the WorkItem's passing pushes awaiting a branch move,
// oldest attempt and lowest number first. A first move compares the recorded
// branch value when the runner checked out the default branch.
func (s *Store) pendingPushes(ctx context.Context, workItem string) ([]PendingPush, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT p.attempt_id, p.number, p.commit_hash, p.replaces, p.kind, COALESCE(json_extract(a.data, '$.branch'), ''),
			CASE WHEN p.replaces = json_extract(a.data, '$.start_head') AND NOT EXISTS (
				SELECT 1 FROM attempt_pushes previous
				WHERE previous.attempt_id = p.attempt_id AND previous.number < p.number AND previous.outcome = ?
			) THEN COALESCE(json_extract(a.data, '$.initial_branch_head'), p.replaces)
			ELSE p.replaces END
		FROM attempt_pushes p JOIN attempts a ON a.id = p.attempt_id
		WHERE p.outcome = ? AND p.kind = ? AND json_extract(a.data, '$.work_item') = ?
		ORDER BY json_extract(a.data, '$.generation'), p.number
	`, PushMoved, PushPending, PushPassing, workItem)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var pushes []PendingPush
	for rows.Next() {
		var push PendingPush
		if err := rows.Scan(&push.AttemptID, &push.Number, &push.Commit, &push.Replaces, &push.Kind, &push.Branch, &push.ExpectedHead); err != nil {
			return nil, err
		}
		pushes = append(pushes, push)
	}
	return pushes, rows.Err()
}

// pushAdmitted reports whether the lease fence still admits moving the
// branch to the push's commit.
func (s *Store) pushAdmitted(ctx context.Context, attemptID string, number int64) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	record, err := readAttempt(ctx, tx, attemptID)
	if err != nil {
		return false, err
	}
	facts, err := attemptFenceFacts(ctx, tx, record, number)
	if err != nil {
		return false, err
	}
	return fenceAdmits(facts), nil
}

// Pushes returns all recorded pushes in ascending number order.
func (s *Store) Pushes(ctx context.Context, attemptID string) ([]PushRecord, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT number, commit_hash, replaces, kind, outcome
		FROM attempt_pushes WHERE attempt_id = ? ORDER BY number
	`, attemptID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var pushes []PushRecord
	for rows.Next() {
		record := PushRecord{Push: Push{AttemptID: attemptID}}
		if err := rows.Scan(&record.Number, &record.Commit, &record.Replaces, &record.Kind, &record.Outcome); err != nil {
			return nil, err
		}
		pushes = append(pushes, record)
	}
	return pushes, rows.Err()
}

func (s *Store) renewAttempt(ctx context.Context, id string, at time.Time) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	record, err := readAttempt(ctx, tx, id)
	if err != nil || record.State != measures.StateOpen {
		return false, err
	}
	if !at.After(record.Renewed) {
		return true, nil
	}

	// A retry only advances the timestamp. The phase stays open, and the
	// Runner controller checks the new deadline when it next reconciles.
	record.Renewed = at.UTC()
	if err := updateAttempt(ctx, tx, record); err != nil {
		return false, err
	}
	err = tx.Commit()
	return err == nil, err
}

func (s *Store) openAttempts(ctx context.Context, runner string) ([]AttemptRecord, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, data FROM attempts WHERE phase = 'open' AND json_extract(data, '$.runner') = ?
	`, runner)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var records []AttemptRecord
	for rows.Next() {
		var id string
		var data []byte
		if err := rows.Scan(&id, &data); err != nil {
			return nil, err
		}
		record, err := decodeAttempt(data)
		if err != nil {
			return nil, fmt.Errorf("decode attempt %q: %w", id, err)
		}
		records = append(records, record)
	}
	return records, rows.Err()
}

func (s *Store) busyAttemptPhase(ctx context.Context, workItem, reviewAttempt string) (measures.State, error) {
	var phase measures.State
	err := s.db.QueryRowContext(ctx, `
		SELECT phase FROM attempts
		WHERE json_extract(data, '$.work_item') = ? AND phase IN ('open', 'ended')
		AND NOT (id = ? AND phase = 'ended')
		ORDER BY phase = 'ended' DESC LIMIT 1
	`, workItem, reviewAttempt).Scan(&phase)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return phase, err
}

// movePending reports whether the attempt is open and has a passing push whose
// branch move is not yet decided. Its result waits for that outcome: a result
// ends the attempt, and an ended attempt no longer admits a move.
func (s *Store) movePending(ctx context.Context, attemptID string) (bool, error) {
	var pending bool
	err := s.db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM attempt_pushes p JOIN attempts a ON a.id = p.attempt_id
			WHERE p.attempt_id = ? AND p.kind = ? AND p.outcome = ? AND a.phase = ?)
	`, attemptID, PushPassing, PushPending, measures.StateOpen).Scan(&pending)
	return pending, err
}
