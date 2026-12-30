package control

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/control/brief"
	"github.com/katl-dev/orchestrator/kindling/internal/control/tracker"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

func (s *Kindling) WriteLinkedWork(ctx context.Context, b *brief.Brief, n int) error {
	deps, err := s.readDirectDependencies(ctx, n)
	if err != nil {
		return err
	}
	subs, err := s.gh.SubIssues(ctx, n)
	if err != nil {
		return err
	}
	links, err := s.gh.LinkedWork(ctx, n, s.trusts, s.admitted)
	if err != nil {
		return err
	}

	repo := strings.ToLower(s.gh.Repo)
	relationships := map[github.WorkRef][]string{}
	items := map[github.WorkRef]github.Issue{}
	add := func(ref github.WorkRef, relationship string) {
		if ref.Repo == "" || ref.Number <= 0 || ref == (github.WorkRef{Repo: repo, Number: n}) {
			return
		}
		if !slices.Contains(relationships[ref], relationship) {
			relationships[ref] = append(relationships[ref], relationship)
		}
	}
	for _, group := range []struct {
		label  string
		issues []github.Issue
	}{{"blocker", deps.blockers}, {"dependant", deps.dependants}, {"sub-issue", subs}} {
		for _, i := range group.issues {
			ref := github.WorkRef{Repo: s.gh.RepositoryOf(i), Number: i.Number}
			items[ref] = i
			add(ref, group.label)
		}
	}
	for _, group := range []struct {
		label string
		refs  []github.WorkRef
	}{{"outbound reference", links.Outgoing}, {"backlink", links.Backlinks}, {"linked pull request", links.PullRequests}} {
		for _, ref := range group.refs {
			add(ref, group.label)
		}
	}

	b.Section("Linked work")
	b.Text("Direct links and their current states. Read the tracker and the default branch for other relevant work.")
	refs := slices.SortedFunc(maps.Keys(relationships), func(a, b github.WorkRef) int {
		if c := strings.Compare(a.Repo, b.Repo); c != 0 {
			return c
		}
		return a.Number - b.Number
	})
	var lines []string
	for _, ref := range refs {
		i, ok := items[ref]
		if !ok {
			i, err = s.gh.WorkIssue(ctx, ref)
			if github.IsNotFound(err) {
				lines = append(lines, fmt.Sprintf("%s#%d (%s), state unavailable", ref.Repo, ref.Number, strings.Join(relationships[ref], ", ")))
				continue
			}
			if err != nil {
				return err
			}
		}
		line := fmt.Sprintf("%s#%d (%s, %s; %s)", ref.Repo, ref.Number, tracker.Kind(i), tracker.State(i), strings.Join(relationships[ref], ", "))
		if title, admitted := s.Render(i.User.Login, i.Title); admitted {
			line += " " + title
			if tracker.Kind(i) == "issue" {
				body, _ := s.Render(i.User.Login, i.Body)
				line += fmt.Sprintf(" [body revision: %s]", tracker.BodyRevision(body))
			}
		}
		lines = append(lines, line)
	}
	b.List(lines)
	return nil
}
