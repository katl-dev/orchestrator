package controlplane

import "context"

// OverLimitDraft identifies found work left unfiled when a release reached its limit.
type OverLimitDraft struct {
	Source int
	Key    string
	Title  string
}

// FoundWork reports a release's saved filing and admission allotments.
type FoundWork struct {
	Filed     int
	Joined    int
	OverLimit []OverLimitDraft
}

// FoundWork reads the release's decisions from filing snapshots. An allotted
// draft counts even if its create has yet to be confirmed.
func (s *Store) FoundWork(ctx context.Context, releaseKey string) (FoundWork, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT json_extract(draft.value, '$.found.source') AS source, draft.key,
			json_extract(draft.value, '$.write.title'),
			json_extract(draft.value, '$.found.milestone'),
			json_extract(draft.value, '$.found.over_limit')
		FROM filings
		CROSS JOIN json_each(NULLIF(CAST(filings.data AS TEXT), ''), '$.drafts') AS draft
		WHERE json_extract(draft.value, '$.found.release_key') = ?
		ORDER BY source, draft.key, filings.id
	`, releaseKey)
	if err != nil {
		return FoundWork{}, err
	}
	defer func() { _ = rows.Close() }()

	var work FoundWork
	for rows.Next() {
		var draft OverLimitDraft
		var milestone int
		var overLimit bool
		if err := rows.Scan(&draft.Source, &draft.Key, &draft.Title, &milestone, &overLimit); err != nil {
			return FoundWork{}, err
		}
		if overLimit {
			work.OverLimit = append(work.OverLimit, draft)
		} else {
			work.Filed++
			if milestone != 0 {
				work.Joined++
			}
		}
	}
	return work, rows.Err()
}
