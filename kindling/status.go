package main

import (
	"fmt"
	"io"
	"slices"
	"text/tabwriter"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/control"
)

// printStatus shows running jobs, started issues and dependency stalls.
// Verbose mode adds every issue kindling tracks.
func printStatus(out io.Writer, st control.Status, verbose bool, now time.Time) error {
	if st.Build != "" {
		_, _ = fmt.Fprintln(out, st.Build)
	}
	if st.Behind != "" {
		_, _ = fmt.Fprintln(out, st.Behind)
	}
	for _, w := range st.Warnings {
		_, _ = fmt.Fprintln(out, w)
	}
	_, _ = fmt.Fprintf(out, "%s: %d of %d slots in use\n", st.Repo, st.SlotsUsed, st.Slots)
	if st.Draining {
		_, _ = fmt.Fprintln(out, "draining: running jobs finish, then kindling exits")
	}

	var running []control.IssueState
	for _, is := range st.Issues {
		if is.Job != nil {
			running = append(running, is)
		}
	}
	slices.SortFunc(running, func(a, b control.IssueState) int { return a.Number - b.Number })

	_, _ = fmt.Fprintln(out)
	if len(running) == 0 {
		_, _ = fmt.Fprintln(out, "nothing running")
	} else {
		w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(w, "ISSUE\tJOB\tROLE\tRUNNING\tSPEND\tLAST RESULT\tLINK")
		for _, is := range running {
			j := is.Job
			role := "-"
			if j.Role != "" {
				role = j.Role + " (" + j.Profile + ")"
			}
			last := "-"
			if is.Last != "" {
				last = fmt.Sprintf("%s (%s ago)", truncate(is.Last, 60), age(now, is.LastAt))
			}
			_, _ = fmt.Fprintf(w, "#%d\t%s\t%s\t%s\t$%.2f\t%s\t%s\n", is.Number, j.Kind, role,
				age(now, j.Started), is.Spend, last, issues.URL(st.Repo, is.Number))
		}
		if err := w.Flush(); err != nil {
			return err
		}
	}
	// Started work waits on CI, review or the maintainer between jobs, so it is
	// listed whether or not a job runs.
	var started []control.IssueState
	for _, is := range st.Issues {
		if is.Started {
			started = append(started, is)
		}
	}
	slices.SortFunc(started, func(a, b control.IssueState) int { return a.Number - b.Number })
	if len(started) > 0 {
		_, _ = fmt.Fprintln(out)
		_, _ = fmt.Fprintln(out, "in progress (a pull request or recorded attempts):")
		w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(w, "  ISSUE\tPR\tACTION\tSPEND\tREASON")
		for _, is := range started {
			pr := "-"
			if is.PR != 0 {
				pr = fmt.Sprintf("#%d", is.PR)
			}
			_, _ = fmt.Fprintf(w, "  #%d\t%s\t%s\t$%.2f\t%s\n", is.Number, pr, is.Action, is.Spend, is.Reason)
		}
		if err := w.Flush(); err != nil {
			return err
		}
	}
	a := st.Architecture
	if a.ScoutRuns > 0 {
		_, _ = fmt.Fprintf(out, "\nArchitectural review: %d/%d scout reports without candidates, %d wider searches per %d scouted PRs\n",
			a.EmptyScoutRuns, a.ScoutRuns, a.More, a.ScoutedPRs)
	} else {
		_, _ = fmt.Fprintln(out, "\nArchitectural review: no scout reports yet")
	}
	if verbose {
		// Each open epic is a heading, even with no issue in the table, followed by
		// its issues in the snapshot's order; issues under no epic come last.
		var total float64
		w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
		row := func(is control.IssueState) {
			total += is.Spend
			_, _ = fmt.Fprintf(w, "#%d\t%s\t%s\t$%.2f\t%s\n", is.Number, truncate(is.Title, 40), is.Action, is.Spend, is.Reason)
		}
		section := func(heading string, issues []control.IssueState) {
			_, _ = fmt.Fprintln(w)
			_, _ = fmt.Fprintln(w, heading)
			if len(issues) > 0 {
				_, _ = fmt.Fprintln(w, "  ISSUE\tTITLE\tACTION\tSPEND\tREASON")
			}
			for _, is := range issues {
				row(is)
			}
		}
		for _, e := range st.Epics {
			heading := fmt.Sprintf("epic #%d %s", e.Number, e.Title)
			if e.Empty {
				heading += " (empty)"
			}
			section(heading, slices.DeleteFunc(slices.Clone(st.Issues), func(is control.IssueState) bool { return is.Epic != e.Number }))
		}
		loose := slices.DeleteFunc(slices.Clone(st.Issues), func(is control.IssueState) bool {
			return slices.ContainsFunc(st.Epics, func(e control.EpicState) bool { return e.Number == is.Epic })
		})
		if len(loose) > 0 {
			section("no epic", loose)
		}
		_, _ = fmt.Fprintf(w, "\n\t\ttotal\t$%.2f\t\n", total)
		if err := w.Flush(); err != nil {
			return err
		}

		if len(st.Reports) > 0 {
			_, _ = fmt.Fprintln(out)
		}
		for _, r := range st.Reports {
			_, _ = fmt.Fprintf(out, "#%d: %s\n", r.Issue, r.Problem)
		}
	}
	if st.Stalled {
		_, _ = fmt.Fprintln(out, "\nStalled: no selected issue is ready and no job is running.")
	}
	if len(st.DeadEnds) > 0 {
		_, _ = fmt.Fprintln(out, "\nDead ends:")
		for _, d := range st.DeadEnds {
			_, _ = fmt.Fprintln(out, d.Line())
		}
	}
	if len(st.Cycles) > 0 {
		_, _ = fmt.Fprintln(out, "\nCycles:")
		for _, c := range st.Cycles {
			_, _ = fmt.Fprintln(out, c.Text)
		}
	}
	return printMeasures(out, st.Measures)
}

func printMeasures(out io.Writer, m control.Measures) error {
	if m.Merged == 0 {
		_, err := fmt.Fprintln(out, "merged since start: none")
		return err
	}
	n := float64(m.Merged)
	_, err := fmt.Fprintf(out, "merged since start: %d PRs; $%.2f per PR; first check passed in %d of %d implementer attempts that reached one; %.2f rounds per PR; %.2f fresh starts per PR\n",
		m.Merged, m.Cost/n, m.PassedFirst, m.ReachedCheck, float64(m.Rounds)/n, float64(m.FreshStarts)/n)
	return err
}

func age(now, t time.Time) string {
	d := max(now.Sub(t), 0)
	if d < time.Minute {
		return d.Round(time.Second).String()
	}
	return d.Round(time.Minute).String()
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

// awaitSynced fetches the status until kindling has looked at every issue its
// first resync chose, saying so once while it waits. Before then the issues
// are only those reconciled so far, and a table of them would read as all of
// the work in progress.
func awaitSynced(fetch func() (control.Status, error), out io.Writer, every time.Duration) (control.Status, error) {
	announced := false
	for {
		st, err := fetch()
		if err != nil || st.Synced {
			return st, err
		}
		if !announced {
			_, _ = fmt.Fprintln(out, "syncing...")
			announced = true
		}
		time.Sleep(every)
	}
}
