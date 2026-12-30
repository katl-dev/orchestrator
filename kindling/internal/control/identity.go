package control

import "slices"

// identity is who kindling acts as and what it works against. Run sets it
// before the loops start, and it does not change after that.
type identity struct {
	self          string   // the gh user kindling acts as
	trusted       []string // configured trusted logins
	authors       []string // self and trusted logins, for admission and own markers
	defaultBranch string
}

func (i *identity) signIn(self string, trusted []string) {
	i.self, i.trusted = self, trusted
	i.authors = admittedAuthors(self, trusted)
}

// trusts reports whether text by login may reach a model.
func (i *identity) trusts(login string) bool { return slices.Contains(i.authors, login) }

// defaultRef returns the remote-tracking ref for the configured default branch.
// Its prefix must change together with the fetch refspec configured by gitws.Workspace.Sync.
func (i *identity) defaultRef() string { return "origin/" + i.defaultBranch }

func admittedAuthors(self string, trusted []string) []string {
	authors := make([]string, 1, 1+len(trusted))
	authors[0] = self
	for _, login := range trusted {
		if !slices.Contains(authors, login) {
			authors = append(authors, login)
		}
	}
	return authors
}
