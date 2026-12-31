package attempt

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// Job is one running job: what status shows of it and what it must carry
// across turns, a suspension and a restart. The scheduler creates it and reads
// it; the job function and the attempt runner write it.
type Job struct {
	// Fixed before the job is visible to anything but its creator.
	Issue       int  // a number no issue has for the window review
	Slotted     bool // admitted holding a slot, which it keeps to its end
	Remainder   bool
	AtCeiling   bool
	Recovery    bool // the grant is the ceiling's recovery
	Risky       bool // risk class observed when this job was admitted
	Delivery    *issues.SpendStep
	VerifyGrant func(context.Context, *ledger.Attempt) (jobs.GrantFacts, error)
	Stage       string // shared PR stage for the running job
	Record      Ledger // nil for the issue's own document
	Kind        string
	Started     time.Time

	// mu guards the fields below. It is taken after the loop's own lock, never
	// before: no method of Job calls back into the loop. It is never held across
	// I/O, a store write, a channel operation or a callback.
	mu sync.Mutex
	// Role and Profile name the agent attempt in progress, empty between
	// attempts.
	Role       string
	Profile    string
	step       string
	attempts   []time.Time
	Suspension issue.SuspendedJob
	runs       map[time.Time]*issue.StoredRun
	saved      map[string]any
	resume     *issue.SuspendedJob
	adopted    map[time.Time]bool
	launched   []time.Time // attempts with a recorded launch
}

// noteRecorded remembers that the store holds a launch of an attempt.
func (j *Job) noteRecorded(started time.Time) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.launched = append(j.launched, started)
}

func (j *Job) recorded(started time.Time) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return slices.ContainsFunc(j.launched, started.Equal)
}

// ShowStep reports a mechanical step until its caller restores the previous
// one. A reconcile pass publishes through the same functions as a job but has
// no job to report on, so its nil job shows nothing.
func (j *Job) ShowStep(text string) (restore func()) {
	if j == nil {
		return func() {}
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	previous := j.step
	j.step = text
	return func() {
		j.mu.Lock()
		defer j.mu.Unlock()
		j.step = previous
	}
}

// Activity is what status shows of a job's own progress.
type Activity struct {
	Role, Profile string // empty between attempts
	Step          string
}

func (j *Job) Activity() Activity {
	j.mu.Lock()
	defer j.mu.Unlock()
	return Activity{Role: j.Role, Profile: j.Profile, Step: j.step}
}

// NoteAttempt records the current role for status and remembers the job's
// checkpoint identities. A nil attempt marks the return to mechanical work.
func (j *Job) NoteAttempt(a *ledger.Attempt) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if a == nil {
		j.Role, j.Profile = "", ""
		j.step = "handling the agent's result"
		return
	}
	j.Role, j.Profile = a.Role, a.Profile
	if !slices.ContainsFunc(j.attempts, a.Started.Equal) {
		j.attempts = append(j.attempts, a.Started)
	}
}

// Checkpoints returns the start times of the attempts this job owns.
func (j *Job) Checkpoints() []time.Time {
	j.mu.Lock()
	defer j.mu.Unlock()
	return slices.Clone(j.attempts)
}

// StampPurpose records the job's replacement even if preparation fails before
// a model turn. An explicit purpose belongs to the attempt itself.
func (j *Job) StampPurpose(rec *ledger.Attempt) {
	if j.bindsDelivery(rec) {
		step := *j.Delivery
		rec.DeliveryGrant = &step
		if !rec.ChecksReview.IsZero() {
			step.Member = issues.SpendMember{Stage: issues.SpendChecker, Member: j.Delivery.Member.Member}
			step.Predecessor = ledger.TimeKey(rec.ChecksReview)
		}
		if r := rec.RebaseJob; r != nil {
			r.Predecessor = j.Delivery.Predecessor
			step.BaseTarget = r.Base
			switch rec.Role {
			case config.RoleResolver:
				step.Member.Stage = issues.SpendResolver
			case config.RoleFixer:
				step.Member.Stage = issues.SpendRebaseFixer
			}
			if step.Member.Stage != issues.SpendRebase {
				step.Predecessor = ledger.TimeKey(r.Started)
			}
		}
	}
	if rec.Purpose != "" {
		return
	}
	switch {
	case j.Recovery:
		rec.Purpose = ledger.PurposeCeilingRecovery
	case j.Remainder:
		rec.Purpose = ledger.PurposeCeilingRemainder
	default:
		rec.Purpose = ledger.GrantPurpose(*rec)
	}
}

// bindsDelivery reports whether rec is a new grant of the job's delivery. A
// recorded attempt keeps the binding of its first grant, including none. A
// resumed rebase without a pinned base has no binding to extend.
func (j *Job) bindsDelivery(rec *ledger.Attempt) bool {
	return j.Delivery != nil && rec.DeliveryGrant == nil && !rec.FailedPreparation() && !j.recorded(rec.Started) &&
		(j.Delivery.Member.Stage != issues.SpendRebase || rec.RebaseJob != nil)
}

func (j *Job) noteWork(work string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.Suspension.Work = work
}

// save keeps state for a successor. handover reads it.
func (j *Job) save(key string, state any) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.saved == nil {
		j.saved = make(map[string]any)
	}
	j.saved[key] = state
}

func (j *Job) noteRun(started time.Time, run *issue.StoredRun) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.runs == nil {
		j.runs = make(map[time.Time]*issue.StoredRun)
	}
	j.runs[started.UTC()] = run
}

// Continues reports whether this job, before it has begun, is the one sj was
// suspended from.
func (j *Job) Continues(sj *issue.SuspendedJob) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	if sj.Kind != j.Kind || sj.Expected != j.Suspension.Expected || sj.Work == "" {
		return false
	}
	for _, entry := range sj.Attempts {
		if prior := entry.Attempt.DeliveryGrant; prior != nil &&
			(j.Delivery == nil || j.Delivery.Sequence != prior.Sequence || j.Delivery.Binding != prior.Binding) {
			return false
		}
	}
	return true
}

// Adopt makes the job the owner of what a suspended predecessor left.
func (j *Job) Adopt(sj *issue.SuspendedJob) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.resume, j.Suspension = sj, *sj
	j.runs = make(map[time.Time]*issue.StoredRun, len(sj.Attempts))
	j.adopted = make(map[time.Time]bool, len(sj.Attempts))
	for _, entry := range sj.Attempts {
		key := entry.Attempt.Started
		j.attempts = append(j.attempts, key)
		j.launched = append(j.launched, key)
		j.runs[key.UTC()] = entry.Run
	}
}

// ResumedWork returns what a suspended predecessor left, if this job continues
// one.
func (j *Job) ResumedWork() (issue.SuspendedJob, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.resume == nil {
		return issue.SuspendedJob{}, false
	}
	return *j.resume, true
}

// adoptRun selects the first unadopted checkpoint for the role. Its stored
// profile wins over the profile the current job chose.
func (j *Job) adoptRun(rec *ledger.Attempt) (*issue.StoredRun, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.resume == nil {
		return nil, false
	}
	for _, entry := range j.resume.Attempts {
		a := entry.Attempt
		if j.adopted[a.Started] || a.Role != rec.Role {
			continue
		}
		j.adopted[a.Started] = true
		if a.Purpose == "" {
			a.Purpose = ledger.GrantPurpose(a)
		}
		*rec = a
		return entry.Run, true
	}
	return nil, false
}

// Handover returns what the job leaves for its successor. Call it only after
// the job function has returned, because save shares its state.
func (j *Job) Handover() (sj issue.SuspendedJob, attempts []time.Time, runs map[time.Time]*issue.StoredRun, err error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	sj = j.Suspension
	sj.State = maps.Clone(sj.State)
	for key, state := range j.saved {
		raw, err := json.Marshal(state)
		if err != nil {
			return sj, nil, nil, fmt.Errorf("save %q for the next run: %w", key, err)
		}
		if sj.State == nil {
			sj.State = make(map[string]json.RawMessage)
		}
		sj.State[key] = raw
	}
	return sj, slices.Clone(j.attempts), maps.Clone(j.runs), nil
}
