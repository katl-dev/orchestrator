package filing

import "github.com/katl-dev/orchestrator/kindling/internal/control/issue"

// The filing verify hook runs while new issues are still reserved. Replaying
// the same source and key leaves the original revision and exclusion in place.
func (f *Filer) RecordFollowUps(home, source int, drafts []issue.Draft, stood []Standing) error {
	doc, err := f.store.Load(home)
	if err != nil {
		return err
	}
	for k, d := range drafts {
		if d.ReviewOrigin == nil {
			continue
		}
		st := stood[k]
		revision := Revision(st.Issue.Title, st.Issue.Body)
		r := issue.FiledReviewFollowUp{
			SourcePR:  source,
			Key:       d.FilingKey(),
			Origin:    *d.ReviewOrigin,
			Revision:  revision,
			Exclusion: d.ReviewOrigin.Exclusion,
		}
		filing := doc.ReviewFilings[source][r.Key]
		mark, markErr := issue.OriginOf(st.Issue, f.trusts)
		switch {
		case st.Matched:
			r.Exclusion = "matched-issue"
			if filing.Origin.Equal(r.Origin) && filing.Matched == st.Issue.Number {
				r.Revision = filing.Revision
			}
		case markErr != nil || mark == nil || mark.For != source || mark.DraftKey() != r.Key || st.Issue.User.Login != f.self() ||
			!filing.Origin.Equal(r.Origin) || filing.Matched != 0 || filing.Revision.Body == "":
			r.Exclusion = "unverified-creation"
		case revision != filing.Revision:
			r.Revision = filing.Revision
			r.Exclusion = "changed-revision"
		}
		if err := f.recordReviewFollowUp(st.Issue.Number, r); err != nil {
			return err
		}
	}
	return nil
}

func (f *Filer) recordReviewFollowUp(number int, record issue.FiledReviewFollowUp) error {
	_, err := f.store.Update(number, func(d *issue.Document) bool {
		for _, r := range d.FiledReviewFollowUps {
			if r.SourcePR == record.SourcePR && r.Key == record.Key {
				return false
			}
		}
		d.FiledReviewFollowUps = append(d.FiledReviewFollowUps, record)
		return true
	})
	return err
}
