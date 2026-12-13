// Package githubrepo holds the identity and name rules for repositories on GitHub.
package githubrepo

import "strings"

const Host = "github.com"

// Split checks the owner/name form and returns the two components.
func Split(repository string) (owner, name string, ok bool) {
	owner, name, _ = strings.Cut(repository, "/")
	invalidChar := func(c rune) bool {
		return (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-'
	}
	if owner == "" || name == "" || name == "." || name == ".." ||
		strings.ContainsFunc(owner, invalidChar) ||
		strings.ContainsFunc(name, func(c rune) bool { return c != '.' && c != '_' && invalidChar(c) }) {
		return "", "", false
	}
	return owner, name, true
}
