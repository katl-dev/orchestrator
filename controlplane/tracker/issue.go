package tracker

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/katl-dev/orchestrator/controlplane/admission"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/queue"
)

const (
	latestComments = 3
	commentBudget  = 16_000
	answerRunes    = 240_000
	noteRunes      = 1024 // Reserve for omission and truncation notices.
)

type IssueRequest struct {
	Number               int
	AllComments, Reviews bool
}

func (r *Reader) ReadIssue(ctx context.Context, req IssueRequest) (string, error) {
	if req.Number < 1 {
		return "", fmt.Errorf("%w: issue or pull request number must be positive", ErrBadRequest)
	}
	cfg, _, configured := r.store.Target()
	if !configured {
		return "", ErrNotReady
	}
	item, err := r.client.TrackerItem(ctx, req.Number)
	if err != nil {
		return "", itemError(err)
	}
	if item.PullRequest {
		issue, recorded, err := r.recordedPR(ctx, item.HeadRef, req.Number, item.IsCrossRepository)
		if err != nil {
			return "", err
		}
		m, err := r.admitter.PRMaterial(ctx, req.Number, recorded.Title, recorded.Body)
		if err != nil {
			return "", itemError(err)
		}
		return formatIssue(req, item, m, issue, "", 0), nil
	}

	m, err := r.admitter.IssueMaterial(ctx, req.Number, cfg.Work.ReadyLabel)
	if err != nil {
		return "", itemError(err)
	}
	var plan string
	var generation int64
	if m.Admitted {
		plan, generation, err = r.records.Plan(ctx, req.Number)
		if err != nil {
			return "", err
		}
	}
	return formatIssue(req, item, m, 0, plan, generation), nil
}

func (r *Reader) recordedPR(ctx context.Context, headRef string, number int, crossRepository bool) (int, queue.Text, error) {
	if crossRepository {
		return 0, queue.Text{}, nil
	}
	return r.records.PullRequest(ctx, headRef, number)
}

func itemError(err error) error {
	if errors.Is(err, github.ErrNotFound) {
		return ErrUnknownItem
	}
	return err
}

func formatIssue(req IssueRequest, item github.TrackerItem, m admission.Material, workIssue int, plan string, generation int64) string {
	var b strings.Builder
	kind := "issue"
	if item.PullRequest {
		kind = "pull"
	}
	fmt.Fprintf(&b, "#%d (%s, %s)\n", req.Number, kind, strings.ToLower(item.State))
	if !m.Admitted && !item.PullRequest {
		b.WriteString("Issue title and body withheld.\n")
		return b.String()
	}
	if workIssue != 0 {
		fmt.Fprintf(&b, "WorkItem issue #%d\n", workIssue)
	}
	writeLinks(&b, "blocked by", item.BlockedBy)
	writeLinks(&b, "blocks", item.Blocks)

	remaining := answerRunes - noteRunes - utf8.RuneCountInString(b.String())
	if m.Admitted {
		writeItemPart(&b, &remaining, "Title", "\n", m.Title.String())
		writeItemPart(&b, &remaining, "Body", "\n", m.Body.String())
	} else {
		b.WriteString("Pull request title and body withheld.\n")
	}
	if generation != 0 {
		writeItemPart(&b, &remaining, "Plan", fmt.Sprintf("\nPlan (generation %d)\n", generation), plan)
	}

	var comments, reviews []admission.Comment
	var reviewCount int
	for _, comment := range m.Comments {
		switch comment.Kind {
		case github.KindIssueComment:
			comments = append(comments, comment)
		case github.KindReview, github.KindReviewComment:
			reviews = append(reviews, comment)
			if comment.Kind == github.KindReview {
				reviewCount++
			}
		}
	}

	sortComments(comments)
	total := len(comments)
	var newestCut bool
	if !req.AllComments {
		comments, newestCut = latestConversation(comments)
	}
	if skipped := total - len(comments); skipped > 0 {
		fmt.Fprintf(&b, "\nomitted: %d earlier comments of %d; call read_issue with all_comments=true to read them\n", skipped, total)
	}
	if newestCut {
		b.WriteString("\nNewest comment cut to the latest-comments limit; use all_comments=true to read it.\n")
	}
	if omitted, cut := writeThread(&b, &remaining, comments, newestCut); omitted > 0 || cut {
		fmt.Fprintf(&b, "\nConversation cut to the output limit (%d comments omitted).\n", omitted)
	}
	switch {
	case !req.Reviews && len(reviews) > 0:
		fmt.Fprintf(&b, "\nomitted: %d reviews and %d review comments; call read_issue with reviews=true to read them\n", reviewCount, len(reviews)-reviewCount)
	case req.Reviews:
		sortComments(reviews)
		if omitted, cut := writeThread(&b, &remaining, reviews, false); omitted > 0 || cut {
			fmt.Fprintf(&b, "\nReviews cut to the output limit (%d entries omitted). Try reviews=true without all_comments.\n", omitted)
		}
	}
	fmt.Fprintf(&b, "\n%d texts withheld. %d App texts left out.\n", m.Withheld, m.AppTexts)
	return b.String()
}

func writeLinks(b *strings.Builder, label string, links github.ItemLinks) {
	if len(links.Items) == 0 && links.Elsewhere == 0 && links.BeyondFirstPage == 0 {
		return
	}
	fmt.Fprintf(b, "%s:", label)
	for _, link := range links.Items {
		fmt.Fprintf(b, " #%d (%s)", link.Number, strings.ToLower(link.State))
	}
	if links.Elsewhere != 0 || links.BeyondFirstPage != 0 {
		fmt.Fprintf(b, " omitted %d in other repositories and %d beyond the first 100", links.Elsewhere, links.BeyondFirstPage)
	}
	b.WriteByte('\n')
}

func writeItemPart(b *strings.Builder, remaining *int, label, header, body string) {
	prefix, cut := cutRunes(header+body+"\n", *remaining)
	b.WriteString(prefix)
	*remaining -= utf8.RuneCountInString(prefix)
	if cut {
		fmt.Fprintf(b, "\n%s cut to the output limit.\n", label)
	}
}

func sortComments(comments []admission.Comment) {
	slices.SortStableFunc(comments, func(a, b admission.Comment) int {
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID, b.ID))
	})
}

// Default reads show up to three recent comments, always including the newest.
func latestConversation(comments []admission.Comment) ([]admission.Comment, bool) {
	remaining := commentBudget
	first := len(comments)
	for i := len(comments) - 1; i >= max(0, len(comments)-latestComments); i-- {
		size := utf8.RuneCountInString(comments[i].Body.String())
		if size > remaining && first != len(comments) {
			break
		}
		remaining -= size
		first = i
	}
	return comments[first:], remaining < 0
}

func writeThread(b *strings.Builder, remaining *int, comments []admission.Comment, limitNewest bool) (omitted int, cut bool) {
	var blocks []string
	for i := len(comments) - 1; i >= 0; i-- {
		c := comments[i]
		kind := strings.ReplaceAll(c.Kind, "_", " ")
		if c.State != "" {
			kind += ", " + strings.ToLower(c.State)
		}
		header := fmt.Sprintf("\n--- %s, %s\n", kind, c.CreatedAt.UTC().Format(time.RFC3339))
		room := *remaining - utf8.RuneCountInString(header) - 1
		if room <= 0 {
			break
		}
		body := c.Body.String()
		if limitNewest && i == len(comments)-1 {
			body, _ = cutRunes(body, commentBudget)
		}
		body, clipped := cutRunes(body, room)
		blocks = append(blocks, header+body+"\n")
		*remaining -= utf8.RuneCountInString(blocks[len(blocks)-1])
		if clipped {
			cut = true
			break
		}
	}
	for i := len(blocks) - 1; i >= 0; i-- {
		b.WriteString(blocks[i])
	}
	return len(comments) - len(blocks), cut
}
