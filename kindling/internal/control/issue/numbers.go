package issue

import (
	"fmt"
	"strings"
)

// NumberList names the issues as "#1, #2".
func NumberList(ns []int) string {
	refs := make([]string, len(ns))
	for i, n := range ns {
		refs[i] = fmt.Sprintf("#%d", n)
	}
	return strings.Join(refs, ", ")
}
