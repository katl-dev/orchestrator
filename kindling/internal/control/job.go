package control

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

const updatingGitHub = "updating GitHub"

// job is one running job: what status shows of it and what it must carry
// across turns, a suspension and a restart. The scheduler creates it and reads
// it; the job function and the attempt runner write it.
type job struct {
	// Fixed before the job is visible to anything but its creator.
	issue     int  // windowJob for the window review
	slotted   bool // admitted holding a slot, which it keeps to its end
	remainder bool
	atCeiling bool
	risky     bool         // risk class observed when this job was admitted
	stage     string       // shared PR stage for the running job
	record    launchRecord // nil for the issue's own document
	Kind      string
	Started   time.Time

	// mu guards the fields below. It is taken after Kindling.mu, never before:
	// no method of job calls into Kindling. It is never held across I/O, a store
	// write, a channel operation or a callback.
	mu       sync.Mutex
	recovery bool
	// Role and Profile name the agent attempt in progress, empty between
	// attempts.
	Role     string
	Profile  string
	step     string
	attempts []time.Time
	snapshot issue.SuspendedJob
	runs     map[time.Time]*issue.StoredRun
	saved    map[string]any
	resume   *issue.SuspendedJob
	adopted  map[time.Time]bool
	launched []time.Time // attempts with a recorded launch
}

// noteRecorded remembers that the store holds a launch of an attempt.
func (j *job) noteRecorded(started time.Time) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.launched = append(j.launched, started)
}

func (j *job) recorded(started time.Time) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return slices.ContainsFunc(j.launched, started.Equal)
}

// showStep reports a mechanical step until its caller restores the previous
// one. A reconcile pass publishes through the same functions as a job but has
// no job to report on, so its nil job shows nothing.
func (j *job) showStep(text string) (restore func()) {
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

// jobActivity is what status shows of a job's own progress.
type jobActivity struct {
	role, profile string // empty between attempts
	step          string
}

func (j *job) activity() jobActivity {
	j.mu.Lock()
	defer j.mu.Unlock()
	return jobActivity{role: j.Role, profile: j.Profile, step: j.step}
}

// noteAttempt records the current role for status and remembers the job's
// checkpoint identities. A nil attempt marks the return to mechanical work.
func (j *job) noteAttempt(a *issue.Attempt) {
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

// checkpoints returns the start times of the attempts this job owns.
func (j *job) checkpoints() []time.Time {
	j.mu.Lock()
	defer j.mu.Unlock()
	return slices.Clone(j.attempts)
}

// stampPurpose records the job's replacement even if preparation fails before
// a model turn. An explicit purpose belongs to the attempt itself.
func (j *job) stampPurpose(rec *issue.Attempt) {
	if rec.Purpose != "" {
		return
	}
	j.mu.Lock()
	recovery := j.recovery
	j.mu.Unlock()
	switch {
	case recovery:
		rec.Purpose = issue.PurposeCeilingRecovery
	case j.remainder:
		rec.Purpose = issue.PurposeCeilingRemainder
	default:
		rec.Purpose = attemptPurpose(*rec)
	}
}

func (j *job) noteWork(work string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.snapshot.Work = work
}

// save keeps state for a successor. handover reads it.
func (j *job) save(key string, state any) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.saved == nil {
		j.saved = make(map[string]any)
	}
	j.saved[key] = state
}

func (j *job) noteRun(started time.Time, run *issue.StoredRun) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.runs == nil {
		j.runs = make(map[time.Time]*issue.StoredRun)
	}
	j.runs[started.UTC()] = run
}

// continues reports whether this job, before it has begun, is the one sj was
// suspended from.
func (j *job) continues(sj *issue.SuspendedJob) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return sj.Kind == j.Kind && sj.Expected == j.snapshot.Expected && sj.Work != "" && !predatesState(*sj)
}

// adopt makes the job the owner of what a suspended predecessor left.
func (j *job) adopt(sj *issue.SuspendedJob) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.resume, j.snapshot = sj, *sj
	j.runs = make(map[time.Time]*issue.StoredRun, len(sj.Attempts))
	j.adopted = make(map[time.Time]bool, len(sj.Attempts))
	for _, entry := range sj.Attempts {
		key := entry.Attempt.Started
		j.attempts = append(j.attempts, key)
		j.launched = append(j.launched, key)
		j.runs[key.UTC()] = entry.Run
	}
}

// resumedWork returns what a suspended predecessor left, if this job continues
// one.
func (j *job) resumedWork() (issue.SuspendedJob, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.resume == nil {
		return issue.SuspendedJob{}, false
	}
	return *j.resume, true
}

// adoptRun selects the first unadopted checkpoint for the role. Its stored
// profile wins over the profile the current job chose.
func (j *job) adoptRun(rec *issue.Attempt) (*issue.StoredRun, bool) {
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
			a.Purpose = attemptPurpose(a)
		}
		*rec = a
		return entry.Run, true
	}
	return nil, false
}

// handover returns what the job leaves for its successor. Call it only after
// the job function has returned, because save shares its state.
func (j *job) handover() (sj issue.SuspendedJob, attempts []time.Time, runs map[time.Time]*issue.StoredRun, err error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	sj = j.snapshot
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
