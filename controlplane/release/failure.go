package release

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"
	"unicode"

	"github.com/katl-dev/orchestrator/controlplane/control"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/judge"
	"github.com/katl-dev/orchestrator/controlplane/logread"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/target"
)

const abandonmentComment = "release-abandonment"

type issueFiler interface {
	FileReleaseBlocker(context.Context, Blocker) (BlockerResult, time.Duration, error)
	OriginSource(github.Issue, int64) int
}

type Blocker struct {
	Source   int
	Key      string
	Title    field.Line
	Body     field.Prose
	Priority string
}

type BlockerResult struct {
	Issue   int
	Refused bool
}

func (r reconciler) followJudgement(ctx context.Context, cfg target.Config, rec *storedRelease, index int, d Dispatch) (time.Duration, error) {
	switch d.Judgement.Answer {
	case "flake", "environment":
		return r.retryRun(ctx, cfg, rec, index, d)
	case "spent":
		j := *d.Judgement
		j.Followed = followedAbandon
		previous := rec.Dispatches[index]
		rec.Dispatches[index].Judgement = &j
		rec.Abandonment = &Abandonment{Version: d.Version, Reason: j.Reason}
		if err := rec.save(ctx, r.store, Abandoned, "release version abandoned"); err != nil {
			rec.Dispatches[index] = previous
			rec.Abandonment = nil
			return 0, err
		}
		return 0, nil
	case "real":
		return r.fileRunBlocker(ctx, cfg, rec, index, d)
	default:
		return 0, fmt.Errorf("unknown workflow failure verdict %q", d.Judgement.Answer)
	}
}

func (r reconciler) retryRun(ctx context.Context, cfg target.Config, rec *storedRelease, index int, d Dispatch) (time.Duration, error) {
	for _, other := range rec.Dispatches {
		if other.Retry && other.publish() && other.Version == d.Version && other.Head == d.head() {
			return r.fileRunBlocker(ctx, cfg, rec, index, d)
		}
	}
	for _, other := range rec.Dispatches {
		// An unresolved intent can still adopt its run. Two intents for the
		// same workflow and ref could claim one another's run after a lost reply.
		if other.Workflow == d.Workflow && other.Ref == d.Ref && other.Create.ObjectID == 0 && !other.Completed {
			return 0, nil
		}
	}
	head, err := r.client.BranchHead(ctx, d.Ref)
	if err != nil {
		return 0, err
	}
	j := *d.Judgement
	d.Judgement = &j
	if head != d.head() {
		j.Followed = followedSuperseded
		return 0, r.saveDispatch(ctx, rec, index, d, fmt.Sprintf("workflow run %d retry superseded by a changed branch head", d.Create.ObjectID))
	}
	inputs := maps.Clone(d.Inputs)
	delete(inputs, cfg.Release.Publish.RetryInput)
	if !j.Refusal {
		if inputs == nil {
			inputs = make(map[string]string)
		}
		inputs[cfg.Release.Publish.RetryInput] = judge.EvidencePrefix(j.Reason, field.ProseCap)
	}
	retry := Dispatch{
		Workflow: d.Workflow,
		Ref:      d.Ref,
		Inputs:   inputs,
		Version:  d.Version,
		Step:     d.Step,
		Head:     head,
		Retry:    true,
	}
	previous := rec.Dispatches[index]
	j.Followed = followedRetry
	rec.Dispatches[index] = d
	rec.Dispatches = append(rec.Dispatches, retry)
	// The retry and its predecessor's outcome are committed together.
	if err := rec.save(ctx, r.store, Phase(rec.row.Phase), fmt.Sprintf("workflow run %d retry queued", d.Create.ObjectID)); err != nil {
		rec.Dispatches = rec.Dispatches[:len(rec.Dispatches)-1]
		rec.Dispatches[index] = previous
		return 0, err
	}
	return 0, nil
}

func (r reconciler) stepAbandonment(ctx context.Context, rec *storedRelease, issue github.Issue, held bool) (time.Duration, error) {
	a := *rec.Abandonment
	now := r.now()
	n := int(rec.Issue.ObjectID)
	save := func(cause string) error {
		previous := rec.Abandonment
		checkpoint := a
		rec.Abandonment = &checkpoint
		if err := rec.save(ctx, r.store, Abandoned, cause); err != nil {
			rec.Abandonment = previous
			return err
		}
		return nil
	}
	if !a.Closed && issue.State == "CLOSED" {
		a.Closed = true
		if err := save("abandoned release issue closure observed"); err != nil {
			return 0, err
		}
	}
	// Once a comment is checkpointed, its stray watch can finish even
	// after the issue has been closed or held.
	if !a.Comment.Watching(now) && (a.Closed || held || issue.State != "OPEN") {
		return 0, nil
	}
	key := rec.Key + "/" + a.Version
	comment := a.Comment
	progress, err := comment.Step(ctx, now, abandonmentComment, key, github.Scope{
		Repeat: true,
		Lookup: func(ctx context.Context) ([]github.Keyed, error) {
			return github.MarkedComments(ctx, r.client, n, issues.ToolPrefix, abandonmentComment)
		},
		Create: func(ctx context.Context) (int64, error) {
			// The App's marker identifies a closing comment whose response was lost.
			body := fmt.Sprintf("Version %s was abandoned because the release workflow refused it.\n\n%s\n\n%s",
				field.Neutralise(a.Version), field.Neutralise(judge.EvidencePrefix(a.Reason, field.ProseCap)),
				issues.Marker(issues.ToolPrefix, abandonmentComment, key))
			return r.client.CreateComment(ctx, n, body)
		},
		Delete: r.client.DeleteComment,
		Retired: func(ctx context.Context, _, _ string, id int64, delay time.Duration) error {
			_, err := r.store.RecordEventOnce(ctx, rec.key(), fmt.Sprintf("retire-abandonment-comment:%d", id),
				fmt.Sprintf("stray release abandonment comment %d retired %s after intent", id, delay))
			return err
		},
		Save: func(ctx context.Context) error {
			comment.DelayRefusal(now, interval)
			a.Comment = comment
			return save("")
		},
	})
	if err != nil || !progress.Done || a.Closed {
		return progress.After, err
	}
	fresh, err := r.cache.RefreshIssue(ctx, n)
	if err != nil {
		return 0, err
	}
	if fresh.State == "OPEN" {
		held, err := control.Held(ctx, fresh, r.admitter.TrustedAccount)
		if err != nil || held {
			return 0, err
		}
		// The fresh state read observes a close whose response was lost.
		err = r.client.CloseObsoleteIssue(ctx, n)
		r.cache.InvalidateIssue(n)
		if err != nil {
			return 0, err
		}
		fresh, err = r.cache.RefreshIssue(ctx, n)
		if err != nil {
			return 0, err
		}
	}
	if fresh.State == "CLOSED" {
		a.Closed = true
		return progress.After, save("abandoned release issue closure observed")
	}
	return progress.After, nil
}

func (r reconciler) fileRunBlocker(ctx context.Context, cfg target.Config, rec *storedRelease, index int, d Dispatch) (time.Duration, error) {
	j := *d.Judgement
	d.Judgement = &j
	if !j.Filing {
		if d.Retry {
			// A failed retry does not consume another lease. Keep the log tails.
			logCtx, cancel := context.WithTimeout(ctx, logread.DownloadBudget)
			defer cancel()
			for _, job := range d.failedJobs() {
				cut := logread.LogCut{CheckID: job.ID}
				cut.UseFallback()
				if log, err := logread.Download(logCtx, r.client, job.ID); err == nil {
					cut.Lines = logread.Tail(log)
				}
				j.Cuts = append(j.Cuts, cut)
			}
			if ctx.Err() != nil {
				return 0, ctx.Err()
			}
		}
		j.Filing = true
		// Filing can put the source issue on hold. Continue this filing while
		// held so it can observe release of the hold it placed.
		if err := r.saveDispatch(ctx, rec, index, d, "release blocker filing started"); err != nil {
			return 0, err
		}
		return 0, nil
	}
	if j.Blocker == 0 {
		blocker, err := r.runBlocker(cfg, rec, d)
		if err != nil {
			return 0, err
		}
		result, after, err := r.filer.FileReleaseBlocker(ctx, blocker)
		if err != nil {
			return after, err
		}
		if result.Refused {
			j.Followed = followedBlocker
			return 0, r.saveDispatch(ctx, rec, index, d, "release blocker refused by intake")
		}
		if result.Issue == 0 {
			return after, nil
		}
		j.Blocker = result.Issue
		return 0, r.saveDispatch(ctx, rec, index, d, fmt.Sprintf("release blocker #%d recorded", j.Blocker))
	}
	fresh, err := r.cache.RefreshIssue(ctx, j.Blocker)
	if err != nil && !errors.Is(err, github.ErrNotFound) {
		return 0, err
	}
	if err == nil && fresh.State == "OPEN" && fresh.Milestone.Number != rec.Milestone {
		placed, err := r.updateMilestone(ctx, j.Blocker, fresh.Milestone.Number, rec.Milestone, nil)
		if err != nil || !placed {
			return 0, err
		}
	}
	j.Followed = followedBlocker
	return 0, r.saveDispatch(ctx, rec, index, d, fmt.Sprintf("release blocker #%d settled", j.Blocker))
}

func (r reconciler) runLink(d Dispatch) string {
	return cmp.Or(d.RunURL, fmt.Sprintf("https://github.com/%s/actions/runs/%d", r.store.Identity().Repository, d.Create.ObjectID))
}

func (r reconciler) runBlocker(cfg target.Config, rec *storedRelease, d Dispatch) (Blocker, error) {
	section := cmp.Or(cfg.Intake.RequiredSection, "Done when")
	acceptance := fmt.Sprintf("\n\n**%s:** The %s workflow step passes under the conditions that produced this failure.", section, d.Step)
	reason := quote(cleanEvidence(d.Judgement.Reason))
	header := fmt.Sprintf("The %s workflow for version %s concluded %s.\n\nRun: %s\n\nReason:\n%s\n\n",
		d.Step, d.Version, d.Conclusion, r.runLink(d), judge.EvidencePrefix(reason, field.ProseCap/3))
	var evidence strings.Builder
	jobs := d.failedJobs()
	perJob := max(0, field.ProseCap-len(header)-len(acceptance)) / max(1, len(jobs))
	for i, job := range jobs {
		var excerpt []string
		if i < len(d.Judgement.Cuts) {
			excerpt = d.Judgement.Cuts[i].Lines
		}
		var details strings.Builder
		writeJobEvidence(&details, job, excerpt)
		evidence.WriteString(judge.EvidencePrefix(quote(cleanEvidence(details.String())), max(0, perJob-1)))
		if perJob > 0 {
			evidence.WriteByte('\n')
		}
	}
	body := header + strings.TrimRight(evidence.String(), "\n") + acceptance
	title, err := field.NewLine("Release "+d.Version+" "+string(d.Step)+" failed at "+judge.EvidencePrefix(d.head(), 12), field.LineCap)
	if err != nil {
		return Blocker{}, err
	}
	prose, err := field.NewProse(body, field.ProseCap)
	if err != nil {
		return Blocker{}, err
	}
	return Blocker{
		Source:   int(rec.Issue.ObjectID),
		Key:      string(d.Step) + "-" + judge.EvidencePrefix(d.head(), 40),
		Title:    title,
		Body:     prose,
		Priority: cfg.Priority.Option(1),
	}, nil
}

func quote(text string) string {
	return "> " + strings.ReplaceAll(strings.TrimRight(text, "\n"), "\n", "\n> ")
}

func cleanEvidence(text string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, text)
}
