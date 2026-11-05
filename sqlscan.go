package main

import (
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

type tokenKind int

const (
	tokWord    tokenKind = iota // a bare word: a keyword or a name
	tokIdent                    // a quoted identifier
	tokLiteral                  // a string or a number
	tokPunct
)

type token struct {
	kind  tokenKind
	text  string // the word or punctuation as written, or a quoted identifier's name
	scope int    // the parentheses this token sits in; see scan
	child int    // for "(", the scope it opens
	pos   int    // the offset where the token starts
}

func (t token) isPunct(p string) bool { return t.kind == tokPunct && t.text == p }

// keyword is a bare word in upper case, or "" for any other token.
func (t token) keyword() string {
	if t.kind != tokWord {
		return ""
	}
	return strings.ToUpper(t.text)
}

// isName reports a token that can name a table or an alias.
func (t token) isName(d dialect) bool {
	return t.kind == tokIdent || (t.kind == tokWord && !d.isKeyword(t.keyword()))
}

type lexEnd int

const (
	endPlain lexEnd = iota
	endString
	endComment
	endIdent
)

var dollarTagRe = regexp.MustCompile(`^\$\w*\$`)

func isWordRune(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

func (d dialect) identQuote() byte {
	if d == dMySQL {
		return '`'
	}
	return '"'
}

// lex splits SQL into tokens, leaving out comments. It reports what the text ends
// inside of and, for a quoted identifier, the offset of its opening quote.
func (d dialect) lex(s string) (toks []token, end lexEnd, openAt int) {
	// closing finds the end of a quoted run that starts at i. A doubled quote does
	// not end it, nor does a character after a backslash when escapes apply.
	closing := func(i int, q byte, escapes bool) int {
		for i++; i < len(s); i++ {
			switch {
			case escapes && s[i] == '\\':
				i++
			case s[i] != q:
			case i+1 < len(s) && s[i+1] == q:
				i++
			default:
				return i
			}
		}
		return -1
	}
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
		case d.startsLineComment(s[i:]):
			nl := strings.IndexAny(s[i:], "\r\n")
			if nl < 0 {
				return toks, endComment, 0
			}
			i += nl + 1
		case strings.HasPrefix(s[i:], "/*"):
			if i = closeBlockComment(s, i, d); i < 0 {
				return toks, endComment, 0
			}
		case c == '\'' || (c == '"' && d == dMySQL):
			// A Postgres E'' string takes backslash escapes, as every MySQL string does.
			escapes := d == dMySQL || (i > 0 && (s[i-1] == 'E' || s[i-1] == 'e') &&
				len(toks) > 0 && toks[len(toks)-1].keyword() == "E")
			e := closing(i, c, escapes)
			if e < 0 {
				return toks, endString, 0
			}
			toks = append(toks, token{kind: tokLiteral, pos: i})
			i = e + 1
		case c == d.identQuote():
			e := closing(i, c, false)
			if e < 0 {
				return toks, endIdent, i
			}
			name := strings.ReplaceAll(s[i+1:e], string(c)+string(c), string(c))
			toks = append(toks, token{kind: tokIdent, text: name, pos: i})
			i = e + 1
		case c == '$' && d == dPostgres && dollarTagRe.MatchString(s[i:]):
			tag := dollarTagRe.FindString(s[i:])
			e := strings.Index(s[i+len(tag):], tag)
			if e < 0 {
				return toks, endString, 0
			}
			toks = append(toks, token{kind: tokLiteral, pos: i})
			i += len(tag) + e + len(tag)
		default:
			r, size := utf8.DecodeRuneInString(s[i:])
			if !isWordRune(r) {
				toks = append(toks, token{kind: tokPunct, text: s[i : i+size], pos: i})
				i += size
				continue
			}
			j := i
			for j < len(s) {
				r, size := utf8.DecodeRuneInString(s[j:])
				if !isWordRune(r) {
					break
				}
				j += size
			}
			kind := tokWord
			if unicode.IsDigit(r) {
				kind = tokLiteral
			}
			toks = append(toks, token{kind: kind, text: s[i:j], pos: i})
			i = j
		}
	}
	return toks, endPlain, 0
}

// closeBlockComment returns the offset after the comment at i, or -1 if it stays
// open. Postgres comments nest.
func closeBlockComment(s string, i int, d dialect) int {
	depth := 0
	for i < len(s) {
		switch {
		case strings.HasPrefix(s[i:], "/*") && (depth == 0 || d == dPostgres):
			depth++
			i += 2
		case strings.HasPrefix(s[i:], "*/"):
			if depth--; depth == 0 {
				return i + 2
			}
			i += 2
		default:
			i++
		}
	}
	return -1
}

// statement is one statement of a script.
type statement struct {
	text  string // what the server gets, with any comments
	label string // one line for the UI, without the leading comments
}

// splitStatements cuts a script at each semicolon that ends a statement, leaving out
// statements that hold nothing to run. A semicolon does not end one inside a string,
// a comment, parentheses, or the body of a routine. When the text is unclear, as with
// an unterminated string, the rest stays together, so that the server rejects it.
func (d dialect) splitStatements(s string) []statement {
	toks, end, _ := d.lex(s)
	var out []statement
	add := func(from, to int, own []token, unterminated bool) {
		text := strings.TrimSpace(s[from:to])
		labelFrom := text
		if len(own) > 0 {
			labelFrom = s[own[0].pos:to]
		} else if !unterminated && !d.hasExecutableComment(text) {
			return
		}
		out = append(out, statement{text: text, label: cellText(strings.Join(strings.Fields(labelFrom), " "))})
	}
	start, first, parens, blocks := 0, 0, 0, 0
	routine := false
	for i, t := range toks {
		switch {
		case t.isPunct("("):
			parens++
		case t.isPunct(")"):
			parens = max(parens-1, 0)
		case parens > 0:
		case t.isPunct(";") && blocks == 0:
			add(start, t.pos, toks[first:i], false)
			start, first, routine = t.pos+1, i+1, false
		case toks[first].keyword() == "CREATE":
			routine = routine || slices.Contains([]string{"FUNCTION", "PROCEDURE", "TRIGGER", "EVENT"}, t.keyword())
			if routine {
				blocks = max(blocks+bodyDepthChange(toks, i), 0)
			}
		}
	}
	add(start, len(s), toks[first:], end == endString || end == endIdent)
	return out
}

// bodyDepthChange says how the token at i changes the nesting of a routine's body.
// CASE ends with END or END CASE. IF and the loops need no count: they sit in a BEGIN.
func bodyDepthChange(toks []token, i int) int {
	switch toks[i].keyword() {
	case "BEGIN":
		return 1
	case "CASE":
		if i == 0 || toks[i-1].keyword() != "END" {
			return 1
		}
	case "END":
		if i+1 == len(toks) || !slices.Contains([]string{"IF", "LOOP", "WHILE", "REPEAT"}, toks[i+1].keyword()) {
			return -1
		}
	}
	return 0
}

// tableRef is a table that a statement reads or writes.
type tableRef struct {
	schema, name, alias string
	aliasSQL            string // the alias as it must be written to mean the same
}

// listEnd says where a list of tables stops when the text runs out inside it.
type listEnd int

const (
	listClosed    listEnd = iota // not inside a list
	listNeedName                 // a table name goes here
	listNeedAlias                // AS was just written
	listAfterName                // a table was named, so a clause may follow
)

type scopeInfo struct {
	parent int
	opener token // the token before the "(", if any
	hasOp  bool
}

// scan is one statement split by parentheses, with the cursor's place in it.
type scan struct {
	d         dialect
	toks      []token
	cur       int // the index of the first token after the cursor
	scopes    []scopeInfo
	chain     []int // the scopes around the cursor, outermost first
	first     string
	colList   map[int]tableRef // scopes that list the columns of a table
	lastIntro string           // the word that opened the list the text ran out in
	lastNamed bool             // that list ran out after a table the statement reads
}

// newScan cuts the statement around the cursor out of toks and finds its scopes.
func newScan(toks []token, cur int, d dialect) *scan {
	start, end := 0, len(toks)
	for i, t := range toks {
		if !t.isPunct(";") {
			continue
		}
		if i < cur {
			start = i + 1
		} else {
			end = i
			break
		}
	}
	s := &scan{d: d, toks: slices.Clone(toks[start:end]), cur: cur - start, colList: map[int]tableRef{}}
	s.scopes = []scopeInfo{{parent: -1}}
	stack := []int{0}
	for i := range s.toks {
		if i == s.cur {
			s.chain = slices.Clone(stack)
		}
		t := &s.toks[i]
		switch {
		case t.isPunct("("):
			t.scope = stack[len(stack)-1]
			info := scopeInfo{parent: t.scope}
			if i > 0 {
				info.opener, info.hasOp = s.toks[i-1], true
			}
			t.child = len(s.scopes)
			s.scopes = append(s.scopes, info)
			stack = append(stack, t.child)
		case t.isPunct(")"):
			if len(stack) > 1 {
				stack = stack[:len(stack)-1]
			}
			t.scope = stack[len(stack)-1]
		default:
			t.scope = stack[len(stack)-1]
		}
	}
	if s.chain == nil {
		s.chain = slices.Clone(stack)
	}
	if len(s.toks) > 0 {
		s.first = s.toks[0].keyword()
	}
	return s
}

// inScope returns a scope's tokens, up to the cursor if before is set.
func (s *scan) inScope(scope int, before bool) []token {
	var out []token
	for i, t := range s.toks {
		if before && i >= s.cur {
			break
		}
		if t.scope == scope {
			out = append(out, t)
		}
	}
	return out
}

// isFunctionScope reports the parentheses of a call, where FROM takes a value, as
// in EXTRACT(year FROM d).
func (s *scan) isFunctionScope(scope int) bool {
	info := s.scopes[scope]
	return info.hasOp && info.opener.kind == tokWord && !s.d.isKeyword(info.opener.keyword())
}

func (s *scan) hasWord(words ...string) bool {
	for _, t := range s.toks {
		if slices.Contains(words, t.keyword()) {
			return true
		}
	}
	return false
}

// opensTableList reports whether the word at i in a scope comes before table names.
func (s *scan) opensTableList(toks []token, i, scope int) bool {
	word := func(j int) string {
		if j < 0 {
			return ""
		}
		return toks[j].keyword()
	}
	switch toks[i].keyword() {
	case "FROM":
		if s.isFunctionScope(scope) {
			return false
		}
		// IS [NOT] DISTINCT FROM compares values.
		return !(word(i-1) == "DISTINCT" && (word(i-2) == "IS" || word(i-2) == "NOT"))
	case "JOIN", "STRAIGHT_JOIN", "INTO", "REFERENCES":
		return true
	case "UPDATE":
		// Not FOR UPDATE, ON DUPLICATE KEY UPDATE, DO UPDATE or ON UPDATE CASCADE.
		return !slices.Contains([]string{"FOR", "KEY", "DO", "ON", "BEFORE", "AFTER", "OF", "OR"}, word(i-1))
	case "TABLE":
		return s.first != "CREATE"
	case "TRUNCATE":
		return i == 0
	case "ON":
		return s.first == "CREATE" && s.hasWord("INDEX", "TRIGGER")
	case "DESC", "DESCRIBE":
		return i == 0 && s.d == dMySQL
	}
	return false
}

// walk reads the table lists in a scope's tokens: the tables named, and how the
// last list ends if the tokens run out inside it.
func (s *scan) walk(toks []token, scope int) (refs []tableRef, end listEnd) {
	for i := 0; i < len(toks); {
		if !s.opensTableList(toks, i, scope) {
			i++
			continue
		}
		intro := toks[i].keyword()
		var found []tableRef
		i, found, end = s.walkList(toks, i+1, intro)
		refs = append(refs, found...)
		if end != listClosed {
			s.lastIntro = intro
			return refs, end
		}
	}
	return refs, listClosed
}

// walkList reads the table list starting at i.
func (s *scan) walkList(toks []token, i int, intro string) (next int, refs []tableRef, end listEnd) {
	// Some statements name a table that the rest of the statement does not read.
	counted := intro != "REFERENCES" && intro != "TRUNCATE" && s.first != "DROP"
	for {
		for i < len(toks) && slices.Contains([]string{"IF", "NOT", "EXISTS", "ONLY", "LATERAL", "TABLE"}, toks[i].keyword()) {
			i++
		}
		if i == len(toks) {
			return i, refs, listNeedName
		}
		var ref tableRef
		named := false
		switch {
		case toks[i].isPunct("("): // A subquery, whose columns are not worked out.
			i++
			if i < len(toks) && toks[i].isPunct(")") {
				i++
			}
		case toks[i].isName(s.d):
			parts := []string{toks[i].text}
			i++
			for i+1 < len(toks) && toks[i].isPunct(".") && toks[i+1].isName(s.d) {
				parts = append(parts, toks[i+1].text)
				i += 2
			}
			ref.name = parts[len(parts)-1]
			if len(parts) > 1 {
				ref.schema = parts[len(parts)-2]
			}
			named = true
		default:
			return i, refs, listClosed
		}
		if i < len(toks) && toks[i].keyword() == "AS" {
			i++
			if i == len(toks) {
				if named && counted {
					refs = append(refs, ref)
				}
				s.lastNamed = named && counted
				return i, refs, listNeedAlias
			}
		}
		if i < len(toks) && toks[i].isName(s.d) {
			ref.alias, ref.aliasSQL = toks[i].text, toks[i].text
			if toks[i].kind == tokIdent {
				ref.aliasSQL = s.d.quote(toks[i].text)
			}
			i++
		}
		if named && counted {
			refs = append(refs, ref)
		}
		if named && i < len(toks) && toks[i].isPunct("(") && (intro == "INTO" || intro == "ON" || intro == "REFERENCES") {
			s.colList[toks[i].child] = ref
			i++
			if i < len(toks) && toks[i].isPunct(")") {
				i++
			}
		}
		if i == len(toks) {
			s.lastNamed = named && counted
			return i, refs, listAfterName
		}
		if !toks[i].isPunct(",") || intro == "JOIN" || intro == "INTO" || intro == "ON" {
			return i, refs, listClosed
		}
		i++
	}
}

// fullJoinFits reports whether a whole join, with its condition, can go at the cursor.
// It cannot when the join's remaining parts already follow, or when the join takes no
// condition.
func (s *scan) fullJoinFits(before []token) bool {
	if s.cur < len(s.toks) {
		next := s.toks[s.cur]
		if next.isName(s.d) || slices.Contains([]string{"ON", "USING", "AS"}, next.keyword()) {
			return false
		}
	}
	i := len(before) - 1
	for i >= 0 && slices.Contains([]string{"JOIN", "STRAIGHT_JOIN", "LEFT", "RIGHT", "FULL", "INNER", "OUTER"}, before[i].keyword()) {
		i--
	}
	return i < 0 || (before[i].keyword() != "NATURAL" && before[i].keyword() != "CROSS")
}

// joinedTable returns the table of a join that still lacks its condition, when the
// text ran out right after that table and the join takes a condition. refs are the
// tables that walk found in before.
func (s *scan) joinedTable(before []token, refs []tableRef) *tableRef {
	if !s.lastNamed || (s.lastIntro != "JOIN" && s.lastIntro != "STRAIGHT_JOIN") {
		return nil
	}
	i := len(before) - 1
	for i >= 0 && before[i].keyword() != s.lastIntro {
		i--
	}
	if !s.fullJoinFits(before[:i+1]) {
		return nil
	}
	return &refs[len(refs)-1]
}

// clauseAt returns the last clause keyword in a scope before the cursor. Parentheses
// without one, such as a call's, take the clause around them.
func (s *scan) clauseAt(chainIdx int) string {
	for ; chainIdx >= 0; chainIdx-- {
		scope := s.chain[chainIdx]
		if s.isFunctionScope(scope) {
			continue
		}
		toks := s.inScope(scope, true)
		for i := len(toks) - 1; i >= 0; i-- {
			switch w := toks[i].keyword(); w {
			case "SELECT", "WHERE", "ON", "HAVING", "SET", "VALUES", "RETURNING", "LIMIT", "OFFSET":
				return w
			case "FROM":
				if s.opensTableList(toks, i, scope) {
					return w
				}
			case "UPDATE": // ON DUPLICATE KEY UPDATE assigns columns.
				if i > 0 && toks[i-1].keyword() == "KEY" {
					return "SET"
				}
			case "BY":
				if i > 0 {
					return toks[i-1].keyword() + " BY"
				}
			}
		}
	}
	return ""
}

// followsValue reports a cursor after a complete value, where an operator or the
// next clause goes rather than another value.
func followsValue(toks []token, d dialect) bool {
	if len(toks) == 0 {
		return false
	}
	last := toks[len(toks)-1]
	switch last.kind {
	case tokLiteral, tokIdent:
		return true
	case tokWord:
		switch w := last.keyword(); w {
		case "NULL", "TRUE", "FALSE", "END":
			return true
		default:
			return !d.isKeyword(w) && !slices.Contains([]string{"THEN", "ELSE", "CASE", "DISTINCT", "BETWEEN", "LIKE", "ILIKE"}, w)
		}
	}
	switch last.text {
	case ")":
		return true
	case "*": // SELECT * or u.*, not a product.
		if len(toks) == 1 {
			return true
		}
		prev := toks[len(toks)-2]
		return prev.isPunct(",") || prev.isPunct(".") || prev.keyword() == "SELECT" || prev.keyword() == "DISTINCT"
	}
	return false
}
