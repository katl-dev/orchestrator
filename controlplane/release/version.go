package release

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/target"
)

const calendarPatch = `(0|[1-9][0-9]*)`

var versionMilestone = regexp.MustCompile(`^v[1-9][0-9]*\.(?:[1-9]|1[0-2])\.` + calendarPatch + `$`)

func latestFinalTag(tags []string) string {
	var latest string
	for _, tag := range tags {
		if versionMilestone.MatchString(tag) && (latest == "" || compareCalendarTags(tag, latest) > 0) {
			latest = tag
		}
	}
	return latest
}

// Calendar components have no leading zeros, so comparing their length
// and then their digits gives numeric order without imposing an integer limit.
func compareCalendarTags(a, b string) int {
	left, right := strings.Split(a, "."), strings.Split(b, ".")
	for i, component := range left {
		if order := cmp.Or(cmp.Compare(len(component), len(right[i])), cmp.Compare(component, right[i])); order != 0 {
			return order
		}
	}
	return 0
}

func (r reconciler) nextVersion(ctx context.Context, branch target.Template, milestones []github.Milestone) (string, error) {
	now := r.now().UTC()
	month := fmt.Sprintf("%d.%d.", now.Year(), now.Month())
	tags, err := r.client.MatchingRefs(ctx, "tags/v"+month)
	if err != nil {
		return "", fmt.Errorf("list release tags: %w", err)
	}
	version := regexp.QuoteMeta(month) + calendarPatch
	prefix, pattern := branch.RefPattern(version)
	branches, err := r.client.MatchingRefs(ctx, "heads/"+prefix)
	if err != nil {
		return "", fmt.Errorf("list release branches: %w", err)
	}

	tagPattern := regexp.MustCompile(`^refs/tags/v` + version + `(?:-.*)?$`)
	branchPattern := regexp.MustCompile(pattern)
	milestonePattern := regexp.MustCompile(`^v` + version + `$`)
	highest := -1
	for _, tag := range tags {
		highest = max(highest, matchingPatch(tagPattern, tag))
	}
	for _, ref := range branches {
		if name, ok := strings.CutPrefix(ref, "refs/heads/"); ok {
			highest = max(highest, matchingPatch(branchPattern, name))
		}
	}
	for _, milestone := range milestones {
		highest = max(highest, matchingPatch(milestonePattern, milestone.Title))
	}
	// A patch outside int would be ignored by later lookups.
	if highest == math.MaxInt {
		return "", fmt.Errorf("no representable patch after %s%d", month, highest)
	}
	return month + strconv.Itoa(highest+1), nil
}

// matchingPatch reads the patch from the pattern's first capture, or returns -1
// if the name does not match or the patch does not fit in an int.
func matchingPatch(pattern *regexp.Regexp, name string) int {
	if match := pattern.FindStringSubmatch(name); match != nil {
		if patch, err := strconv.Atoi(match[1]); err == nil {
			return patch
		}
	}
	return -1
}

func (r reconciler) releaseMilestone(ctx context.Context, number int) (github.Milestone, []github.Milestone, error) {
	milestones, err := r.client.AllMilestones(ctx)
	if err != nil {
		return github.Milestone{}, nil, fmt.Errorf("list release milestones: %w", err)
	}
	index := slices.IndexFunc(milestones, func(m github.Milestone) bool { return m.Number == number })
	if index < 0 {
		return github.Milestone{}, nil, fmt.Errorf("release milestone %d not found", number)
	}
	return milestones[index], milestones, nil
}

func (r reconciler) recoverMilestoneVersion(ctx context.Context, rec *storedRelease, title string) (bool, error) {
	if rec.Version != "" || !versionMilestone.MatchString(title) {
		return false, nil
	}
	return true, r.saveCutVersion(ctx, rec, strings.TrimPrefix(title, "v"), "", "release version read from milestone")
}

func (r reconciler) takeVersion(ctx context.Context, rec *storedRelease, branch target.Template, milestones []github.Milestone, revision string) error {
	// A repeat finds the version already checkpointed on the release record.
	if rec.Version != "" {
		return nil
	}
	version, err := r.nextVersion(ctx, branch, milestones)
	if err != nil {
		return err
	}
	return r.saveCutVersion(ctx, rec, version, revision, "release version taken")
}

func (r reconciler) saveCutVersion(ctx context.Context, rec *storedRelease, version, revision, cause string) error {
	priorRevision, priorMoves := rec.CutRevision, rec.CutMoves
	rec.Version, rec.CutRevision = version, revision
	rec.enrollCutMoves(true)
	if err := rec.save(ctx, r.store, Cutting, cause); err != nil {
		rec.Version = ""
		rec.CutRevision, rec.CutMoves = priorRevision, priorMoves
		return err
	}
	return nil
}
