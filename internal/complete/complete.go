// Package complete works out what fits at the cursor in a SQL statement: keywords,
// tables, columns and joins, ranked. It also keeps the joins accepted before.
package complete

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"cubby/internal/db"
	"cubby/internal/sqltext"
)

const (
	KindTable    = "table"
	KindColumn   = "column"
	KindKeyword  = "keyword"
	KindType     = "type"
	KindFunction = "function"
	KindJoin     = "join"
)

// Suggestion is one thing that can replace the word at the cursor.
type Suggestion struct {
	Text, Kind string
	Link       *JoinLink // for a join, what is remembered of it once accepted
}

// Set is what can replace the word at the cursor.
type Set struct {
	Prefix     string // the text before the cursor that accepting replaces
	Tail       string // the text after the cursor that accepting replaces
	Items      []Suggestion
	SpaceAfter bool        // nothing follows on the line, so a keyword can bring its space
	Need       []*db.Table // tables in the statement whose columns are not read yet
	NeedKeys   []*db.Table // tables in the statement whose foreign keys are not read yet
}

var plainIdentRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// IdentText is the text to insert for a name, quoted when SQL needs it.
func IdentText(d sqltext.Dialect, name string) string {
	if !plainIdentRe.MatchString(name) || (d == sqltext.Postgres && name != strings.ToLower(name)) || d.Reserved()[strings.ToUpper(name)] {
		return d.Quote(name)
	}
	return name
}

// nameText is the text to insert for one part of a name. Once a quote is open, the
// name stays quoted.
func nameText(d sqltext.Dialect, name string, quoted bool) string {
	if quoted {
		return d.Quote(name)
	}
	return IdentText(d, name)
}

// CompletionText is the text to insert for a table.
func CompletionText(t *db.Table, quoted bool) string {
	if t.Qualified {
		return nameText(t.Dialect, t.Schema, quoted) + "." + nameText(t.Dialect, t.Base, quoted)
	}
	return nameText(t.Dialect, t.Base, quoted)
}

// How well a typed word matches a name, best first.
const (
	matchNone = iota
	matchExact
	matchPrefix
	matchPart
	matchInside
)

// matchName compares a lower-case word with a name. An empty word matches every
// name. Inside a name, a word matches at the start of a snake_case part, or anywhere
// once it has two letters.
func matchName(word, name string) int {
	if word == "" {
		return matchPrefix
	}
	name = strings.ToLower(name)
	switch {
	case name == word:
		return matchExact
	case strings.HasPrefix(name, word):
		return matchPrefix
	}
	at := strings.Index(name, word)
	if at < 0 {
		return matchNone
	}
	for i := at; ; {
		if r, _ := utf8.DecodeLastRuneInString(name[:i]); !sqltext.IsWordRune(r) || r == '_' {
			return matchPart
		}
		next := strings.Index(name[i+1:], word)
		if next < 0 {
			break
		}
		i += 1 + next
	}
	if len(word) >= 2 {
		return matchInside
	}
	return matchNone
}

// bestMatch returns the better of two match results.
func bestMatch(a, b int) int {
	if a == matchNone || (b != matchNone && b < a) {
		return b
	}
	return a
}

// candidate is a name with how it matched the typed word.
type candidate struct {
	Suggestion
	rank int
}

func byRank(a, b candidate) int { return a.rank - b.rank }

// spot describes what fits at the cursor.
type spot struct {
	words      []string // keywords that fit here
	wordsAlone bool     // words show before anything is typed
	tables     bool     // a table name goes here, so no other keyword fits
	noWords    bool     // no keyword fits, even when typed
	columns    bool     // the columns of refs fit here
	refs       []sqltext.TableRef
	joinSlot   bool               // the table of a join goes here
	fullJoin   bool               // a whole join, with its condition, fits here
	joinFrom   []sqltext.TableRef // the tables before the cursor, which a join can link to
	scopeRefs  []sqltext.TableRef // every table of the cursor's own query
	joined     *sqltext.TableRef  // the table of a join that still lacks its condition, last in joinFrom
	joinedAs   bool               // AS follows that table, so only its alias goes here
}

// spotAt works out what fits at the cursor from the tokens around it.
func spotAt(s *sqltext.Scan) spot {
	top := len(s.Chain) - 1
	scope := s.Chain[top]
	before := s.InScope(scope, true)

	var out spot
	for i := top; i >= 0; i-- {
		found, _ := s.Walk(s.InScope(s.Chain[i], false), s.Chain[i])
		out.refs = append(out.refs, found...)
		if i == top {
			out.scopeRefs = found
		}
	}
	if ref, ok := s.ColList[scope]; ok {
		out.refs, out.columns, out.noWords = []sqltext.TableRef{ref}, true, true
		return out
	}

	var prev string
	if len(before) > 0 {
		prev = before[len(before)-1].Keyword()
	}
	joinFrom, end := s.Walk(before, scope)
	out.joinFrom, out.fullJoin = joinFrom, s.FullJoinFits(before)
	if end == sqltext.ListAfterName || end == sqltext.ListNeedAlias {
		out.joined, out.joinedAs = s.JoinedTable(before, joinFrom), end == sqltext.ListNeedAlias
	}
	switch end {
	case sqltext.ListNeedName:
		switch prev {
		case "IF":
			out.words, out.wordsAlone, out.noWords = nextWords["IF"], true, false
		case "NOT":
			out.words, out.wordsAlone = []string{"EXISTS"}, true
		default:
			out.tables, out.words = true, slotWords
			out.joinSlot = prev == "JOIN" || prev == "STRAIGHT_JOIN"
		}
		return out
	case sqltext.ListNeedAlias:
		out.noWords = true
		return out
	case sqltext.ListAfterName:
		out.words, out.wordsAlone = wordsAfterTable(s), true
		return out
	}

	if s.First == "ALTER" && len(before) > 1 {
		if prev == "COLUMN" {
			out.columns = true
			return out
		}
		if next, ok := alterNextWords[prev]; ok {
			out.words, out.wordsAlone = next, true
			return out
		}
	}
	if next, ok := nextWords[prev]; ok {
		out.words, out.wordsAlone = next, true
		return out
	}

	if len(before) == 0 {
		if top == 0 {
			out.words = startWords
			return out
		}
		switch s.Scopes[scope].Opener.Keyword() {
		case "FROM", "JOIN", "EXISTS", "AS":
			out.words, out.wordsAlone = []string{"SELECT"}, true
			return out
		case "IN":
			out.words, out.columns = []string{"SELECT"}, true
			return out
		}
	}

	clause := s.ClauseAt(top)
	if clause == "" {
		if s.First == "CREATE" || s.First == "ALTER" {
			out.words = slices.Concat(wordsOf(s.Dialect).types, ddlBodyWords)
		}
		return out
	}
	if sqltext.FollowsValue(before, s.Dialect) {
		out.words = clauseNext[clause]
		out.wordsAlone = clause != "SET" || len(out.refs) > 0 // Else a session setting.
		if inCase(s, before) {
			out.words = slices.Concat(caseNext, out.words)
		}
		return out
	}
	functions := wordsOf(s.Dialect).functions
	switch clause {
	case "SELECT":
		out.columns = true
		out.words = slices.Concat([]string{"DISTINCT"}, functions, exprWords)
	case "WHERE", "ON", "HAVING", "SET":
		out.columns = true
		out.words = slices.Concat(exprWords, functions)
	case "GROUP BY", "ORDER BY", "PARTITION BY", "RETURNING":
		out.columns = true
		out.words = functions
	case "VALUES":
		out.words = slices.Concat(valueWords, functions)
	case "FROM":
		out.words = clauseNext["FROM"]
	}
	return out
}

func wordsAfterTable(s *sqltext.Scan) []string {
	switch s.LastIntro {
	case "JOIN", "STRAIGHT_JOIN":
		return afterJoinWords
	case "INTO":
		return afterIntoWords
	case "UPDATE":
		if s.Dialect == sqltext.MySQL { // Only MySQL joins right after the table being updated.
			return slices.Concat([]string{"SET", "AS"}, joinWords)
		}
		return []string{"SET", "AS"}
	case "TABLE", "TRUNCATE":
		if s.First == "ALTER" {
			return afterAlterWords
		}
		return afterDropWords
	case "FROM":
		// DELETE FROM names one table: its joins have to wait for USING.
		if len(s.Chain) == 1 && s.First == "DELETE" && len(s.Toks) > 1 && s.Toks[1].Keyword() == "FROM" {
			return afterDeleteWords
		}
		return afterFromWords
	}
	return nil
}

// inCase reports a CASE that has not ended yet.
func inCase(s *sqltext.Scan, toks []sqltext.Token) bool {
	open := 0
	for _, t := range toks {
		switch t.Keyword() {
		case "CASE":
			open++
		case "END":
			open--
		}
	}
	return open > 0
}

// findTable returns the table a name refers to. Without a schema, the session's
// default schema wins.
func findTable(tables []*db.Table, schema, name string) *db.Table {
	var other *db.Table
	for _, t := range tables {
		if !strings.EqualFold(t.Base, name) || (schema != "" && !strings.EqualFold(t.Schema, schema)) {
			continue
		}
		if !t.Qualified {
			return t
		}
		if other == nil {
			other = t
		}
	}
	return other
}

// qualifierTable resolves what comes before a dot: an alias or a table in the
// statement, or else a table anywhere.
func qualifierTable(parts []string, refs []sqltext.TableRef, tables []*db.Table) *db.Table {
	name := parts[len(parts)-1]
	if len(parts) > 1 {
		return findTable(tables, parts[len(parts)-2], name)
	}
	for _, r := range refs {
		if strings.EqualFold(r.Alias, name) {
			return findTable(tables, r.Schema, r.Name)
		}
	}
	for _, r := range refs {
		if strings.EqualFold(r.Name, name) {
			return findTable(tables, r.Schema, r.Name)
		}
	}
	return findTable(tables, "", name)
}

// joinCandidates offers the tables that a foreign key links to the tables before the
// cursor, each with the join's condition: first the tables they point to, then those
// that point to them. A table already in the query is left out, except that a table
// can join itself once.
func (sp spot) joinCandidates(tables []*db.Table, d sqltext.Dialect, history JoinHistory, lower string, quoted, lowerWords bool) []candidate {
	taken := map[string]bool{} // the names that a new table cannot go by
	uses := map[*db.Table]int{}
	for _, r := range sp.scopeRefs {
		taken[r.GoesBy()] = true
		if t := findTable(tables, r.Schema, r.Name); t != nil {
			uses[t]++
		}
	}
	var cs []candidate
	add := func(r sqltext.TableRef, from *db.Table, schema, base string, toColumns, fromColumns []string) {
		to := findTable(tables, schema, base)
		if to == nil { // Listed nowhere, as for a key to another MySQL database.
			to = &db.Table{Dialect: d, Schema: schema, Base: base, Qualified: true}
		}
		if uses[to] > 0 && (to != from || uses[to] > 1) {
			return
		}
		rank := bestMatch(matchName(lower, to.Base), matchName(lower, to.Name))
		if rank == matchNone {
			return
		}
		text, toName := CompletionText(to, quoted), IdentText(d, to.Base)
		if taken[strings.ToLower(to.Base)] {
			alias := to.Base + "2"
			for n := 3; taken[strings.ToLower(alias)]; n++ {
				alias = fmt.Sprintf("%s%d", to.Base, n)
			}
			toName = IdentText(d, alias)
			text += " " + toName
		}
		text += " " + onCondition(d, lowerWords, toName, r, from, toColumns, fromColumns)
		link := newJoinLink(from, to.Schema, to.Base, toColumns, fromColumns)
		cs = append(cs, candidate{Suggestion{text, KindJoin, &link}, rank})
	}
	eachLink(sp.joinFrom, tables, add)
	return history.sorted(cs)
}

// conditionCandidates offers the condition of a join whose table is written but not
// yet linked. The word being typed can be the table's alias, which comes first, or
// the start of ON. The alias stays as typed: quoting it could change its meaning.
func (sp spot) conditionCandidates(tables []*db.Table, d sqltext.Dialect, history JoinHistory, word string, quoted, lowerWords bool) []candidate {
	joined := *sp.joined
	to := findTable(tables, joined.Schema, joined.Name)
	if to == nil {
		return nil
	}
	taken := map[string]bool{} // the names of the query's other tables
	seen := false
	for _, r := range sp.scopeRefs {
		if !seen && r == joined {
			seen = true
			continue
		}
		taken[r.GoesBy()] = true
	}
	lower := strings.ToLower(word)
	typesAlias := word != "" && joined.Alias == "" && !taken[lower] && (quoted || !d.IsKeyword(strings.ToUpper(word)))
	alias := word
	if quoted {
		alias = d.Quote(word)
	}
	name := joined.AliasSQL
	if name == "" {
		name = IdentText(d, to.Base)
	}
	typesOn := !quoted && !sp.joinedAs && strings.HasPrefix("on", lower) && !taken[joined.GoesBy()]
	onLower := lowerWords
	if word != "" {
		onLower = word == lower
	}
	var aliased, plain []candidate
	eachLink(sp.joinFrom[:len(sp.joinFrom)-1], tables, func(r sqltext.TableRef, from *db.Table, schema, base string, toColumns, fromColumns []string) {
		if findTable(tables, schema, base) != to {
			return
		}
		link := newJoinLink(from, to.Schema, to.Base, toColumns, fromColumns)
		if typesAlias {
			text := alias + " " + onCondition(d, lowerWords, alias, r, from, toColumns, fromColumns)
			aliased = append(aliased, candidate{Suggestion{text, KindJoin, &link}, matchPrefix})
		}
		if typesOn {
			text := onCondition(d, onLower, name, r, from, toColumns, fromColumns)
			plain = append(plain, candidate{Suggestion{text, KindJoin, &link}, matchPrefix})
		}
	})
	return append(history.sorted(aliased), history.sorted(plain)...)
}

// eachLink calls visit for each foreign key of the tables in refs, with the other
// table's name and the columns on either side: first the keys those tables hold, then
// the keys that point to them.
func eachLink(refs []sqltext.TableRef, tables []*db.Table, visit func(r sqltext.TableRef, from *db.Table, schema, base string, toColumns, fromColumns []string)) {
	for _, pointing := range []bool{true, false} {
		for _, r := range refs {
			from := findTable(tables, r.Schema, r.Name)
			if from == nil {
				continue
			}
			for _, k := range from.ForeignKeys {
				switch {
				case pointing && strings.EqualFold(k.Schema, from.Schema) && strings.EqualFold(k.Table, from.Base):
					visit(r, from, k.RefSchema, k.RefTable, k.RefColumns, k.Columns)
				case !pointing && strings.EqualFold(k.RefSchema, from.Schema) && strings.EqualFold(k.RefTable, from.Base):
					visit(r, from, k.Schema, k.Table, k.Columns, k.RefColumns)
				}
			}
		}
	}
}

// onCondition writes ON and the condition that links a table going by toName to r.
func onCondition(d sqltext.Dialect, lowerWords bool, toName string, r sqltext.TableRef, from *db.Table, toColumns, fromColumns []string) string {
	on, and := "ON", "AND"
	if lowerWords {
		on, and = "on", "and"
	}
	fromName := r.AliasSQL
	if fromName == "" {
		fromName = IdentText(d, from.Base)
	}
	pairs := make([]string, len(toColumns))
	for i := range toColumns {
		pairs[i] = toName + "." + IdentText(d, toColumns[i]) + " = " + fromName + "." + IdentText(d, fromColumns[i])
	}
	return on + " " + strings.Join(pairs, " "+and+" ")
}

// Completions returns what could replace the word being typed. before and after
// are the query text on each side of the cursor.
func Completions(before, after string, tables []*db.Table, d sqltext.Dialect) Set {
	return CompletionsWith(before, after, tables, d, nil)
}

// CompletionsWith is Completions with the joins accepted before, which come first.
func CompletionsWith(before, after string, tables []*db.Table, d sqltext.Dialect, history JoinHistory) Set {
	var out Set
	toks, end, openAt := d.Lex(before)
	var word string // the typed part of the name, without its quote
	quoted := false
	switch end {
	case sqltext.EndString, sqltext.EndComment:
		return out
	case sqltext.EndIdent:
		out.Prefix = before[openAt:]
		if strings.Contains(out.Prefix, "\n") {
			return Set{}
		}
		quoted = true
		q := string(d.IdentQuote())
		word = strings.ReplaceAll(out.Prefix[1:], q+q, q)
		// A closing quote on this line belongs to the name being replaced.
		line, _, _ := strings.Cut(after, "\n")
		if i := strings.Index(line, q); i >= 0 {
			out.Tail = after[:i+1]
		}
	default:
		out.Prefix = before[len(strings.TrimRightFunc(before, sqltext.IsWordRune)):]
		word = out.Prefix
		out.Tail = after[:len(after)-len(strings.TrimLeftFunc(after, sqltext.IsWordRune))]
		if out.Prefix == "" {
			if out.Tail != "" {
				return Set{} // Before a word: nothing was typed to complete.
			}
		} else {
			if r, _ := utf8.DecodeRuneInString(out.Prefix); unicode.IsDigit(r) {
				return Set{}
			}
			toks = toks[:len(toks)-1]
		}
	}
	rest := after[len(out.Tail):]
	out.SpaceAfter = out.Tail == "" && (rest == "" || rest[0] == '\n')

	// Names ending in a dot qualify the word being typed.
	var qualifier []string
	for len(toks) >= 2 && toks[len(toks)-1].IsPunct(".") && toks[len(toks)-2].IsName(d) {
		qualifier = append([]string{toks[len(toks)-2].Text}, qualifier...)
		toks = toks[:len(toks)-2]
	}

	lastKeywordLower := false
	for i := len(toks) - 1; i >= 0; i-- {
		if toks[i].Kind == sqltext.TokWord && wordsOf(d).has[toks[i].Keyword()] {
			lastKeywordLower = toks[i].Text == strings.ToLower(toks[i].Text)
			break
		}
	}

	afterToks, _, _ := d.Lex(rest)
	sp := spotAt(sqltext.NewScan(slices.Concat(toks, afterToks), len(toks), d))

	// The columns of every table in the statement are read before they are asked for.
	var resolved []*db.Table
	for _, r := range sp.refs {
		if t := findTable(tables, r.Schema, r.Name); t != nil && !slices.Contains(resolved, t) {
			resolved = append(resolved, t)
		}
	}
	var named *db.Table // what a qualifier refers to
	if qualifier != nil {
		named = qualifierTable(qualifier, sp.refs, tables)
	}
	for _, t := range append(slices.Clone(resolved), named) {
		if t != nil && !t.Loaded && !t.ColumnsAsked && !slices.Contains(out.Need, t) {
			out.Need = append(out.Need, t)
		}
	}
	for _, t := range resolved {
		if !t.KeysAsked {
			out.NeedKeys = append(out.NeedKeys, t)
		}
	}

	lower := strings.ToLower(word)
	columnsOf := func(ts ...*db.Table) []candidate {
		var cs []candidate
		for _, t := range ts {
			for _, c := range t.KnownColumns() {
				if rank := matchName(lower, c); rank != matchNone {
					cs = append(cs, candidate{Suggestion{Text: nameText(d, c, quoted), Kind: KindColumn}, rank})
				}
			}
		}
		return cs
	}
	matchingTables := func() []candidate {
		var cs []candidate
		for _, t := range tables {
			if rank := bestMatch(matchName(lower, t.Base), matchName(lower, t.Name)); rank != matchNone {
				cs = append(cs, candidate{Suggestion{Text: CompletionText(t, quoted), Kind: KindTable}, rank})
			}
		}
		return cs
	}
	tablesInSchema := func(schema string) []candidate {
		var cs []candidate
		for _, t := range tables {
			if !strings.EqualFold(t.Schema, schema) {
				continue
			}
			if rank := matchName(lower, t.Base); rank != matchNone {
				cs = append(cs, candidate{Suggestion{Text: nameText(d, t.Base, quoted), Kind: KindTable}, rank})
			}
		}
		return cs
	}
	// Follow the case the user is typing in, or else that of their last keyword.
	wordCase := func(w string) string {
		if (word != "" && word == lower) || (word == "" && lastKeywordLower) {
			return strings.ToLower(w)
		}
		return w
	}

	var joins, primary, secondary []candidate
	var fitting, others []Suggestion
	if qualifier != nil {
		// After a dot: columns of what it names, or the tables of a schema.
		if named != nil && !sp.tables {
			primary = columnsOf(named)
		}
		if len(qualifier) == 1 {
			primary = append(primary, tablesInSchema(qualifier[0])...)
		}
	} else {
		switch {
		case sp.tables:
			primary = matchingTables()
		case sp.columns:
			primary = columnsOf(resolved...)
		}
		upper := strings.ToUpper(word)
		switch {
		case !sp.fullJoin:
		case sp.joinSlot:
			joins = sp.joinCandidates(tables, d, history, lower, quoted, lastKeywordLower)
		case !quoted && out.Tail == "" && (upper == "JOIN" || upper == "STRAIGHT_JOIN") &&
			wordsOf(d).has[upper] && slices.Contains(sp.words, upper):
			// The keyword is written but the cursor is still on it: it stays as typed.
			joins = sp.joinCandidates(tables, d, history, "", false, word == lower)
			for i := range joins {
				joins[i].Text = word + " " + joins[i].Text
			}
		case sp.joined != nil && (out.Tail == "" || (quoted && out.Tail == string(d.IdentQuote()))):
			joins = sp.conditionCandidates(tables, d, history, word, quoted, lastKeywordLower)
		}
		if !sp.tables && word != "" {
			secondary = matchingTables()
		}
		if !quoted && !sp.noWords && (word != "" || sp.wordsAlone) {
			for _, w := range sp.words {
				if kind := wordsOf(d).kindOf(w); kind != "" && wordFits(w, lower) {
					fitting = append(fitting, Suggestion{Text: wordCase(w), Kind: kind})
				}
			}
			if word != "" && !sp.tables {
				for _, it := range wordsOf(d).all {
					if strings.HasPrefix(strings.ToLower(it.Text), lower) {
						others = append(others, Suggestion{Text: wordCase(it.Text), Kind: it.Kind})
					}
				}
			}
		}
	}

	// Rank: joins and names that start with the word, words that fit, other words, tables
	// that start with it, then joins and names that only contain it. A table is rarely
	// meant outside a table's place, so there it must start with the word.
	slices.SortStableFunc(joins, byRank)
	slices.SortStableFunc(primary, byRank)
	slices.SortStableFunc(secondary, byRank)
	var items []Suggestion
	take := func(cs []candidate, starts bool) {
		for _, c := range cs {
			if (c.rank == matchExact || c.rank == matchPrefix) == starts {
				items = append(items, c.Suggestion)
			}
		}
	}
	take(joins, true)
	take(primary, true)
	items = append(items, fitting...)
	items = append(items, others...)
	take(secondary, true)
	take(joins, false)
	take(primary, false)

	// Drop what is already typed, and repeats. Comparing the text to insert keeps a
	// name that still needs its quotes: typing Users is not the same as "Users".
	typed := out.Prefix + out.Tail
	seen := map[string]bool{}
	for _, it := range items {
		key := strings.ToLower(it.Text)
		if seen[key] {
			continue
		}
		seen[key] = true
		if strings.EqualFold(it.Text, typed) {
			if out.Tail != "" {
				out.Items = nil // The cursor is inside a word that is already right.
				return out
			}
			continue
		}
		out.Items = append(out.Items, it)
	}
	return out
}
