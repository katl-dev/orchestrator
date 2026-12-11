package admission

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode"
)

// selection is the set of fields a GraphQL query asks for. The fake GitHub
// answers with only those fields, as GitHub does, so a field dropped from a
// production query disappears from the test's response too instead of being
// served from the fixture regardless.
type selection struct{ fields map[string]*selection }

// parseSelection reads the selection set of a query, past its variable list.
// It handles what the control plane's queries use: arguments, aliases and inline
// fragments, whose fields it merges into the enclosing set.
func parseSelection(t *testing.T, query string) *selection {
	t.Helper()
	var tokens []string
	for rest := query; rest != ""; {
		switch r := rune(rest[0]); {
		case unicode.IsSpace(r) || r == ',':
			rest = rest[1:]
		case strings.HasPrefix(rest, "..."):
			tokens, rest = append(tokens, "..."), rest[3:]
		case unicode.IsLetter(r) || r == '_' || r == '$':
			end := strings.IndexFunc(rest, func(c rune) bool { return !unicode.IsLetter(c) && !unicode.IsDigit(c) && c != '_' && c != '$' })
			if end < 0 {
				end = len(rest)
			}
			tokens, rest = append(tokens, rest[:end]), rest[end:]
		default:
			tokens, rest = append(tokens, rest[:1]), rest[1:]
		}
	}
	pos := 0
	skipParens := func() {
		if pos >= len(tokens) || tokens[pos] != "(" {
			return
		}
		for depth := 0; pos < len(tokens); pos++ {
			switch tokens[pos] {
			case "(":
				depth++
			case ")":
				if depth--; depth == 0 {
					pos++
					return
				}
			}
		}
	}
	var set func() *selection
	set = func() *selection {
		s := &selection{fields: map[string]*selection{}}
		pos++ // The opening brace.
		for pos < len(tokens) && tokens[pos] != "}" {
			if tokens[pos] == "..." {
				pos += 2 // "on" and the type.
				for key, child := range set().fields {
					s.fields[key] = child
				}
				continue
			}
			key := tokens[pos]
			pos++
			if pos < len(tokens) && tokens[pos] == ":" {
				key = tokens[pos-1]
				pos += 2
			}
			skipParens()
			child := &selection{}
			if pos < len(tokens) && tokens[pos] == "{" {
				child = set()
			}
			s.fields[key] = child
		}
		pos++ // The closing brace.
		return s
	}
	skipParens()
	for pos < len(tokens) && tokens[pos] != "(" && tokens[pos] != "{" {
		pos++ // "query" and its name.
	}
	skipParens()
	if pos >= len(tokens) {
		t.Fatalf("no selection set in query %.40s", query)
	}
	return set()
}

// project returns value cut down to the selected fields. Values are first
// round-tripped through JSON so fixtures may hold any Go value.
func (s *selection) project(t *testing.T, value any) any {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var plain any
	if err := json.Unmarshal(encoded, &plain); err != nil {
		t.Fatal(err)
	}
	return s.cut(plain)
}

func (s *selection) cut(value any) any {
	if len(s.fields) == 0 {
		return value
	}
	switch v := value.(type) {
	case map[string]any:
		out := map[string]any{}
		for key, child := range s.fields {
			if field, ok := v[key]; ok {
				out[key] = child.cut(field)
			}
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = s.cut(item)
		}
		return out
	}
	return value
}

func TestSelectionProjectsOnlyWhatIsAsked(t *testing.T) {
	query := `query Q($owner: String!, $after: String) {
		repository(owner: $owner) {
			issue(number: 1) {
				comments(first: 100, after: $after) {
					pageInfo { hasNextPage }
					nodes { body ... on Bot { databaseId } alias: author { __typename } }
				}
			}
		}
	}`
	root := parseSelection(t, query)
	issue := root.fields["repository"].fields["issue"]
	got := issue.project(t, map[string]any{
		"extra": 1,
		"comments": map[string]any{
			"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "x"},
			"nodes":    []any{map[string]any{"body": "b", "editor": "e", "databaseId": 3, "alias": map[string]any{"__typename": "Bot", "x": 1}}},
		},
	})
	encoded, _ := json.Marshal(got)
	want := `{"comments":{"nodes":[{"alias":{"__typename":"Bot"},"body":"b","databaseId":3}],"pageInfo":{"hasNextPage":true}}}`
	if string(encoded) != want {
		t.Errorf("projection = %s, want %s", encoded, want)
	}
}
