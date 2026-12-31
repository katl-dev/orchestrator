package release

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/target"
)

// DispatchStep is the release step the controller expects the workflow to take.
type DispatchStep string

const (
	CutStep        DispatchStep = "cut"
	CredentialStep DispatchStep = "credential"
	CandidateStep  DispatchStep = "candidate"
	FinalStep      DispatchStep = "final"
)

type dispatchOutcome string

const (
	dispatchPassed dispatchOutcome = "passed"
	dispatchFailed dispatchOutcome = "failed"
)

var errRetryHeadChanged = errors.New("release branch head changed before retry")

// Dispatch records the intended workflow and its outcome. Append a dispatch
// with a zero Create to let the controller start it on its next pass.
type Dispatch struct {
	Workflow   string               `json:"workflow"`
	Ref        string               `json:"ref"`
	Inputs     map[string]string    `json:"inputs,omitempty"`
	Version    string               `json:"version"`
	Step       DispatchStep         `json:"step"`
	Head       string               `json:"head"`
	Create     github.KeyedCreate   `json:"create"`
	RunHead    string               `json:"run_head,omitempty"`
	RunURL     string               `json:"run_url,omitempty"`
	Completed  bool                 `json:"completed,omitempty"`
	Conclusion string               `json:"conclusion,omitempty"`
	Jobs       []github.WorkflowJob `json:"jobs,omitempty"`
	Outcome    dispatchOutcome      `json:"outcome,omitempty"`
	FoundHead  string               `json:"found_head,omitempty"`
	Retry      bool                 `json:"retry,omitempty"`
	Judgement  *RunJudgement        `json:"judgement,omitempty"`
}

func (d Dispatch) head() string {
	return cmp.Or(d.RunHead, d.Head)
}

func (d Dispatch) publish() bool {
	return d.Step == CandidateStep || d.Step == FinalStep
}

func (d Dispatch) pending() bool {
	return !d.Completed
}

// appendDispatch serializes unresolved intents within a release on a
// workflow and ref so their lookups cannot adopt each other's runs.
func (rec *Record) appendDispatch(dispatch Dispatch) bool {
	for _, existing := range rec.Dispatches {
		if existing.Workflow == dispatch.Workflow && existing.Ref == dispatch.Ref && existing.Create.ObjectID == 0 {
			return false
		}
	}
	rec.Dispatches = append(rec.Dispatches, dispatch)
	return true
}

// CredentialsPassed reports whether the verified cut has a successful
// credential dispatch for every configured workflow in this version.
func (rec Record) CredentialsPassed(workflows []target.ReleaseWorkflow) bool {
	if !rec.CutVerified {
		return false
	}
	for _, workflow := range workflows {
		if !slices.ContainsFunc(rec.Dispatches, func(d Dispatch) bool {
			return d.Step == CredentialStep && d.Version == rec.Version &&
				d.Workflow == workflow.Workflow && d.Outcome == dispatchPassed
		}) {
			return false
		}
	}
	return true
}

// dispatchForRun returns the index that already owns a run, or -1.
func (rec *Record) dispatchForRun(id int64) int {
	for i := range rec.Dispatches {
		if rec.Dispatches[i].Create.ObjectID == id {
			return i
		}
	}
	return -1
}

// FinalDispatch identifies the controller's final for this version and commit.
// appID is the GitHub account ID of the App's bot.
func (rec *Record) FinalDispatch(run github.WorkflowRun, version, commit string, appID int64) *Dispatch {
	if run.ID <= 0 || commit == "" || run.HeadSHA != commit {
		return nil
	}
	owner := rec.dispatchForRun(run.ID)
	for i := range rec.Dispatches {
		dispatch := &rec.Dispatches[i]
		if dispatch.Step != FinalStep || dispatch.Version != version || dispatch.Head != commit {
			continue
		}
		if owner == i {
			// A recorded ID is enough: a re-run by a maintainer replaces the
			// triggering actor of the run the App dispatched.
			return dispatch
		}
		if owner >= 0 {
			continue
		}
		create := dispatch.Create
		mayHaveLostResponse := !create.IntentAt.IsZero() &&
			(!create.RepeatedAt.IsZero() || create.ObjectID == 0 && !create.Refused)
		if mayHaveLostResponse && run.AppDispatch(appID, dispatch.Workflow, dispatch.Ref, create.LookupSince()) {
			return dispatch
		}
	}
	return nil
}

func (r reconciler) stepRuns(ctx context.Context, rec *storedRelease, dispatchBlocked bool) (time.Duration, error) {
	var after time.Duration
	var result error
	for i, dispatch := range rec.Dispatches {
		if !dispatch.pending() {
			continue
		}
		switch {
		case dispatch.Create.ObjectID != 0:
			result = errors.Join(result, r.readRun(ctx, rec, i))
		case !dispatchBlocked:
			delay, err := r.stepDispatch(ctx, rec, i)
			after = controlplane.Sooner(after, delay)
			result = errors.Join(result, err)
		}
	}
	return after, result
}

func (r reconciler) stepDispatch(ctx context.Context, rec *storedRelease, i int) (time.Duration, error) {
	const kind = "workflow-dispatch"
	key := rec.Key + ":" + strconv.Itoa(i)
	dispatch := rec.Dispatches[i]
	now := r.now()
	progress, err := dispatch.Create.Step(ctx, now, kind, key, github.Scope{
		Repeat:        dispatch.Create.RepeatedAt.IsZero(),
		KeepObserving: true,
		Prepare: func(ctx context.Context) error {
			if !dispatch.Retry {
				return nil
			}
			head, err := r.client.BranchHead(ctx, dispatch.Ref)
			if err == nil && head != dispatch.Head {
				return errRetryHeadChanged
			}
			return err
		},
		Lookup: func(ctx context.Context) ([]github.Keyed, error) {
			runs, err := r.client.AppWorkflowRuns(ctx, dispatch.Workflow, dispatch.Ref, dispatch.Create.LookupSince())
			if err != nil {
				return nil, err
			}
			return r.unclaimedRuns(ctx, runs, kind, key)
		},
		Create: func(ctx context.Context) (int64, error) {
			// This intent can repeat once after a window of empty lookups.
			return r.client.DispatchWorkflow(ctx, dispatch.Workflow, dispatch.Ref, dispatch.Inputs)
		},
		Save: func(ctx context.Context) error {
			dispatch.Create.DelayRefusal(now, interval)
			return r.saveDispatch(ctx, rec, i, dispatch, "")
		},
	})
	if errors.Is(err, errRetryHeadChanged) {
		dispatch.Completed = true
		dispatch.Judgement = &RunJudgement{Followed: followedSuperseded}
		return 0, r.saveDispatch(ctx, rec, i, dispatch, "queued retry superseded by a changed branch head")
	}
	if err != nil {
		return progress.After, fmt.Errorf("dispatch %s on %s: %w", dispatch.Workflow, dispatch.Ref, err)
	}
	if progress.Done {
		// Once a run is named, completion is read by ID.
		return 0, nil
	}
	return progress.After, nil
}

func (r reconciler) unclaimedRuns(ctx context.Context, runs []github.WorkflowRun, kind, key string) ([]github.Keyed, error) {
	if len(runs) == 0 {
		return nil, nil
	}
	releases, err := listReleases(ctx, r.store)
	if err != nil {
		return nil, err
	}
	var found []github.Keyed
	for _, run := range runs {
		// The observation window can include a previous release's run.
		if !slices.ContainsFunc(releases, func(rec storedRelease) bool { return rec.dispatchForRun(run.ID) >= 0 }) {
			found = append(found, github.Keyed{ID: run.ID, Kind: kind, Key: key})
		}
	}
	return found, nil
}

func (r reconciler) readRun(ctx context.Context, rec *storedRelease, i int) error {
	dispatch := rec.Dispatches[i]
	id := dispatch.Create.ObjectID
	run, err := r.client.WorkflowRun(ctx, id)
	if err != nil {
		return fmt.Errorf("read workflow run %d: %w", id, err)
	}
	if run.Status != "completed" {
		return nil
	}
	jobs, err := r.client.WorkflowJobs(ctx, id)
	if err != nil {
		return fmt.Errorf("read jobs for workflow run %d: %w", id, err)
	}
	dispatch.RunHead = run.HeadSHA
	dispatch.RunURL = run.URL
	dispatch.Completed = true
	dispatch.Conclusion = run.Conclusion
	dispatch.Jobs = jobs
	// The completed flag and the event commit with the outcome. A later
	// pass skips a completed dispatch and cannot record the event again.
	return r.saveDispatch(ctx, rec, i, dispatch, fmt.Sprintf("workflow run %d completed with %s", id, run.Conclusion))
}

func (r reconciler) saveDispatch(ctx context.Context, rec *storedRelease, i int, dispatch Dispatch, cause string) error {
	previous := rec.Dispatches[i]
	rec.Dispatches[i] = dispatch
	if err := rec.save(ctx, r.store, Phase(rec.row.Phase), cause); err != nil {
		// Later dispatches and phase writes in this pass use the last saved row.
		rec.Dispatches[i] = previous
		return err
	}
	return nil
}

// RequeueRuns wakes every release that is still following a dispatch.
func RequeueRuns(ctx context.Context, store *controlplane.Store) error {
	releases, err := listReleases(ctx, store)
	if err != nil {
		return err
	}
	for _, rec := range releases {
		if slices.ContainsFunc(rec.Dispatches, Dispatch.pending) {
			store.Requeue(rec.key())
		}
	}
	return nil
}
