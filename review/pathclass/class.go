// Package pathclass defines the path classes shared by review and role results.
package pathclass

// Class is a mutually exclusive path class.
type Class string

const (
	Other Class = "other"
	Code  Class = "code"
	Tests Class = "tests"
	Docs  Class = "documentation"
)
