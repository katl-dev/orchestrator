package release

import (
	"archive/zip"
	"bytes"
	"cmp"
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/judge"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/sandboxlayout"
)

const (
	maxArchives        = 5
	archiveLimit       = 8 << 20
	maxEntries         = 32
	entryLimit         = 64 << 10
	artifactBriefLimit = apitransport.MaxMessageSize / 8
)

func (r reconciler) runJudgeBrief(ctx context.Context, rec *storedRelease, index int, d Dispatch, jobs []github.WorkflowJob) (string, map[string][]byte) {
	var brief strings.Builder
	files := make(map[string][]byte)
	fmt.Fprintf(&brief, "## A failed workflow run\n\n%s workflow for %s. Run %d at %s concluded %s.\n",
		d.Step, d.Version, d.Create.ObjectID, d.head(), d.Conclusion)
	fmt.Fprintf(&brief, "Run URL: %s\nRefusal: %t.\n", r.runLink(d), d.Judgement.Refusal)
	head, err := r.client.BranchHead(ctx, d.Ref)
	switch {
	case err != nil:
		fmt.Fprintln(&brief, "The current branch head could not be read.")
	case head == "":
		fmt.Fprintf(&brief, "Branch %q does not exist.\n", d.Ref)
	default:
		fmt.Fprintf(&brief, "Branch %q now points at %s.\n", d.Ref, head)
	}
	previous := ""
	for _, earlier := range slices.Backward(rec.Dispatches[:index]) {
		if earlier.Step == CandidateStep && earlier.Version == d.Version && earlier.head() != d.head() {
			previous = earlier.head()
			break
		}
	}
	if previous == "" {
		fmt.Fprintln(&brief, "No earlier candidate at a different head is recorded for this version.")
	} else if patch, err := r.client.ComparePatches(ctx, previous, d.head()); err != nil {
		fmt.Fprintf(&brief, "The diff from the earlier candidate at %s could not be read.\n", previous)
	} else {
		const name = "change.diff"
		files[name] = patch
		fmt.Fprintf(&brief, "Diff from the earlier candidate at %s: %s/%s.\n", previous, sandboxlayout.OutDir, name)
	}
	if len(jobs) == 0 {
		fmt.Fprintln(&brief, "\n### Surprise 1 — the run failed\n\nGitHub reported no failed job.")
	} else {
		checks, err := r.client.MergeCheckRuns(ctx, d.head())
		own := make(map[int64]bool, len(d.Jobs))
		for _, job := range d.Jobs {
			own[job.ID] = true
		}
		passed := make(map[string]bool)
		for _, check := range checks {
			if !own[check.ID] && check.Conclusion == "success" {
				passed[check.Name] = true
			}
		}
		const evidenceLimit = apitransport.MaxMessageSize / 8
		perJob := evidenceLimit / len(jobs)
		for i, job := range jobs {
			fmt.Fprintf(&brief, "\n### Surprise %d — %s\n\n", i+1, judge.EvidencePrefix(job.Name, 240))
			var evidence strings.Builder
			writeJobEvidence(&evidence, job, d.Judgement.Cuts[i].Lines)
			brief.WriteString(judge.EvidencePrefix(evidence.String(), perJob))
			if evidence.Len() > perJob {
				fmt.Fprintln(&brief, "\nAdditional job evidence omitted to fit the brief.")
			}
			if err != nil {
				fmt.Fprintln(&brief, "\nCould not look up other runs on this commit.")
			} else {
				fmt.Fprintf(&brief, "\nSame job passed elsewhere on this commit: %t.\n", passed[job.Name])
			}
		}
	}
	r.addArtifacts(ctx, &brief, files, d.Create.ObjectID, jobs)
	sizes := make(map[string]int, len(files))
	for name, file := range files {
		sizes[name] = len(file)
	}
	apitransport.FitLeaseFiles(files, nil)
	for _, name := range slices.Sorted(maps.Keys(files)) {
		if len(files[name]) < sizes[name] {
			fmt.Fprintf(&brief, "Kept the last %d of %d bytes of %s.\n", len(files[name]), sizes[name], name)
		}
	}
	return brief.String(), files
}

func writeJobEvidence(out *strings.Builder, job github.WorkflowJob, excerpt []string) {
	fmt.Fprintf(out, "%s — %s %s\n", job.Name, job.Conclusion, job.URL)
	for _, step := range job.Steps {
		fmt.Fprintf(out, "Step %s — %s\n", step.Name, step.Conclusion)
	}
	for _, line := range excerpt {
		fmt.Fprintf(out, "> %s\n", line)
	}
}

func (r reconciler) addArtifacts(ctx context.Context, brief *strings.Builder, files map[string][]byte, run int64, jobs []github.WorkflowJob) {
	fmt.Fprintln(brief, "\n### Kept workflow evidence")
	artifacts, err := r.client.WorkflowArtifacts(ctx, run)
	if err != nil {
		fmt.Fprintln(brief, "The artifact list could not be read.")
		return
	}
	if len(artifacts) == 0 {
		fmt.Fprintln(brief, "The run kept no artifacts.")
		return
	}
	words := make(map[string]bool)
	for _, job := range jobs {
		for _, word := range nameWords(job.Name) {
			words[word] = true
		}
	}
	score := make(map[int64]int, len(artifacts))
	for _, archive := range artifacts {
		for _, word := range nameWords(archive.Name) {
			if words[word] {
				score[archive.ID]++
			}
		}
	}
	slices.SortStableFunc(artifacts, func(a, b github.WorkflowArtifact) int {
		return cmp.Or(cmp.Compare(score[b.ID], score[a.ID]), cmp.Compare(a.Size, b.Size))
	})
	downloads, entries := 0, 0
	start := brief.Len()
	for i, archive := range artifacts {
		// Leave room for the other run evidence and the lease files. Each
		// archive's heading and its bounded entry list can add at most one
		// archive's worth of descriptions beyond this threshold.
		if brief.Len()-start >= artifactBriefLimit {
			fmt.Fprintf(brief, "- %d more artifacts omitted to fit the brief.\n", len(artifacts)-i)
			break
		}
		fmt.Fprintf(brief, "- %q (%d bytes). ", judge.EvidencePrefix(archive.Name, 240), archive.Size)
		switch {
		case archive.Expired:
			fmt.Fprintln(brief, "Expired.")
		case archive.Size > archiveLimit:
			fmt.Fprintln(brief, "Exceeds the archive size limit.")
		case downloads == maxArchives || entries == maxEntries:
			fmt.Fprintln(brief, "Omitted by the attachment limit.")
		default:
			downloads++
			data, err := r.client.ArtifactArchive(ctx, archive.ID, archiveLimit)
			if err != nil {
				fmt.Fprintln(brief, "Download unavailable.")
				continue
			}
			z, _ := zip.NewReader(bytes.NewReader(data), int64(len(data)))
			// Archive paths only appear quoted in the brief. Lease files
			// always get generated names, even for an insecure archive path.
			if z == nil {
				fmt.Fprintln(brief, "Archive could not be read.")
				continue
			}
			fmt.Fprintln(brief)
			omitted := 0
			for i, entry := range z.File {
				if entries == maxEntries || i == 4*maxEntries || ctx.Err() != nil {
					omitted += len(z.File) - i
					break
				}
				if !entry.Mode().IsRegular() {
					omitted++
					continue
				}
				text, trimmed, ok := artifactText(entry)
				if !ok {
					omitted++
					continue
				}
				entries++
				name := fmt.Sprintf("evidence-%d.txt", entries)
				files[name] = text
				fmt.Fprintf(brief, "  - %s/%s from %q.", sandboxlayout.OutDir, name, judge.EvidencePrefix(entry.Name, 240))
				if trimmed {
					fmt.Fprint(brief, " Entry truncated.")
				}
				fmt.Fprintln(brief)
			}
			if omitted != 0 {
				fmt.Fprintf(brief, "  - %d non-text, unreadable or excess entries omitted.\n", omitted)
			}
		}
	}
}

func nameWords(name string) []string {
	words := strings.FieldsFunc(strings.ToLower(name), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r)
	})
	slices.Sort(words)
	return slices.Compact(words)
}

func artifactText(entry *zip.File) ([]byte, bool, bool) {
	reader, err := entry.Open()
	if err != nil {
		return nil, false, false
	}
	defer func() { _ = reader.Close() }()
	data, err := io.ReadAll(io.LimitReader(reader, entryLimit+1))
	if err != nil {
		return nil, false, false
	}
	trimmed := len(data) > entryLimit
	if trimmed {
		end := entryLimit
		for !utf8.RuneStart(data[end]) && end > entryLimit-utf8.UTFMax {
			end--
		}
		data = data[:end]
	}
	if !utf8.Valid(data) || strings.ContainsFunc(string(data), func(r rune) bool {
		return unicode.IsControl(r) && !strings.ContainsRune("\n\r\t", r)
	}) {
		return nil, false, false
	}
	return data, trimmed, true
}
