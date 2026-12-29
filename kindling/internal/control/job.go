package control

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"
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
	risky     bool   // risk class observed when this job was admitted
	stage     string // shared PR stage for the running job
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
	snapshot suspendedJob
	runs     map[time.Time]*storedRun
	saved    map[string]any
	resume   *suspendedJob
	adopted  map[time.Time]bool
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
func (j *job) noteAttempt(a *Attempt) {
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
func (j *job) stampPurpose(rec *Attempt) {
	if rec.Purpose != "" {
		return
	}
	j.mu.Lock()
	recovery := j.recovery
	j.mu.Unlock()
	switch {
	case recovery:
		rec.Purpose = purposeCeilingRecovery
	case j.remainder:
		rec.Purpose = purposeCeilingRemainder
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

// noteDelivery remembers the inputs of an author's rounds. brief is the first
// turn's text, which d's own brief is only part of.
func (j *job) noteDelivery(d delivery, brief, startingTree string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.snapshot.Work, j.snapshot.Expected, j.snapshot.Brief = d.work, d.expected, brief
	j.snapshot.Conflicted, j.snapshot.Files, j.snapshot.Dependants = d.conflicted, d.files, d.dependants
	j.snapshot.StartingTree = startingTree
}

func (j *job) noteDesignFix(phase *suspendedDesignFix) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.snapshot.DesignFix = phase
}

// noteRebase remembers a rebase in progress. The job function keeps updating
// phase without the lock, so phase may be read only once that function has
// returned.
func (j *job) noteRebase(work string, phase *suspendedRebase, conflicted []string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.snapshot.Work, j.snapshot.Rebase, j.snapshot.Conflicted = work, phase, conflicted
	// A clean rebase never reaches the author, so its mechanical turns
	// must leave the author's replacement available.
	if phase.Clean && phase.Escalated {
		j.recovery = false
	}
}

func (j *job) noteRun(started time.Time, run *storedRun) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.runs == nil {
		j.runs = make(map[time.Time]*storedRun)
	}
	j.runs[started.UTC()] = run
}

// continues reports whether this job, before it has begun, is the one sj was
// suspended from.
func (j *job) continues(sj *suspendedJob) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return sj.Kind == j.Kind && sj.Expected == j.snapshot.Expected && sj.Work != ""
}

// adopt makes the job the owner of what a suspended predecessor left.
func (j *job) adopt(sj *suspendedJob) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.resume, j.snapshot = sj, *sj
	j.runs = make(map[time.Time]*storedRun, len(sj.Attempts))
	j.adopted = make(map[time.Time]bool, len(sj.Attempts))
	for _, entry := range sj.Attempts {
		key := entry.Attempt.Started
		j.attempts = append(j.attempts, key)
		j.runs[key.UTC()] = entry.Run
	}
}

// resumedWork returns what a suspended predecessor left, if this job continues
// one.
func (j *job) resumedWork() (suspendedJob, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.resume == nil {
		return suspendedJob{}, false
	}
	return *j.resume, true
}

// adoptRun selects the first unadopted checkpoint for the role. Its stored
// profile wins over the profile the current job chose.
func (j *job) adoptRun(rec *Attempt) (*storedRun, bool) {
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
// the job function has returned, because noteRebase and save share their state.
func (j *job) handover() (sj suspendedJob, attempts []time.Time, runs map[time.Time]*storedRun, err error) {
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
