package issues

// SingleSelectField describes an issue field and the options it offers.
type SingleSelectField struct {
	ID         string
	DatabaseID int64
	Name       string
	Options    []string
}
