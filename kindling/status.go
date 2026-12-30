package main

import (
	"cmp"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/control"
	"github.com/katl-dev/orchestrator/kindling/internal/control/intake"
	"github.com/katl-dev/orchestrator/kindling/internal/control/window"
	"github.com/katl-dev/orchestrator/review/spread"
)

func printCriticalPath(out io.Writer, issue int, path control.CriticalPath) error {
	if len(path.Cycles) > 0 {
		if _, err := fmt.Fprintf(out, "#%d has no critical path because of a dependency cycle\n", issue); err != nil {
			return err
		}
		for _, cycle := range path.Cycles {
			if _, err := fmt.Fprintln(out, cycle.Text); err != nil {
				return err
			}
		}
		return nil
	}
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "ISSUE\tTITLE\tACTION\tREASON")
	for _, i := range path.Path {
		_, _ = fmt.Fprintf(w, "#%d\t%s\t%s\t%s\n", i.Number, truncate(i.Title, 40), i.Action, i.Reason)
	}
	return w.Flush()
}

// printStatus shows slots, running jobs, started issues and dependency stalls.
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

	if err := printJobs(out, st, now); err != nil {
		return err
	}

	// Started work waits on CI, review or the maintainer between jobs, so it is
	// listed whether or not a job runs.
	var started []control.IssueState
	for _, is := range st.Issues {
		if is.Started {
			started = append(started, is)
		}
	}
	shared := sharedBlockers(started)
	started = slices.DeleteFunc(started, func(is control.IssueState) bool {
		return len(is.BlockedBy) > 0 && !slices.ContainsFunc(is.BlockedBy, func(n int) bool {
			return len(shared[n]) == 0
		})
	})
	slices.SortFunc(started, func(a, b control.IssueState) int {
		if a.Waiting() != b.Waiting() {
			if a.Waiting() {
				return 1
			}
			return -1
		}
		if order := cmp.Compare(a.Action, b.Action); order != 0 {
			return order
		}
		return cmp.Compare(a.Number, b.Number)
	})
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
	printSharedBlockers(out, shared)
	a := st.Architecture
	if a.ScoutRuns > 0 {
		_, _ = fmt.Fprintf(out, "\nArchitectural review: %d/%d scout reports without candidates, %d wider searches per %d scouted PRs\n",
			a.EmptyScoutRuns, a.ScoutRuns, a.More, a.ScoutedPRs)
	} else {
		_, _ = fmt.Fprintln(out, "\nArchitectural review: no scout reports yet")
	}
	if st.Spread != nil {
		printSpreadStatus(out, st.Repo, *st.Spread, verbose)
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
			return slices.ContainsFunc(st.Epics, func(e intake.EpicState) bool { return e.Number == is.Epic })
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
		_, _ = fmt.Fprintln(out, "\nIssue work is stalled: no selected issue is ready and no issue job is running.")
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

func sharedBlockers(started []control.IssueState) map[int][]control.IssueState {
	shared := make(map[int][]control.IssueState)
	for _, is := range started {
		for _, n := range is.BlockedBy {
			waiters := shared[n]
			// Repeated blocker numbers for this issue can only repeat the last waiter.
			if len(waiters) == 0 || waiters[len(waiters)-1].Number != is.Number {
				shared[n] = append(waiters, is)
			}
		}
	}
	maps.DeleteFunc(shared, func(_ int, waiters []control.IssueState) bool { return len(waiters) < 2 })
	return shared
}

func printSharedBlockers(out io.Writer, shared map[int][]control.IssueState) {
	if len(shared) == 0 {
		return
	}
	_, _ = fmt.Fprintln(out, "\nstarted issues waiting on a shared blocker:")
	blockers := slices.SortedFunc(maps.Keys(shared), func(a, b int) int {
		if order := cmp.Compare(len(shared[b]), len(shared[a])); order != 0 {
			return order
		}
		return cmp.Compare(a, b)
	})
	for _, n := range blockers {
		waiters := shared[n]
		slices.SortFunc(waiters, func(a, b control.IssueState) int { return cmp.Compare(a.Number, b.Number) })
		refs := make([]string, 0, len(waiters))
		for _, is := range waiters {
			ref := fmt.Sprintf("#%d", is.Number)
			if is.PR != 0 {
				ref += fmt.Sprintf(" (PR #%d)", is.PR)
			}
			refs = append(refs, ref)
		}
		_, _ = fmt.Fprintf(out, "  #%d holds up %d: %s\n", n, len(waiters), strings.Join(refs, ", "))
	}
}

func printSpreadStatus(out io.Writer, repo string, status window.Status, verbose bool) {
	if status.End != "" {
		_, _ = fmt.Fprintf(out, "\nSpread window %s (%d changes), %s\n", status.End, status.Changes, status.Review)
		if status.Gap {
			_, _ = fmt.Fprintln(out, "  first-parent history gap")
		}
		printSpreadFiles(out, "  ", status.Files)
		if status.Coverage == nil {
			_, _ = fmt.Fprintln(out, "  window cost coverage unknown")
		} else {
			printSpreadCost(out, "  window", *status.Coverage)
		}
		for _, kind := range slices.Sorted(maps.Keys(status.Qualifying)) {
			_, _ = fmt.Fprintf(out, "  %s: %d qualifying\n", kind, status.Qualifying[kind])
		}
		for _, m := range status.Measurements {
			_, _ = fmt.Fprintf(out, "  %s, support %d\n", spreadSignal(m.Signal, status.End), m.Support)
			if m.GroupSupport != nil {
				printSpreadGroupSupport(out, "    groups", *m.GroupSupport)
			}
			printSpreadMemberGains(out, "    ", m.Signal, status.End)
			if m.Cost.Support.Dollars.Total+m.Cost.Rest.Dollars.Total > 0 {
				printSpreadCost(out, "    supporting changes", m.Cost.Support)
				printSpreadCost(out, "    rest of window", m.Cost.Rest)
			}
		}
		printSpreadMovement(out, "  ", status.Movement, verbose)
		o := status.Omissions
		_, _ = fmt.Fprintf(out, "  %d deferred candidates, evidence omitted: %d changes, %d paths, %d members, %d hunks, %d lines, %d unavailable paths\n",
			status.Deferred, o.Changes, o.Paths, o.Members, o.Hunks, o.Lines, o.Unavailable)
		_, _ = fmt.Fprintf(out, "  window reviews: %d, $%.2f recorded, %d with inexact spend\n", status.Reviews, status.ReviewSpend, status.InexactReviews)
	}
	if status.Detail != "" {
		_, _ = fmt.Fprintf(out, "  %s\n", status.Detail)
	}
	labels := map[string]string{}
	for _, m := range status.Measurements {
		labels[m.ID] = spreadKeyText(m.Signal.Key, status.End)
	}
	for _, a := range status.Answers {
		var candidates []string
		for _, citation := range a.Candidates {
			if label := labels[citation.Candidate]; label != "" {
				candidates = append(candidates, label)
			}
		}
		_, _ = fmt.Fprintf(out, "  %s %s: %s\n", a.Decision, strings.Join(candidates, ", "), a.Reason)
	}
	for _, reason := range status.Unfiled {
		_, _ = fmt.Fprintf(out, "  unfiled: %s\n", reason)
	}
	for _, d := range status.Decisions {
		title := spreadKeyText(d.Key, status.End)
		if d.Issue > 0 {
			relation := "covered by"
			if !d.Key.Active() {
				relation = "previously linked to"
			}
			_, _ = fmt.Fprintf(out, "  %s %s #%d %s\n", title, relation, d.Issue, issues.URL(repo, d.Issue))
		} else if d.RetryAfter > 0 {
			_, _ = fmt.Fprintf(out, "  %s unjudged, retry at step %d: %s\n", title, d.RetryAfter, d.Reason)
		} else {
			_, _ = fmt.Fprintf(out, "  %s left at %s, revisit at %s: %s\n", title, spreadLevel(d.Judged), spreadLevel(d.Next), d.Reason)
		}
	}
	for _, c := range status.Corrections {
		f := c.Finding
		label := spreadKeyText(f.Key, f.Revision)
		if f.Head != "" {
			label = string(f.Head) + " " + label
		}
		_, _ = fmt.Fprintf(out, "  correction #%d %s, %s: %s\n", c.Issue, issues.URL(repo, c.Issue), label, c.State)
		if c.SourcePR != 0 {
			_, _ = fmt.Fprintf(out, "    finding from PR #%d\n", c.SourcePR)
		}
		if c.DesignPR != 0 {
			_, _ = fmt.Fprintf(out, "    design documentation merged in PR #%d\n", c.DesignPR)
		}
		if len(c.Tasks) > 0 || len(c.PullRequests) > 0 {
			_, _ = fmt.Fprintf(out, "    implementation issues %v, merged PRs %v\n", c.Tasks, c.PullRequests)
		}
		if len(c.OpenTasks) > 0 {
			_, _ = fmt.Fprintf(out, "    open implementation issues %v\n", c.OpenTasks)
		}
		if c.UnfiledTasks > 0 {
			_, _ = fmt.Fprintf(out, "    %d implementation drafts without issue numbers\n", c.UnfiledTasks)
		}
		if c.First != "" {
			_, _ = fmt.Fprintf(out, "    correction commits %s through %s excluded\n", c.First, c.Last)
		}
		if c.Detail != "" {
			_, _ = fmt.Fprintf(out, "    %s\n", c.Detail)
		}
		if c.Want > 0 && c.Have < c.Want {
			_, _ = fmt.Fprintf(out, "    after window filling: %d/%d changes\n", c.Have, c.Want)
		}
		if c.Result != nil {
			printSpreadMovement(out, "    ", c.Result.Movement, verbose)
			printSpreadSide(out, "before", c.Result.Before)
			printSpreadSide(out, "after", c.Result.After)
		}
	}
}

func printSpreadMovement(out io.Writer, indent string, movement []spread.Movement, verbose bool) {
	if len(movement) == 0 {
		return
	}
	var moves, splits, edits int
	for _, change := range movement {
		moves += len(change.Moves)
		splits += len(change.Splits)
		for _, edit := range change.NameEdits {
			edits += edit.Lines
		}
	}
	_, _ = fmt.Fprintf(out, "%sstructural work: %d moves, %d splits, %d edits following names\n", indent, moves, splits, edits)
	if !verbose {
		return
	}
	for _, change := range movement {
		for _, dir := range change.Directories {
			_, _ = fmt.Fprintf(out, "%s  %s directory move %q -> %q\n", indent, change.Commit, dir.From, dir.To)
		}
		for _, m := range change.Moves {
			_, _ = fmt.Fprintf(out, "%s  %s move %q -> %q\n", indent, change.Commit, m.From, m.To)
		}
		for _, split := range change.Splits {
			_, _ = fmt.Fprintf(out, "%s  %s split %q -> %q\n", indent, change.Commit, split.Source, split.Destinations)
		}
		for _, edit := range change.NameEdits {
			_, _ = fmt.Fprintf(out, "%s  %s %d edits following names in %q\n", indent, change.Commit, edit.Lines, edit.Path)
		}
	}
}

func spreadLevel(l spread.Level) string {
	if l.Denominator > 0 {
		percent := float64(l.Count) / float64(l.Denominator) * 100
		if l.Percent > 0 {
			percent *= float64(l.Percent) / 100
		}
		return fmt.Sprintf("%.4g%%", percent)
	}
	return fmt.Sprint(l.Count)
}

func spreadKeyText(key spread.Key, end string) string {
	var parts []string
	if key.Measure != "" {
		parts = append(parts, string(key.Measure))
	}
	if key.Class != "" {
		parts = append(parts, string(key.Class))
	}
	for _, name := range key.Names(end) {
		parts = append(parts, fmt.Sprintf("%q", name.Path))
	}
	return strings.Join(parts, " ")
}

func spreadSignal(s spread.Signal, end string) string {
	value := fmt.Sprint(s.Count)
	if s.Denominator > 0 || s.Key.Measure == spread.Together || s.Key.Measure == spread.CoupledUnits {
		value = fmt.Sprintf("%d/%d", s.Count, s.Denominator)
	}
	if s.Key.Measure == spread.CoupledUnits {
		value += fmt.Sprintf(" and %d/%d", s.Count, s.OtherDenominator)
	}
	floor := fmt.Sprint(s.Threshold)
	switch s.Key.Measure {
	case spread.Hot, spread.UnitShare, spread.Together, spread.CoupledUnits:
		floor += "%"
	case spread.HeadRepeatSupport, spread.HeadDecisionSupport:
		floor += " original paths"
	}
	if s.CountThreshold > 0 {
		floor += fmt.Sprintf(" and %d joint changes", s.CountThreshold)
	}
	name := spreadKeyText(s.Key, end)
	return fmt.Sprintf("%s = %s (floor %s)", name, value, floor)
}

func printSpreadSide(out io.Writer, label string, side spread.ComparisonSide) {
	_, _ = fmt.Fprintf(out, "    %s window %s\n", label, side.End)
	if side.Measure != nil {
		_, _ = fmt.Fprintf(out, "      original measure %s, support %d\n", spreadSignal(*side.Measure, side.End), side.Support)
		if side.Measure.Key.Measure == spread.SeparateGroups {
			printSpreadGroupSupport(out, "      original groups", side.GroupSupport)
		}
		printSpreadMemberGains(out, "      ", *side.Measure, side.End)
	}
	for _, note := range side.Notes {
		_, _ = fmt.Fprintf(out, "      %s\n", note)
	}
	printSpreadCohort(out, "      whole window", side.Whole)
	printSpreadCohort(out, "      affected cohort", side.Affected)
	if side.MeasureCohort != nil {
		printSpreadCohort(out, "      original measure support", *side.MeasureCohort)
	}
	for _, row := range side.Names {
		current := row.AtEnd.Name
		_, _ = fmt.Fprintf(out, "      %q at %s -> %q at %s\n", row.Original.Path, row.Original.Revision, current.Path, current.Revision)
		switch current.State {
		case spread.Lost:
			_, _ = fmt.Fprintln(out, "        path continuity unknown")
		case spread.Retired:
			_, _ = fmt.Fprintln(out, "        original path missing or split")
		}
		switch {
		case row.Original.Unit:
			printSpreadCohort(out, "        original unit files", row.Support)
		case len(row.Parts) > 0:
			printSpreadCohort(out, "        split cohort union", row.Support)
			if row.Source != nil {
				printSpreadCohort(out, "        source before split", *row.Source)
			}
		case current.State == spread.Live || row.Support.Changes > 0:
			printSpreadCohort(out, "        path support", row.Support)
		}
		for _, part := range row.Parts {
			label := fmt.Sprintf("        part %q", part.Name.Path)
			switch part.Name.State {
			case spread.Lost:
				_, _ = fmt.Fprintf(out, "%s continuity unknown\n", label)
			case spread.Retired:
				_, _ = fmt.Fprintf(out, "%s missing at window end\n", label)
			}
			if part.Name.State == spread.Live || part.Changes > 0 {
				printSpreadCohort(out, label, part.Cohort)
			}
		}
	}
}

func printSpreadGroupSupport(out io.Writer, label string, counts [3]int) {
	_, _ = fmt.Fprintf(out, "%s %d and %d changes, %d overlapping\n", label, counts[0], counts[1], counts[2])
}

func printSpreadMemberGains(out io.Writer, indent string, signal spread.Signal, end string) {
	if signal.Key.Measure != spread.GainSet {
		return
	}
	for i, name := range signal.Key.Names(end) {
		if i < len(signal.MemberGains) {
			_, _ = fmt.Fprintf(out, "%s%q gained in %d eligible changes\n", indent, name.Path, signal.MemberGains[i])
		}
	}
}

func printSpreadCohort(out io.Writer, label string, cohort spread.Cohort) {
	if cohort.Changes == 0 {
		_, _ = fmt.Fprintf(out, "%s: empty cohort\n", label)
		return
	}
	_, _ = fmt.Fprintf(out, "%s: %d changes\n", label, cohort.Changes)
	printSpreadFiles(out, "        ", cohort.Files)
	printSpreadCost(out, label, cohort.Cost)
}

func printSpreadFiles(out io.Writer, indent string, files map[spread.Class][2]int) {
	for _, class := range []spread.Class{spread.Total, spread.Code, spread.Tests, spread.Docs, spread.Other, spread.Maintenance} {
		if d, ok := files[class]; ok {
			_, _ = fmt.Fprintf(out, "%s%s files per change: median %d, p90 %d\n", indent, class, d[0], d[1])
		}
	}
}

func printSpreadCost(out io.Writer, label string, cost spread.CohortCost) {
	median := func(m spread.Median, prefix string) string {
		value := "unknown"
		if m.Value != nil {
			value = fmt.Sprintf("%s%.2f", prefix, *m.Value)
		}
		return fmt.Sprintf("%s (%d/%d known)", value, m.Known, m.Total)
	}
	_, _ = fmt.Fprintf(out, "%s cost: median spend %s, attempts %s, fix rounds %s, $%.2f recorded, %d inexact attempts\n",
		label, median(cost.Dollars, "$"), median(cost.Attempts, ""), median(cost.FixRounds, ""), cost.RecordedDollars, cost.InexactAttempts)
}

func printJobs(out io.Writer, st control.Status, now time.Time) error {
	const columns = "ISSUE\tJOB\tACTIVITY\tRUNNING\tSPEND\tLAST RESULT\tLINK"
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	heading, jobs := "jobs without a slot", st.SlotlessJobs
	if st.SlotRows == nil {
		_, _ = fmt.Fprintln(w, "\nSlot details are unavailable from this Kindling service.")
		heading, jobs = "running issue jobs", st.LegacyJobs
	} else {
		_, _ = fmt.Fprintln(w, "\nSTATE\t"+columns)
		for _, slot := range st.SlotRows {
			_, _ = fmt.Fprint(w, slot.State+"\t")
			if slot.Job == nil {
				_, _ = fmt.Fprintln(w, "-\t-\t-\t-\t-\t-\t-")
				continue
			}
			printJob(w, st.Repo, *slot.Job, now)
		}
	}
	if err := w.Flush(); err != nil || len(jobs) == 0 {
		return err
	}
	_, _ = fmt.Fprintln(w, "\n"+heading)
	_, _ = fmt.Fprintln(w, columns)
	for _, job := range jobs {
		printJob(w, st.Repo, job, now)
	}
	return w.Flush()
}

func printJob(w io.Writer, repo string, job control.JobState, now time.Time) {
	issue, spend, last, link := "window review", "-", "-", "-"
	if job.Number != 0 {
		issue = fmt.Sprintf("#%d", job.Number)
		spend = fmt.Sprintf("$%.2f", job.Spend)
		link = issues.URL(repo, job.Number)
		if job.Last != "" {
			last = fmt.Sprintf("%s (%s ago)", truncate(job.Last, 60), age(now, job.LastAt))
		}
	}
	running := "-"
	if !job.Started.IsZero() {
		running = age(now, job.Started)
	}
	_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", issue, job.Kind, job.Activity, running, spend, last, link)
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
