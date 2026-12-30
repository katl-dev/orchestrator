package issue

import "slices"

// FollowupDraft is the draft that files a spike's follow-up.
func FollowupDraft(f Followup, areas []string, blocks []int) Draft {
	return Draft{Key: f.Key, Title: f.Title, Body: f.Body, Kind: f.Kind, Areas: areas, Blocks: blocks, After: slices.Clone(f.After)}
}
