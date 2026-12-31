// Command gofmtlayout formats a checkout: it groups imports with gci, applies
// gofumpt with its extra rules, and lays out brackets and composite literals.
// A closing bracket goes on its own line when its opener ends one. A composite
// literal written over several lines with elements sharing one of them is
// rewritten onto one line where it fits and reads clearly, or else with one
// element per line. The layout step only changes newlines, spacing and trailing
// commas, and refuses a result whose tokens or comments would otherwise differ.
package main

import (
	"bytes"
	"flag"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/scanner"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"
)

var limit = 120

type tok struct {
	tok      token.Token
	lit      string
	off, end int
	line     int
	endLine  int
}

type source struct {
	code     []tok // without comments and automatic semicolons
	comments []tok
	all      []tok // code and comments in order
}

func scan(src []byte) source {
	fset := token.NewFileSet()
	f := fset.AddFile("", -1, len(src))
	var s scanner.Scanner
	s.Init(f, src, nil, scanner.ScanComments)
	var out source
	for {
		pos, t, lit := s.Scan()
		if t == token.EOF {
			return out
		}
		if t == token.SEMICOLON && lit == "\n" {
			continue
		}
		text := lit
		if text == "" {
			text = t.String()
		}
		off := f.Offset(pos)
		line := f.Line(pos)
		k := tok{t, text, off, off + len(text), line, line + strings.Count(text, "\n")}
		out.all = append(out.all, k)
		if t == token.COMMENT {
			out.comments = append(out.comments, k)
		} else {
			out.code = append(out.code, k)
		}
	}
}

type stats struct {
	closer, element, commas int
	joined, split           int
	tables                  []string
	skipped                 []string
}

type edit struct {
	comma bool
	nl    bool
	// join replaces src up to end with text, removing line breaks.
	end  int
	text string
}

type kind int

const (
	other kind = iota // no separator may precede the closer
	list              // closer takes a trailing comma
	stmts             // newline alone terminates
)

func pass(name string, src []byte, st *stats) (map[int]*edit, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, name, src, parser.ParseComments)
	if err != nil {
		return nil, err
	}
	off := func(p token.Pos) int { return fset.Position(p).Offset }
	kinds := map[int]kind{}
	set := func(p token.Pos, k kind) {
		if p.IsValid() {
			kinds[off(p)] = k
		}
	}
	params := func(l *ast.FieldList) {
		if l != nil {
			set(l.Opening, list)
		}
	}
	var lits []*ast.CompositeLit
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			set(n.Lparen, list)
		case *ast.CompositeLit:
			set(n.Lbrace, list)
			lits = append(lits, n)
		case *ast.IndexExpr:
			set(n.Lbrack, list)
		case *ast.IndexListExpr:
			set(n.Lbrack, list)
		case *ast.FuncType:
			params(n.TypeParams)
			params(n.Params)
			params(n.Results)
		case *ast.FuncDecl:
			params(n.Recv)
		case *ast.TypeSpec:
			params(n.TypeParams)
		case *ast.StructType:
			set(n.Fields.Opening, stmts)
		case *ast.InterfaceType:
			set(n.Methods.Opening, stmts)
		case *ast.BlockStmt:
			set(n.Lbrace, stmts)
		case *ast.GenDecl:
			set(n.Lparen, stmts)
		}
		return true
	})

	s := scan(src)
	at := map[int]int{} // offset to index in code
	for i, t := range s.code {
		at[t.off] = i
	}
	edits := map[int]*edit{}
	get := func(o int) *edit {
		if edits[o] == nil {
			edits[o] = &edit{}
		}
		return edits[o]
	}
	// ownLine moves the closer at code index c to its own line.
	var joins [][2]int // byte ranges being put on one line
	inJoin := func(o int) bool {
		for _, j := range joins {
			if o >= j[0] && o < j[1] {
				return true
			}
		}
		return false
	}
	ownLine := func(o, c int, count *int) {
		if inJoin(s.code[o].off) {
			return
		}
		closer, prev := s.code[c], s.code[c-1]
		if prev.endLine != closer.line {
			return
		}
		k := kinds[s.code[o].off]
		comma := k == list && c-1 != o && prev.tok != token.COMMA
		if k == other && c-1 != o && endsStatement(prev.tok) {
			st.skipped = append(st.skipped, fmt.Sprintf("%s:%d: %q cannot move to its own line", name, closer.line, closer.lit))
			return
		}
		e := get(closer.off)
		if !e.nl {
			e.nl = true
			*count++
		}
		if comma {
			get(prev.end).comma = true
		}
	}

	var stack []int
	match := map[int]int{}
	var pairs [][2]int
	for i, t := range s.code {
		switch t.tok {
		case token.LPAREN, token.LBRACK, token.LBRACE:
			stack = append(stack, i)
		case token.RPAREN, token.RBRACK, token.RBRACE:
			o := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			match[o] = i
			pairs = append(pairs, [2]int{o, i})
		}
	}

	// Outer constructs come first. Once one changes, whatever shares its lines
	// waits for the next pass, which measures the reformatted source.
	var busy [][2]int
	free := func(o, c int) bool {
		for _, b := range busy {
			if s.code[o].line <= b[1] && s.code[c].line >= b[0] {
				return false
			}
		}
		return true
	}
	claim := func(o, c int) { busy = append(busy, [2]int{s.code[o].line, s.code[c].line}) }
	join := func(o, c int, text string) {
		edits[s.code[o].off] = &edit{end: s.code[c].end, text: text}
		joins = append(joins, [2]int{s.code[o].off, s.code[c].end})
		claim(o, c)
	}
	hasComment := func(o, c int) bool {
		i := sort.Search(len(s.comments), func(i int) bool { return s.comments[i].off >= s.code[o].off })
		return i < len(s.comments) && s.comments[i].off < s.code[c].end
	}

	for _, l := range lits {
		o := at[off(l.Lbrace)]
		c := match[o]
		if !free(o, c) {
			continue
		}
		// The separator is the first token after an element.
		after := func(el ast.Expr) int {
			return sort.Search(len(s.code), func(i int) bool { return s.code[i].off >= off(el.End()) })
		}
		shared := false
		for i := 1; i < len(l.Elts); i++ {
			shared = shared || s.code[after(l.Elts[i-1])-1].endLine == s.code[at[off(l.Elts[i].Pos())]].line
		}
		if !shared || s.code[o].line == s.code[c].line {
			continue
		}
		text := oneLine(src, s.code, o, c)
		if width(src, s.code[o].off, s.code[c].end, text) <= limit && !hasComment(o, c) && flat(l) && !table(l) {
			join(o, c, text)
			st.joined++
			continue
		}
		if numericTable(l, s.code, at, off) {
			st.tables = append(st.tables, fmt.Sprintf("%s:%d", name, s.code[o].line))
			continue
		}
		before := len(edits)
		newlines := st.element + st.closer
		sep := o
		for _, el := range l.Elts {
			first := at[off(el.Pos())]
			if first-1 != sep {
				return nil, fmt.Errorf("%s:%d: unexpected token before element", name, s.code[first].line)
			}
			if s.code[sep].endLine == s.code[first].line {
				e := get(s.code[sep].end)
				if !e.nl {
					e.nl = true
					st.element++
				}
			}
			sep = after(el)
		}
		ownLine(o, c, &st.closer)
		if len(edits) != before || st.element+st.closer != newlines {
			claim(o, c)
			st.split++
		}
	}

	for _, p := range pairs {
		if o, c := p[0], p[1]; c != o+1 && s.code[o+1].line > s.code[o].line {
			ownLine(o, c, &st.closer)
		}
	}
	return edits, nil
}

// oneLine renders the tokens from code[o] to code[c] without line breaks.
func oneLine(src []byte, code []tok, o, c int) string {
	var b strings.Builder
	var last token.Token
	end := code[o].off
	for i := o; i <= c; i++ {
		t := code[i]
		if t.tok == token.COMMA && i < c && closes(code[i+1].tok) {
			continue
		}
		if t.off > end && !opens(last) && !closes(t.tok) && t.tok != token.COMMA {
			b.WriteByte(' ')
		}
		b.Write(src[t.off:t.end])
		last, end = t.tok, t.end
	}
	return b.String()
}

func opens(t token.Token) bool {
	return t == token.LPAREN || t == token.LBRACK || t == token.LBRACE
}

func closes(t token.Token) bool {
	return t == token.RPAREN || t == token.RBRACK || t == token.RBRACE
}

// width is the column count of the line that would result from replacing
// src[from:to] with text, with tabs as four columns. Alignment padding is
// ignored because it changes with the layout being decided.
func width(src []byte, from, to int, text string) int {
	start := bytes.LastIndexByte(src[:from], '\n') + 1
	stop := len(src)
	if i := bytes.IndexByte(src[to:], '\n'); i >= 0 {
		stop = to + i
	}
	head := string(src[start:from])
	body := strings.TrimLeft(head, "\t")
	tabs := len(head) - len(body)
	line := padding.ReplaceAllString(body, " ") + text + padding.ReplaceAllString(string(src[to:stop]), " ")
	return 4*tabs + utf8.RuneCountInString(line)
}

var padding = regexp.MustCompile(` {2,}`)

// flat reports whether nothing under n needs lines of its own.
func flat(n ast.Node) bool {
	ok := true
	ast.Inspect(n, func(c ast.Node) bool {
		switch c := c.(type) {
		case *ast.FuncLit:
			ok = false
		case *ast.StructType:
			ok = ok && len(c.Fields.List) < 2
		case *ast.InterfaceType:
			ok = ok && len(c.Methods.List) < 2
		case *ast.BasicLit:
			ok = ok && !strings.Contains(c.Value, "\n")
		}
		return ok
	})
	return ok
}

// table reports whether two or more elements of l are themselves literals.
func table(l *ast.CompositeLit) bool {
	rows := 0
	for _, e := range l.Elts {
		if kv, ok := e.(*ast.KeyValueExpr); ok {
			e = kv.Value
		}
		if u, ok := e.(*ast.UnaryExpr); ok {
			e = u.X
		}
		if _, ok := e.(*ast.CompositeLit); ok {
			rows++
		}
	}
	return rows > 1
}

// numericTable reports whether l is an array or slice of numbers or characters
// packed several to a row, such as a byte table, whose rows are meaningful.
func numericTable(l *ast.CompositeLit, code []tok, at map[int]int, off func(token.Pos) int) bool {
	packed := false
	last := -1
	for _, el := range l.Elts {
		e := el
		if u, ok := e.(*ast.UnaryExpr); ok {
			e = u.X
		}
		b, ok := e.(*ast.BasicLit)
		if !ok || b.Kind == token.STRING {
			return false
		}
		line := code[at[off(el.Pos())]].line
		packed = packed || line == last
		last = line
	}
	return packed
}

func endsStatement(t token.Token) bool {
	switch t {
	case token.IDENT, token.INT, token.FLOAT, token.IMAG, token.CHAR, token.STRING,
		token.BREAK, token.CONTINUE, token.FALLTHROUGH, token.RETURN,
		token.INC, token.DEC, token.RPAREN, token.RBRACK, token.RBRACE:
		return true
	}
	return false
}

func apply(src []byte, edits map[int]*edit, st *stats) []byte {
	offs := make([]int, 0, len(edits))
	for o := range edits {
		offs = append(offs, o)
	}
	slices.Sort(offs)
	var b bytes.Buffer
	last := 0
	for _, o := range offs {
		if o < last {
			continue
		}
		b.Write(src[last:o])
		last = o
		if edits[o].end > 0 {
			b.WriteString(edits[o].text)
			last = edits[o].end
			continue
		}
		if edits[o].comma {
			b.WriteByte(',')
			st.commas++
		}
		if edits[o].nl {
			b.WriteByte('\n')
		}
	}
	b.Write(src[last:])
	return b.Bytes()
}

// signature lists what a layout change must preserve: every token and comment
// in order, apart from semicolons and trailing commas, and whether each line
// comment trails code.
func signature(src []byte) []string {
	all := scan(src).all
	var out []string
	for i, t := range all {
		switch {
		case t.tok == token.SEMICOLON:
			continue
		case t.tok == token.COMMA:
			j := i + 1
			for j < len(all) && all[j].tok == token.COMMENT {
				j++
			}
			if j < len(all) && (all[j].tok == token.RPAREN || all[j].tok == token.RBRACK || all[j].tok == token.RBRACE) {
				continue
			}
		}
		s := t.lit
		if t.tok == token.COMMENT {
			// gofmt reindents the inner lines of block comments.
			lines := strings.Split(s, "\n")
			for k := range lines {
				lines[k] = strings.TrimSpace(lines[k])
			}
			s = strings.Join(lines, "\n")
			if strings.HasPrefix(s, "//") {
				s = fmt.Sprintf("%s trailing=%t", s, i > 0 && all[i-1].endLine == t.line)
			}
		}
		out = append(out, s)
	}
	return out
}

func verify(before, after []byte) error {
	a, b := signature(before), signature(after)
	for i := 0; i < len(a) || i < len(b); i++ {
		if i >= len(a) || i >= len(b) || a[i] != b[i] {
			return fmt.Errorf("tokens or comments differ at %d: %q became %q", i,
				a[max(0, i-3):min(len(a), i+3)], b[max(0, i-3):min(len(b), i+3)])
		}
	}
	return nil
}

func rewrite(name string, src []byte, st *stats) ([]byte, error) {
	cur := src
	for range 50 {
		edits, err := pass(name, cur, st)
		if err != nil {
			return nil, err
		}
		if len(edits) == 0 {
			if bytes.Equal(cur, src) {
				return src, nil
			}
			return cur, verify(src, cur)
		}
		cur, err = format.Source(apply(cur, edits, st))
		if err != nil {
			return nil, err
		}
	}
	return nil, fmt.Errorf("%s: no fixed point", name)
}

// sourceFiles lists the hand-written Go files under root. Fixtures under
// testdata are data, so they are left alone.
func sourceFiles(root string) ([]string, error) {
	var out []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			n := d.Name()
			if path != root && (strings.HasPrefix(n, ".") || strings.HasPrefix(n, "_") || n == "testdata" || n == "vendor") {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || !strings.HasSuffix(path, ".go") {
			return nil
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ParseComments|parser.PackageClauseOnly)
		if err != nil {
			return err
		}
		if !ast.IsGenerated(f) {
			out = append(out, path)
		}
		return nil
	})
	return out, err
}

func main() {
	listOnly := flag.Bool("l", false, "list files that would change")
	verbose := flag.Bool("v", false, "print layout counts and exempted tables")
	flag.IntVar(&limit, "limit", limit, "column limit for joining a literal onto one line, tabs counting four")
	flag.Parse()
	// The flag package stops at the first argument, so a trailing -l would
	// otherwise be ignored and the files rewritten.
	if flag.NArg() > 1 {
		fail(fmt.Errorf("usage: gofmtlayout [flags] [checkout]"))
	}
	root := "."
	if flag.NArg() > 0 {
		root = flag.Arg(0)
	}
	f, err := newFormatter(root)
	fail(err)
	paths, err := sourceFiles(root)
	fail(err)

	var st stats
	changed, bad := 0, false
	for _, p := range paths {
		src, err := os.ReadFile(p)
		fail(err)
		out, err := f.format(p, src, &st)
		if err != nil {
			fmt.Fprintln(os.Stderr, p+":", err)
			bad = true
			continue
		}
		if bytes.Equal(out, src) {
			continue
		}
		changed++
		if *listOnly {
			rel, err := filepath.Rel(root, p)
			fail(err)
			fmt.Println(rel)
			continue
		}
		fail(os.WriteFile(p, out, 0o644))
	}

	if *verbose {
		fmt.Fprintf(os.Stderr, "files=%d changed=%d closers=%d literalsJoined=%d literalsSplit=%d elements=%d tables=%d skipped=%d\n",
			len(paths), changed, st.closer, st.joined, st.split, st.element, len(st.tables), len(st.skipped))
		for _, s := range st.tables {
			fmt.Fprintln(os.Stderr, "table", s)
		}
	}
	for _, s := range slices.Compact(st.skipped) {
		fmt.Fprintln(os.Stderr, "skipped", s)
	}
	if bad {
		os.Exit(1)
	}
}

func fail(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
