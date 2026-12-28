package github

import (
	"context"
	"strings"
)

const itemLinkFields = `{ totalCount nodes { number state repository { nameWithOwner } } }`

const itemLinksQuery = `query ItemLinks($owner: String!, $repo: String!, $number: Int!) {
	repository(owner: $owner, name: $repo) {
		issueOrPullRequest(number: $number) {
			__typename
			... on Issue {
				issueState: state
				blockedBy(first: 100) ` + itemLinkFields + `
				blocking(first: 100) ` + itemLinkFields + `
			}
			... on PullRequest { prState: state headRefName isCrossRepository }
		}
	}
}`

type ItemLink struct {
	Number int
	State  string
}

type ItemLinks struct {
	Items           []ItemLink
	Elsewhere       int
	BeyondFirstPage int
}

type TrackerItem struct {
	PullRequest       bool
	State, HeadRef    string
	IsCrossRepository bool
	BlockedBy, Blocks ItemLinks
}

type graphItemLink struct {
	graphIssueRef
	State string
}

// TrackerItem reads the kind, state and first page of relationship metadata.
func (c *Client) TrackerItem(ctx context.Context, number int) (TrackerItem, error) {
	data, err := graphQuery[struct {
		IssueOrPullRequest *struct {
			Kind                             string `json:"__typename"`
			IssueState, PRState, HeadRefName string
			IsCrossRepository                bool
			BlockedBy, Blocking              connection[graphItemLink]
		}
	}](ctx, c, itemLinksQuery, map[string]any{"number": number})
	if err != nil {
		return TrackerItem{}, err
	}
	node := data.IssueOrPullRequest
	if node == nil {
		return TrackerItem{}, ErrNotFound
	}
	switch node.Kind {
	case "Issue":
		return TrackerItem{State: node.IssueState, BlockedBy: c.itemLinks(node.BlockedBy), Blocks: c.itemLinks(node.Blocking)}, nil
	case "PullRequest":
		return TrackerItem{PullRequest: true, State: node.PRState, HeadRef: node.HeadRefName, IsCrossRepository: node.IsCrossRepository}, nil
	default:
		return TrackerItem{}, ErrNotFound
	}
}

func (c *Client) itemLinks(page connection[graphItemLink]) ItemLinks {
	result := ItemLinks{BeyondFirstPage: max(0, page.TotalCount-len(page.Nodes))}
	for _, node := range page.Nodes {
		if !strings.EqualFold(node.Repository.NameWithOwner, c.owner+"/"+c.repo) {
			result.Elsewhere++
			continue
		}
		result.Items = append(result.Items, ItemLink{Number: node.Number, State: node.State})
	}
	return result
}
