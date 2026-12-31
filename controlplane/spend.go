package controlplane

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/measures"
)

// Hold event identities are shared with the decisions service so allowance
// boundaries can be recovered from the same events that release a hold.
const (
	HoldPrefix        = "hold/"
	HoldReleasedPhase = "released"
)

// SpendHoldPrefix identifies spend hold reservations among Budget records.
const SpendHoldPrefix = "item/"

// SpendHold preserves the identity of a spend hold through publication and release.
type SpendHold struct {
	Seq     int
	Holding bool
}

// SpendHoldKey identifies the item record that tracks spend hold publication.
func SpendHoldKey(issue int) Key {
	return Key{Kind: Budget, ID: SpendHoldPrefix + strconv.Itoa(issue)}
}

// SpendTerms are the current limits and risk marks observed outside the store transaction.
type SpendTerms struct {
	Risky   bool
	Ceiling issues.DollarsByRisk
	Cap     float64
	HasCap  bool
}

// CeilingFact records the original binding and the single permitted risk raise.
type CeilingFact struct {
	FirstGrant    string
	InitialRisky  bool
	InitialAmount float64
	Risky         bool
	Amount        float64
}

// Charge identifies a priced attempt or turn and its share of the charge.
type Charge struct {
	AttemptID string
	Role      string
	Dollars   float64
	Inexact   []measures.Reason
}

// ChargedSpend contains an issue's total and the shares that make it up.
type ChargedSpend struct {
	Dollars float64
	Charges []Charge
}

// IssueSpend is the derived policy result and evidence for one allowance.
type IssueSpend struct {
	ChargedSpend
	Boundary int64
	Ceiling  *CeilingFact
	Outcome  issues.SpendOutcome
	hold     SpendHold
}

// ChargedShare prices the share of a spend view billed to each charged issue.
func ChargedShare(view AttemptRecord) (float64, []measures.Reason) {
	if len(view.Charged) == 0 {
		return 0, nil
	}
	dollars, inexact := measures.Spend(view.Measure(), nil)
	return dollars / float64(len(view.Charged)), inexact
}

// SumCharged totals the selected grants' shares and keeps each spend view as
// evidence. The inclusion rule receives the parent grant ID even for a turn.
func SumCharged(attempts []AttemptRecord, includes func(issue int, grantID string) bool) map[int]ChargedSpend {
	totals := make(map[int]ChargedSpend)
	for _, record := range attempts {
		for _, view := range record.SpendRecords() {
			share, inexact := ChargedShare(view)
			for _, issue := range view.Charged {
				if includes != nil && !includes(issue, record.ID) {
					continue
				}
				tally := totals[issue]
				tally.Dollars += share
				tally.Charges = append(tally.Charges, Charge{AttemptID: view.ID, Role: view.Role, Dollars: share, Inexact: inexact})
				totals[issue] = tally
			}
		}
	}
	return totals
}

// AssessIssueSpend reads the ledger and records missing ceiling facts for
// legacy grants and the first risk raise, if any.
func (s *Store) AssessIssueSpend(ctx context.Context, terms map[int]SpendTerms) (map[int]IssueSpend, error) {
	if len(terms) == 0 {
		return nil, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	items, err := assessIssueSpend(ctx, tx, terms)
	if err != nil {
		return nil, err
	}
	return items, tx.Commit()
}

func assessIssueSpend(ctx context.Context, tx *sql.Tx, terms map[int]SpendTerms) (map[int]IssueSpend, error) {
	attempts, err := readAttempts(ctx, tx)
	if err != nil {
		return nil, err
	}
	boundaries, err := allowanceBoundaries(ctx, tx)
	if err != nil {
		return nil, err
	}
	grants, err := attemptGrantSequences(ctx, tx)
	if err != nil {
		return nil, err
	}
	first := make(map[int]string)
	totals := SumCharged(attempts, func(issue int, id string) bool {
		if _, ok := terms[issue]; !ok {
			return false
		}
		sequence := grants[id]
		if reset := boundaries[issue]; reset != 0 && sequence <= reset {
			return false
		}
		if first[issue] == "" || sequence < grants[first[issue]] {
			first[issue] = id
		}
		return true
	})

	items := make(map[int]IssueSpend, len(terms))
	for issue, limit := range terms {
		item := IssueSpend{ChargedSpend: totals[issue], Boundary: boundaries[issue]}
		item.Ceiling, err = bindCeiling(ctx, tx, issue, item.Boundary, first[issue], limit)
		if err != nil {
			return nil, err
		}
		ceiling, cap := math.Inf(1), math.Inf(1)
		if item.Ceiling != nil {
			ceiling = item.Ceiling.Amount
		}
		if limit.HasCap {
			cap = limit.Cap
		}
		item.Outcome = issues.AssessSpend(item.Dollars, ceiling, cap)

		row, err := readResource(ctx, tx, SpendHoldKey(issue))
		if err != nil {
			return nil, err
		}
		if row.Revision != 0 {
			var hold SpendHold
			if err := json.Unmarshal(row.Data, &hold); err != nil {
				return nil, fmt.Errorf("decode spend hold for #%d: %w", issue, err)
			}
			item.hold = hold
		}
		items[issue] = item
	}
	return items, nil
}

// admitIssueSpend checks the outer cap before appending a grant. The ceiling
// fact for a new allowance commits with the grant, even before any usage.
func admitIssueSpend(ctx context.Context, tx *sql.Tx, attempt AttemptRecord, terms map[int]SpendTerms) (bool, error) {
	items, err := assessIssueSpend(ctx, tx, terms)
	if err != nil {
		return false, err
	}
	for _, item := range items {
		if item.hold.Holding || item.Outcome == issues.AtCap {
			return false, nil
		}
	}
	for _, issue := range attempt.Charged {
		item := items[issue]
		if item.Ceiling == nil {
			if _, err := bindCeiling(ctx, tx, issue, item.Boundary, attempt.ID, terms[issue]); err != nil {
				return false, err
			}
		}
	}
	return true, nil
}

// StartSpendHold reserves one publication identity if the item still reaches
// its cap. Rechecking in the write transaction observes intervening releases,
// resets and usage corrections. An existing reservation is returned as-is.
func (s *Store) StartSpendHold(ctx context.Context, issue int, terms SpendTerms) (IssueSpend, SpendHold, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return IssueSpend{}, SpendHold{}, err
	}
	defer func() { _ = tx.Rollback() }()

	items, err := assessIssueSpend(ctx, tx, map[int]SpendTerms{issue: terms})
	if err != nil {
		return IssueSpend{}, SpendHold{}, err
	}
	item := items[issue]
	hold := item.hold
	if hold.Holding || item.Outcome != issues.AtCap {
		return item, hold, tx.Commit()
	}
	key := SpendHoldKey(issue)
	row, err := readResource(ctx, tx, key)
	if err != nil {
		return IssueSpend{}, SpendHold{}, err
	}
	hold.Holding = true
	data, err := json.Marshal(hold)
	if err != nil {
		return IssueSpend{}, SpendHold{}, err
	}
	_, err = s.commitChange(ctx, tx, key, Change{ExpectedRevision: row.Revision, Phase: row.Phase, Data: data}, nil)
	item.hold = hold
	return item, hold, err
}

// SpendHeld reports whether a spend hold still has to finish publication or release.
func (item IssueSpend) SpendHeld() bool {
	return item.hold.Holding
}

func allowanceBoundaries(ctx context.Context, tx *sql.Tx) (map[int]int64, error) {
	boundaries, err := latestCounterResetSequences(ctx, tx)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT resource_id, sequence FROM events WHERE kind = ? AND resource_id GLOB ? AND to_phase = ?
			AND from_phase <> to_phase
	`, Decision, HoldPrefix+"*", HoldReleasedPhase)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id string
		var sequence int64
		if err := rows.Scan(&id, &sequence); err != nil {
			return nil, err
		}
		number, _, _ := strings.Cut(strings.TrimPrefix(id, HoldPrefix), "/")
		issue, err := strconv.Atoi(number)
		if err != nil || issue <= 0 {
			return nil, fmt.Errorf("invalid released hold %q", id)
		}
		boundaries[issue] = max(boundaries[issue], sequence)
	}
	return boundaries, rows.Err()
}

func bindCeiling(ctx context.Context, tx *sql.Tx, issue int, boundary int64, first string, terms SpendTerms) (*CeilingFact, error) {
	var fact CeilingFact
	err := tx.QueryRowContext(ctx, `
		SELECT first_grant, initial_risky, initial_dollars, risky, dollars
		FROM issue_ceilings WHERE issue = ? AND boundary = ?
	`, issue, boundary).Scan(&fact.FirstGrant, &fact.InitialRisky, &fact.InitialAmount, &fact.Risky, &fact.Amount)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if first == "" || terms.Ceiling.Ordinary == 0 {
			return nil, nil
		}
		amount := terms.Ceiling.Ordinary
		if terms.Risky {
			amount = terms.Ceiling.Risky
		}
		fact = CeilingFact{FirstGrant: first, InitialRisky: terms.Risky, InitialAmount: amount, Risky: terms.Risky, Amount: amount}
		// The allowance key makes first-grant and legacy observation binding
		// mutually exclusive, and retries read the binding already committed.
		_, err = tx.ExecContext(ctx, `
			INSERT INTO issue_ceilings (issue, boundary, first_grant, initial_risky, initial_dollars, risky, dollars)
			VALUES (?, ?, ?, ?, ?, ?, ?)
		`, issue, boundary, first, fact.InitialRisky, fact.InitialAmount, fact.Risky, fact.Amount)
	case err == nil && terms.Risky && !fact.Risky:
		fact.Risky = true
		fact.Amount = max(fact.Amount, terms.Ceiling.Risky)
		// The recorded risky class makes a repeat a no-op even if the raise
		// left the original dollar amount in place.
		_, err = tx.ExecContext(ctx, `
			UPDATE issue_ceilings SET risky = ?, dollars = ? WHERE issue = ? AND boundary = ?
		`, fact.Risky, fact.Amount, issue, boundary)
	}
	if err != nil {
		return nil, err
	}
	return &fact, nil
}
