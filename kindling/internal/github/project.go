package github

import (
	"context"
	"fmt"
	"strings"
)

// ProjectField identifies a project's single-select Status field and options.
type ProjectField struct {
	ProjectID string
	FieldID   string
	Options   map[string]string
}

func (c *Client) ProjectStatusField(ctx context.Context, owner string, number int) (ProjectField, error) {
	const query = `query($org: String!, $number: Int!) {
  organization(login: $org) {
    projectV2(number: $number) {
      id field(name: "Status") { ... on ProjectV2SingleSelectField { id options { id name } } }
    }
  }
}`
	var resp struct {
		Organization struct {
			ProjectV2 struct {
				ID    string
				Field struct {
					ID      string
					Options []struct{ ID, Name string }
				}
			}
		}
	}
	if err := c.query(ctx, query, map[string]any{"org": owner, "number": number}, &resp); err != nil {
		return ProjectField{}, err
	}
	p := resp.Organization.ProjectV2
	if p.ID == "" || p.Field.ID == "" {
		return ProjectField{}, fmt.Errorf("organization project %s/%d has no accessible single-select Status field", owner, number)
	}
	field := ProjectField{ProjectID: p.ID, FieldID: p.Field.ID, Options: map[string]string{}}
	for _, option := range p.Field.Options {
		field.Options[option.Name] = option.ID
	}
	return field, nil
}

type ProjectItem struct {
	ContentID string
	ItemID    string
	OptionID  string
}

func (c *Client) ProjectItem(ctx context.Context, owner string, number, issue int) (ProjectItem, error) {
	const query = `query($owner: String!, $name: String!, $n: Int!, $after: String) {
  repository(owner: $owner, name: $name) {
    issue(number: $n) {
      id projectItems(first: 100, after: $after, includeArchived: true) {
        pageInfo { hasNextPage endCursor }
        nodes {
          id project { number owner { ... on Organization { login } } }
          fieldValueByName(name: "Status") { ... on ProjectV2ItemFieldSingleSelectValue { optionId } }
        }
      }
    }
  }
}`
	vars := map[string]any{"n": issue, "after": nil}
	for {
		var resp struct {
			Repository struct {
				Issue struct {
					ID           string
					ProjectItems struct {
						PageInfo gqlPage
						Nodes    []struct {
							ID      string
							Project struct {
								Number int
								Owner  struct{ Login string }
							}
							FieldValueByName struct{ OptionID string }
						}
					}
				}
			}
		}
		if err := c.query(ctx, query, vars, &resp); err != nil {
			return ProjectItem{}, err
		}
		i := resp.Repository.Issue
		if i.ID == "" {
			return ProjectItem{}, fmt.Errorf("issue #%d has no accessible node ID", issue)
		}
		for _, item := range i.ProjectItems.Nodes {
			if item.Project.Number == number && strings.EqualFold(item.Project.Owner.Login, owner) {
				return ProjectItem{ContentID: i.ID, ItemID: item.ID, OptionID: item.FieldValueByName.OptionID}, nil
			}
		}
		if !i.ProjectItems.PageInfo.HasNextPage {
			return ProjectItem{ContentID: i.ID}, nil
		}
		vars["after"] = i.ProjectItems.PageInfo.EndCursor
	}
}

// AddProjectItem returns the existing item when the issue is already on the project.
func (c *Client) AddProjectItem(ctx context.Context, projectID, contentID string) (string, error) {
	const mutation = `mutation($project: ID!, $content: ID!) {
  addProjectV2ItemById(input: {projectId: $project, contentId: $content}) { item { id } }
}`
	var resp struct {
		AddProjectV2ItemByID struct {
			Item struct{ ID string }
		}
	}
	if err := c.query(ctx, mutation, map[string]any{"project": projectID, "content": contentID}, &resp); err != nil {
		return "", err
	}
	if resp.AddProjectV2ItemByID.Item.ID == "" {
		return "", fmt.Errorf("adding project item returned no item ID")
	}
	return resp.AddProjectV2ItemByID.Item.ID, nil
}

// SetProjectStatus is safe to repeat with the same value. The caller reads the
// item on each pass to avoid redundant writes and settle lost responses.
func (c *Client) SetProjectStatus(ctx context.Context, projectID, itemID, fieldID, optionID string) error {
	const mutation = `mutation($project: ID!, $item: ID!, $field: ID!, $option: String!) {
  updateProjectV2ItemFieldValue(input: {projectId: $project, itemId: $item, fieldId: $field, value: {singleSelectOptionId: $option}}) { clientMutationId }
}`
	return c.query(ctx, mutation, map[string]any{"project": projectID, "item": itemID, "field": fieldID, "option": optionID}, nil)
}
