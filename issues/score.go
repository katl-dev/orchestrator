// Package issues decides issue intake, ranks issues by similarity of text,
// walks what blocks them, finds cycles and dead ends in dependency graphs,
// and decides whether the issue's spend limits admit its next delivery step.
// It reads and writes nothing outside memory. The caller supplies the data.
package issues

import (
	"cmp"
	"math"
	"regexp"
	"slices"
	"strings"
)

// MatchFloor and StrongFloor are the defaults for Config's floors. MatchFloor
// is the lowest score worth reporting, and StrongFloor the score from which
// two issues are taken to be about the same thing. Both were tuned on katl's issues.
const (
	MatchFloor  = 0.20
	StrongFloor = 0.40
)

type Text struct {
	Title string `json:"title"`
	Body  string `json:"body"`
}

type Match struct {
	Number    int     `json:"number"`
	Score     float64 `json:"score"`
	Identical bool    `json:"identical"`
}

func (m Match) Strong() bool { return m.strongAt(StrongFloor) }

func (m Match) strongAt(floor float64) bool { return m.Identical || m.Score >= floor }

type document struct {
	text   Text
	terms  map[string]float64
	order  []string
	length float64
}

// Scorer ranks text against a corpus of issues by TF-IDF cosine over words and
// identifiers such as paths, issue references and test names, with titles
// weighted above bodies. A query uses the corpus's weights, saved or not.
type Scorer struct {
	documents map[int]document
	idf       map[string]float64
	unseen    float64
}

func NewScorer(corpus map[int]Text) *Scorer {
	s := &Scorer{
		documents: make(map[int]document, len(corpus)),
		idf:       map[string]float64{},
		unseen:    1 + math.Log(float64(len(corpus)+1)),
	}
	for number, text := range corpus {
		doc := documentFor(text)
		for term := range doc.terms {
			s.idf[term]++
		}
		s.documents[number] = doc
	}
	for term, count := range s.idf {
		s.idf[term] = 1 + math.Log(float64(len(corpus)+1)/(count+1))
	}
	for number, doc := range s.documents {
		s.documents[number] = s.weight(doc)
	}
	return s
}

var (
	words       = regexp.MustCompile(`[\pL\pN]+`)
	identifiers = regexp.MustCompile(`#[0-9]+|[\pL\pN_]+(?:[./_-][\pL\pN_]+)+|\b(?:Test|test_)[A-Za-z0-9_]+\b`)
)

const stopWords = " a an and are as at be been but by can could do does for from had has have how if in into is it its must of on or our should so than that the their them then there these they this those to use was we were what when where which will with would you acceptance criteria "

func documentFor(text Text) document {
	doc := document{
		text:  Text{strings.Join(strings.Fields(text.Title), " "), strings.Join(strings.Fields(text.Body), " ")},
		terms: map[string]float64{},
	}
	add := func(value string, weight float64, pattern *regexp.Regexp, prefix string) {
		for _, match := range pattern.FindAllString(value, -1) {
			term := strings.ToLower(match)
			if prefix == "" && (len(term) < 2 || strings.Contains(stopWords, " "+term+" ")) {
				continue
			}
			doc.terms[prefix+term] += weight
		}
	}
	add(text.Title, 2, words, "")
	add(text.Body, 1, words, "")
	add(text.Title, 2, identifiers, "id:")
	add(text.Body, 2, identifiers, "id:")
	for term := range doc.terms {
		doc.order = append(doc.order, term)
	}
	slices.Sort(doc.order)
	return doc
}

func (s *Scorer) weight(doc document) document {
	for _, term := range doc.order {
		idf := cmp.Or(s.idf[term], s.unseen)
		weight := (1 + math.Log(doc.terms[term])) * idf
		doc.terms[term] = weight
		doc.length += weight * weight
	}
	doc.length = math.Sqrt(doc.length)
	return doc
}

// Rank scores t against every issue in the corpus but self, strongest first.
// When self is in the corpus its saved text is the query and t is ignored.
func (s *Scorer) Rank(text Text, self int) []Match {
	query, saved := s.documents[self]
	if !saved {
		query = s.weight(documentFor(text))
	}
	matches := make([]Match, 0, len(s.documents))
	for number, doc := range s.documents {
		if number == self {
			continue
		}
		match := Match{Number: number, Identical: query.text == doc.text}
		if query.length > 0 && doc.length > 0 {
			for _, term := range query.order {
				match.Score += query.terms[term] * doc.terms[term]
			}
			match.Score = min(1, match.Score/(query.length*doc.length))
		}
		matches = append(matches, match)
	}
	slices.SortFunc(matches, func(a, b Match) int {
		if a.Identical != b.Identical {
			if a.Identical {
				return -1
			}
			return 1
		}
		return cmp.Or(cmp.Compare(b.Score, a.Score), cmp.Compare(a.Number, b.Number))
	})
	return matches
}
