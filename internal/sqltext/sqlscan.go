package sqltext

import (
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// GoesBy is the lower-case name that the rest of the query knows a table by.
func (r TableRef) GoesBy() string {
	if r.Alias != "" {
		return strings.ToLower(r.Alias)
	}
	return strings.ToLower(r.Name)
}

type TokenKind int

const (
	TokWord    TokenKind = iota // a bare word: a keyword or a name
	TokIdent                    // a quoted identifier
	TokLiteral                  // a string or a number
	TokPunct
)

type Token struct {
	Kind  TokenKind
	Text  string // the word or punctuation as written, or a quoted identifier's name
	scope int    // the parentheses this token sits in; see scan
	child int    // for "(", the scope it opens
	pos   int    // the offset where the token starts
}

func (t Token) IsPunct(p string) bool { return t.Kind == TokPunct && t.Text == p }

// Keyword is a bare word in upper case, or "" for any other token.
func (t Token) Keyword() string {
	if t.Kind != TokWord {
		return ""
	}
	return strings.ToUpper(t.Text)
}

// IsName reports a token that can name a table or an alias.
func (t Token) IsName(d Dialect) bool {
	return t.Kind == TokIdent || (t.Kind == TokWord && !d.IsKeyword(t.Keyword()))
}

type LexEnd int

const (
	EndPlain LexEnd = iota
	EndString
	EndComment
	EndIdent
)

var dollarTagRe = regexp.MustCompile(`^\$\w*\$`)

func IsWordRune(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

func (d Dialect) IdentQuote() byte {
	if d == MySQL {
		return '`'
	}
	return '"'
}

// Lex splits SQL into tokens, leaving out comments. It reports what the text ends
// inside of and, for a quoted identifier, the offset of its opening quote.
func (d Dialect) Lex(s string) (toks []Token, end LexEnd, openAt int) {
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
				return toks, EndComment, 0
			}
			i += nl + 1
		case strings.HasPrefix(s[i:], "/*"):
			if i = closeBlockComment(s, i, d); i < 0 {
				return toks, EndComment, 0
			}
		case c == '\'' || (c == '"' && d == MySQL):
			// A Postgres E'' string takes backslash escapes, as every MySQL string does.
			escapes := d == MySQL || (i > 0 && (s[i-1] == 'E' || s[i-1] == 'e') &&
				len(toks) > 0 && toks[len(toks)-1].Keyword() == "E")
			e := closing(i, c, escapes)
			if e < 0 {
				return toks, EndString, 0
			}
			toks = append(toks, Token{Kind: TokLiteral, pos: i})
			i = e + 1
		case c == d.IdentQuote():
			e := closing(i, c, false)
			if e < 0 {
				return toks, EndIdent, i
			}
			name := strings.ReplaceAll(s[i+1:e], string(c)+string(c), string(c))
			toks = append(toks, Token{Kind: TokIdent, Text: name, pos: i})
			i = e + 1
		case c == '$' && d == Postgres && dollarTagRe.MatchString(s[i:]):
			tag := dollarTagRe.FindString(s[i:])
			e := strings.Index(s[i+len(tag):], tag)
			if e < 0 {
				return toks, EndString, 0
			}
			toks = append(toks, Token{Kind: TokLiteral, pos: i})
			i += len(tag) + e + len(tag)
		default:
			r, size := utf8.DecodeRuneInString(s[i:])
			if !IsWordRune(r) {
				toks = append(toks, Token{Kind: TokPunct, Text: s[i : i+size], pos: i})
				i += size
				continue
			}
			j := i
			for j < len(s) {
				r, size := utf8.DecodeRuneInString(s[j:])
				if !IsWordRune(r) {
					break
				}
				j += size
			}
			kind := TokWord
			if unicode.IsDigit(r) {
				kind = TokLiteral
			}
			toks = append(toks, Token{Kind: kind, Text: s[i:j], pos: i})
			i = j
		}
	}
	return toks, EndPlain, 0
}

// closeBlockComment returns the offset after the comment at i, or -1 if it stays
// open. Postgres comments nest.
func closeBlockComment(s string, i int, d Dialect) int {
	depth := 0
	for i < len(s) {
		switch {
		case strings.HasPrefix(s[i:], "/*") && (depth == 0 || d == Postgres):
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

// Statement is one statement of a script.
type Statement struct {
	Text  string // what the server gets, with any comments
	Label string // one line for the UI, without the leading comments
}

// SplitStatements cuts a script at each semicolon that ends a statement, leaving out
// statements that hold nothing to run. A semicolon does not end one inside a string,
// a comment, parentheses, or the body of a routine. When the text is unclear, as with
// an unterminated string, the rest stays together, so that the server rejects it.
func (d Dialect) SplitStatements(s string) []Statement {
	toks, end, _ := d.Lex(s)
	var out []Statement
	add := func(from, to int, own []Token, unterminated bool) {
		text := strings.TrimSpace(s[from:to])
		labelFrom := text
		if len(own) > 0 {
			labelFrom = s[own[0].pos:to]
		} else if !unterminated && !d.hasExecutableComment(text) {
			return
		}
		out = append(out, Statement{Text: text, Label: labelText(strings.Join(strings.Fields(labelFrom), " "))})
	}
	start, first, parens, blocks := 0, 0, 0, 0
	routine := false
	for i, t := range toks {
		switch {
		case t.IsPunct("("):
			parens++
		case t.IsPunct(")"):
			parens = max(parens-1, 0)
		case parens > 0:
		case t.IsPunct(";") && blocks == 0:
			add(start, t.pos, toks[first:i], false)
			start, first, routine = t.pos+1, i+1, false
		case toks[first].Keyword() == "CREATE":
			routine = routine || slices.Contains([]string{"FUNCTION", "PROCEDURE", "TRIGGER", "EVENT"}, t.Keyword())
			if routine {
				blocks = max(blocks+bodyDepthChange(toks, i), 0)
			}
		}
	}
	add(start, len(s), toks[first:], end == EndString || end == EndIdent)
	return out
}

// bodyDepthChange says how the token at i changes the nesting of a routine's body.
// CASE ends with END or END CASE. IF and the loops need no count: they sit in a BEGIN.
func bodyDepthChange(toks []Token, i int) int {
	switch toks[i].Keyword() {
	case "BEGIN":
		return 1
	case "CASE":
		if i == 0 || toks[i-1].Keyword() != "END" {
			return 1
		}
	case "END":
		if i+1 == len(toks) || !slices.Contains([]string{"IF", "LOOP", "WHILE", "REPEAT"}, toks[i+1].Keyword()) {
			return -1
		}
	}
	return 0
}

// TableRef is a table that a statement reads or writes.
type TableRef struct {
	Schema, Name, Alias string
	AliasSQL            string // the alias as it must be written to mean the same
}

// ListEnd says where a list of tables stops when the text runs out inside it.
type ListEnd int

const (
	ListClosed    ListEnd = iota // not inside a list
	ListNeedName                 // a table name goes here
	ListNeedAlias                // AS was just written
	ListAfterName                // a table was named, so a clause may follow
)

type ScopeInfo struct {
	parent int
	Opener Token // the token before the "(", if any
	hasOp  bool
}

// Scan is one statement split by parentheses, with the cursor's place in it.
type Scan struct {
	Dialect   Dialect
	Toks      []Token
	cur       int // the index of the first token after the cursor
	Scopes    []ScopeInfo
	Chain     []int // the scopes around the cursor, outermost first
	First     string
	ColList   map[int]TableRef // scopes that list the columns of a table
	LastIntro string           // the word that opened the list the text ran out in
	lastNamed bool             // that list ran out after a table the statement reads
}

// NewScan cuts the statement around the cursor out of toks and finds its scopes.
func NewScan(toks []Token, cur int, d Dialect) *Scan {
	start, end := 0, len(toks)
	for i, t := range toks {
		if !t.IsPunct(";") {
			continue
		}
		if i < cur {
			start = i + 1
		} else {
			end = i
			break
		}
	}
	s := &Scan{Dialect: d, Toks: slices.Clone(toks[start:end]), cur: cur - start, ColList: map[int]TableRef{}}
	s.Scopes = []ScopeInfo{{parent: -1}}
	stack := []int{0}
	for i := range s.Toks {
		if i == s.cur {
			s.Chain = slices.Clone(stack)
		}
		t := &s.Toks[i]
		switch {
		case t.IsPunct("("):
			t.scope = stack[len(stack)-1]
			info := ScopeInfo{parent: t.scope}
			if i > 0 {
				info.Opener, info.hasOp = s.Toks[i-1], true
			}
			t.child = len(s.Scopes)
			s.Scopes = append(s.Scopes, info)
			stack = append(stack, t.child)
		case t.IsPunct(")"):
			if len(stack) > 1 {
				stack = stack[:len(stack)-1]
			}
			t.scope = stack[len(stack)-1]
		default:
			t.scope = stack[len(stack)-1]
		}
	}
	if s.Chain == nil {
		s.Chain = slices.Clone(stack)
	}
	if len(s.Toks) > 0 {
		s.First = s.Toks[0].Keyword()
	}
	return s
}

// InScope returns a scope's tokens, up to the cursor if before is set.
func (s *Scan) InScope(scope int, before bool) []Token {
	var out []Token
	for i, t := range s.Toks {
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
func (s *Scan) isFunctionScope(scope int) bool {
	info := s.Scopes[scope]
	return info.hasOp && info.Opener.Kind == TokWord && !s.Dialect.IsKeyword(info.Opener.Keyword())
}

func (s *Scan) hasWord(words ...string) bool {
	for _, t := range s.Toks {
		if slices.Contains(words, t.Keyword()) {
			return true
		}
	}
	return false
}

// opensTableList reports whether the word at i in a scope comes before table names.
func (s *Scan) opensTableList(toks []Token, i, scope int) bool {
	word := func(j int) string {
		if j < 0 {
			return ""
		}
		return toks[j].Keyword()
	}
	switch toks[i].Keyword() {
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
		return s.First != "CREATE"
	case "TRUNCATE":
		return i == 0
	case "ON":
		return s.First == "CREATE" && s.hasWord("INDEX", "TRIGGER")
	case "DESC", "DESCRIBE":
		return i == 0 && s.Dialect == MySQL
	}
	return false
}

// Walk reads the table lists in a scope's tokens: the tables named, and how the
// last list ends if the tokens run out inside it.
func (s *Scan) Walk(toks []Token, scope int) (refs []TableRef, end ListEnd) {
	for i := 0; i < len(toks); {
		if !s.opensTableList(toks, i, scope) {
			i++
			continue
		}
		intro := toks[i].Keyword()
		var found []TableRef
		i, found, end = s.walkList(toks, i+1, intro)
		refs = append(refs, found...)
		if end != ListClosed {
			s.LastIntro = intro
			return refs, end
		}
	}
	return refs, ListClosed
}

// walkList reads the table list starting at i.
func (s *Scan) walkList(toks []Token, i int, intro string) (next int, refs []TableRef, end ListEnd) {
	// Some statements name a table that the rest of the statement does not read.
	counted := intro != "REFERENCES" && intro != "TRUNCATE" && s.First != "DROP"
	for {
		for i < len(toks) && slices.Contains([]string{"IF", "NOT", "EXISTS", "ONLY", "LATERAL", "TABLE"}, toks[i].Keyword()) {
			i++
		}
		if i == len(toks) {
			return i, refs, ListNeedName
		}
		var ref TableRef
		named := false
		switch {
		case toks[i].IsPunct("("): // A subquery, whose columns are not worked out.
			i++
			if i < len(toks) && toks[i].IsPunct(")") {
				i++
			}
		case toks[i].IsName(s.Dialect):
			parts := []string{toks[i].Text}
			i++
			for i+1 < len(toks) && toks[i].IsPunct(".") && toks[i+1].IsName(s.Dialect) {
				parts = append(parts, toks[i+1].Text)
				i += 2
			}
			ref.Name = parts[len(parts)-1]
			if len(parts) > 1 {
				ref.Schema = parts[len(parts)-2]
			}
			named = true
		default:
			return i, refs, ListClosed
		}
		if i < len(toks) && toks[i].Keyword() == "AS" {
			i++
			if i == len(toks) {
				if named && counted {
					refs = append(refs, ref)
				}
				s.lastNamed = named && counted
				return i, refs, ListNeedAlias
			}
		}
		if i < len(toks) && toks[i].IsName(s.Dialect) {
			ref.Alias, ref.AliasSQL = toks[i].Text, toks[i].Text
			if toks[i].Kind == TokIdent {
				ref.AliasSQL = s.Dialect.Quote(toks[i].Text)
			}
			i++
		}
		if named && counted {
			refs = append(refs, ref)
		}
		if named && i < len(toks) && toks[i].IsPunct("(") && (intro == "INTO" || intro == "ON" || intro == "REFERENCES") {
			s.ColList[toks[i].child] = ref
			i++
			if i < len(toks) && toks[i].IsPunct(")") {
				i++
			}
		}
		if i == len(toks) {
			s.lastNamed = named && counted
			return i, refs, ListAfterName
		}
		if !toks[i].IsPunct(",") || intro == "JOIN" || intro == "INTO" || intro == "ON" {
			return i, refs, ListClosed
		}
		i++
	}
}

// FullJoinFits reports whether a whole join, with its condition, can go at the cursor.
// It cannot when the join's remaining parts already follow, or when the join takes no
// condition.
func (s *Scan) FullJoinFits(before []Token) bool {
	if s.cur < len(s.Toks) {
		next := s.Toks[s.cur]
		if next.IsName(s.Dialect) || slices.Contains([]string{"ON", "USING", "AS"}, next.Keyword()) {
			return false
		}
	}
	i := len(before) - 1
	for i >= 0 && slices.Contains([]string{"JOIN", "STRAIGHT_JOIN", "LEFT", "RIGHT", "FULL", "INNER", "OUTER"}, before[i].Keyword()) {
		i--
	}
	return i < 0 || (before[i].Keyword() != "NATURAL" && before[i].Keyword() != "CROSS")
}

// JoinedTable returns the table of a join that still lacks its condition, when the
// text ran out right after that table and the join takes a condition. refs are the
// tables that walk found in before.
func (s *Scan) JoinedTable(before []Token, refs []TableRef) *TableRef {
	if !s.lastNamed || (s.LastIntro != "JOIN" && s.LastIntro != "STRAIGHT_JOIN") {
		return nil
	}
	i := len(before) - 1
	for i >= 0 && before[i].Keyword() != s.LastIntro {
		i--
	}
	if !s.FullJoinFits(before[:i+1]) {
		return nil
	}
	return &refs[len(refs)-1]
}

// ClauseAt returns the last clause keyword in a scope before the cursor. Parentheses
// without one, such as a call's, take the clause around them.
func (s *Scan) ClauseAt(chainIdx int) string {
	for ; chainIdx >= 0; chainIdx-- {
		scope := s.Chain[chainIdx]
		if s.isFunctionScope(scope) {
			continue
		}
		toks := s.InScope(scope, true)
		for i := len(toks) - 1; i >= 0; i-- {
			switch w := toks[i].Keyword(); w {
			case "SELECT", "WHERE", "ON", "HAVING", "SET", "VALUES", "RETURNING", "LIMIT", "OFFSET":
				return w
			case "FROM":
				if s.opensTableList(toks, i, scope) {
					return w
				}
			case "UPDATE": // ON DUPLICATE KEY UPDATE assigns columns.
				if i > 0 && toks[i-1].Keyword() == "KEY" {
					return "SET"
				}
			case "BY":
				if i > 0 {
					return toks[i-1].Keyword() + " BY"
				}
			}
		}
	}
	return ""
}

// FollowsValue reports a cursor after a complete value, where an operator or the
// next clause goes rather than another value.
func FollowsValue(toks []Token, d Dialect) bool {
	if len(toks) == 0 {
		return false
	}
	last := toks[len(toks)-1]
	switch last.Kind {
	case TokLiteral, TokIdent:
		return true
	case TokWord:
		switch w := last.Keyword(); w {
		case "NULL", "TRUE", "FALSE", "END":
			return true
		default:
			return !d.IsKeyword(w) && !slices.Contains([]string{"THEN", "ELSE", "CASE", "DISTINCT", "BETWEEN", "LIKE", "ILIKE"}, w)
		}
	}
	switch last.Text {
	case ")":
		return true
	case "*": // SELECT * or u.*, not a product.
		if len(toks) == 1 {
			return true
		}
		prev := toks[len(toks)-2]
		return prev.IsPunct(",") || prev.IsPunct(".") || prev.Keyword() == "SELECT" || prev.Keyword() == "DISTINCT"
	}
	return false
}

// labelText cuts a statement's label to a length a list can show, and blanks the
// control characters that would reach the terminal.
func labelText(s string) string {
	const longest = 256
	if len(s) > longest {
		s = strings.ToValidUTF8(s[:longest], "")
	}
	return Printable(s)
}

// Printable makes text from a database safe to print on one line. Control
// characters would break the layout, and escape sequences would reach the terminal.
func Printable(s string) string {
	if strings.IndexFunc(s, unicode.IsControl) < 0 {
		return s
	}
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
}
