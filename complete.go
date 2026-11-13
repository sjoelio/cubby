package main

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

const (
	kindTable    = "table"
	kindColumn   = "column"
	kindKeyword  = "keyword"
	kindType     = "type"
	kindFunction = "function"
	kindJoin     = "join"
)

// suggestion is one thing that can replace the word at the cursor.
type suggestion struct {
	text, kind string
	link       *joinLink // for a join, what is remembered of it once accepted
}

// completionSet is what can replace the word at the cursor.
type completionSet struct {
	prefix     string // the text before the cursor that accepting replaces
	tail       string // the text after the cursor that accepting replaces
	items      []suggestion
	spaceAfter bool       // nothing follows on the line, so a keyword can bring its space
	need       []*dbTable // tables in the statement whose columns are not read yet
	needKeys   []*dbTable // tables in the statement whose foreign keys are not read yet
}

// foreignKey links columns of one table to those of another, in matching order.
type foreignKey struct {
	schema, table       string
	columns             []string
	refSchema, refTable string
	refColumns          []string
}

// foreignKeysFrom groups the rows of foreignKeysSQL into keys.
func foreignKeysFrom(data [][]string) []foreignKey {
	var keys []foreignKey
	var last [3]string
	for _, r := range data {
		if id := [3]string{r[1], r[2], r[0]}; len(keys) == 0 || id != last {
			keys = append(keys, foreignKey{schema: r[1], table: r[2], refSchema: r[4], refTable: r[5]})
			last = id
		}
		k := &keys[len(keys)-1]
		k.columns = append(k.columns, r[3])
		k.refColumns = append(k.refColumns, r[6])
	}
	return keys
}

var plainIdentRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// identText is the text to insert for a name, quoted when SQL needs it.
func (d dialect) identText(name string) string {
	if !plainIdentRe.MatchString(name) || (d == dPostgres && name != strings.ToLower(name)) || d.reserved()[strings.ToUpper(name)] {
		return d.quote(name)
	}
	return name
}

// nameText is the text to insert for one part of a name. Once a quote is open, the
// name stays quoted.
func (d dialect) nameText(name string, quoted bool) string {
	if quoted {
		return d.quote(name)
	}
	return d.identText(name)
}

// completionText is the text to insert for a table.
func (t *dbTable) completionText(quoted bool) string {
	if t.qualified {
		return t.d.nameText(t.schema, quoted) + "." + t.d.nameText(t.base, quoted)
	}
	return t.d.nameText(t.base, quoted)
}

// knownColumns returns the columns of a table, opened or not.
func (t *dbTable) knownColumns() []string {
	if t.loaded {
		return t.columns
	}
	return t.listedColumns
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
		if r, _ := utf8.DecodeLastRuneInString(name[:i]); !isWordRune(r) || r == '_' {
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
	suggestion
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
	refs       []tableRef
	joinSlot   bool       // the table of a join goes here
	fullJoin   bool       // a whole join, with its condition, fits here
	joinFrom   []tableRef // the tables before the cursor, which a join can link to
	scopeRefs  []tableRef // every table of the cursor's own query
	joined     *tableRef  // the table of a join that still lacks its condition, last in joinFrom
	joinedAs   bool       // AS follows that table, so only its alias goes here
}

// spotAt works out what fits at the cursor from the tokens around it.
func (s *scan) spotAt() spot {
	top := len(s.chain) - 1
	scope := s.chain[top]
	before := s.inScope(scope, true)

	var out spot
	for i := top; i >= 0; i-- {
		found, _ := s.walk(s.inScope(s.chain[i], false), s.chain[i])
		out.refs = append(out.refs, found...)
		if i == top {
			out.scopeRefs = found
		}
	}
	if ref, ok := s.colList[scope]; ok {
		out.refs, out.columns, out.noWords = []tableRef{ref}, true, true
		return out
	}

	var prev string
	if len(before) > 0 {
		prev = before[len(before)-1].keyword()
	}
	joinFrom, end := s.walk(before, scope)
	out.joinFrom, out.fullJoin = joinFrom, s.fullJoinFits(before)
	if end == listAfterName || end == listNeedAlias {
		out.joined, out.joinedAs = s.joinedTable(before, joinFrom), end == listNeedAlias
	}
	switch end {
	case listNeedName:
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
	case listNeedAlias:
		out.noWords = true
		return out
	case listAfterName:
		out.words, out.wordsAlone = s.wordsAfterTable(), true
		return out
	}

	if s.first == "ALTER" && len(before) > 1 {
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
		switch s.scopes[scope].opener.keyword() {
		case "FROM", "JOIN", "EXISTS", "AS":
			out.words, out.wordsAlone = []string{"SELECT"}, true
			return out
		case "IN":
			out.words, out.columns = []string{"SELECT"}, true
			return out
		}
	}

	clause := s.clauseAt(top)
	if clause == "" {
		if s.first == "CREATE" || s.first == "ALTER" {
			out.words = slices.Concat(s.d.words().types, ddlBodyWords)
		}
		return out
	}
	if followsValue(before, s.d) {
		out.words = clauseNext[clause]
		out.wordsAlone = clause != "SET" || len(out.refs) > 0 // Else a session setting.
		if s.inCase(before) {
			out.words = slices.Concat(caseNext, out.words)
		}
		return out
	}
	functions := s.d.words().functions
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

func (s *scan) wordsAfterTable() []string {
	switch s.lastIntro {
	case "JOIN", "STRAIGHT_JOIN":
		return afterJoinWords
	case "INTO":
		return afterIntoWords
	case "UPDATE":
		if s.d == dMySQL { // Only MySQL joins right after the table being updated.
			return slices.Concat([]string{"SET", "AS"}, joinWords)
		}
		return []string{"SET", "AS"}
	case "TABLE", "TRUNCATE":
		if s.first == "ALTER" {
			return afterAlterWords
		}
		return afterDropWords
	case "FROM":
		// DELETE FROM names one table: its joins have to wait for USING.
		if len(s.chain) == 1 && s.first == "DELETE" && len(s.toks) > 1 && s.toks[1].keyword() == "FROM" {
			return afterDeleteWords
		}
		return afterFromWords
	}
	return nil
}

// inCase reports a CASE that has not ended yet.
func (s *scan) inCase(toks []token) bool {
	open := 0
	for _, t := range toks {
		switch t.keyword() {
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
func findTable(tables []*dbTable, schema, name string) *dbTable {
	var other *dbTable
	for _, t := range tables {
		if !strings.EqualFold(t.base, name) || (schema != "" && !strings.EqualFold(t.schema, schema)) {
			continue
		}
		if !t.qualified {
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
func qualifierTable(parts []string, refs []tableRef, tables []*dbTable) *dbTable {
	name := parts[len(parts)-1]
	if len(parts) > 1 {
		return findTable(tables, parts[len(parts)-2], name)
	}
	for _, r := range refs {
		if strings.EqualFold(r.alias, name) {
			return findTable(tables, r.schema, r.name)
		}
	}
	for _, r := range refs {
		if strings.EqualFold(r.name, name) {
			return findTable(tables, r.schema, r.name)
		}
	}
	return findTable(tables, "", name)
}

// joinCandidates offers the tables that a foreign key links to the tables before the
// cursor, each with the join's condition: first the tables they point to, then those
// that point to them. A table already in the query is left out, except that a table
// can join itself once.
func (sp spot) joinCandidates(tables []*dbTable, d dialect, history joinHistory, lower string, quoted, lowerWords bool) []candidate {
	taken := map[string]bool{} // the names that a new table cannot go by
	uses := map[*dbTable]int{}
	for _, r := range sp.scopeRefs {
		taken[r.goesBy()] = true
		if t := findTable(tables, r.schema, r.name); t != nil {
			uses[t]++
		}
	}
	var cs []candidate
	add := func(r tableRef, from *dbTable, schema, base string, toColumns, fromColumns []string) {
		to := findTable(tables, schema, base)
		if to == nil { // Listed nowhere, as for a key to another MySQL database.
			to = &dbTable{d: d, schema: schema, base: base, qualified: true}
		}
		if uses[to] > 0 && (to != from || uses[to] > 1) {
			return
		}
		rank := bestMatch(matchName(lower, to.base), matchName(lower, to.name))
		if rank == matchNone {
			return
		}
		text, toName := to.completionText(quoted), d.identText(to.base)
		if taken[strings.ToLower(to.base)] {
			alias := to.base + "2"
			for n := 3; taken[strings.ToLower(alias)]; n++ {
				alias = fmt.Sprintf("%s%d", to.base, n)
			}
			toName = d.identText(alias)
			text += " " + toName
		}
		text += " " + onCondition(d, lowerWords, toName, r, from, toColumns, fromColumns)
		link := newJoinLink(from, to.schema, to.base, toColumns, fromColumns)
		cs = append(cs, candidate{suggestion{text, kindJoin, &link}, rank})
	}
	eachLink(sp.joinFrom, tables, add)
	return history.sorted(cs)
}

// conditionCandidates offers the condition of a join whose table is written but not
// yet linked. The word being typed can be the table's alias, which comes first, or
// the start of ON. The alias stays as typed: quoting it could change its meaning.
func (sp spot) conditionCandidates(tables []*dbTable, d dialect, history joinHistory, word string, quoted, lowerWords bool) []candidate {
	joined := *sp.joined
	to := findTable(tables, joined.schema, joined.name)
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
		taken[r.goesBy()] = true
	}
	lower := strings.ToLower(word)
	typesAlias := word != "" && joined.alias == "" && !taken[lower] && (quoted || !d.isKeyword(strings.ToUpper(word)))
	alias := word
	if quoted {
		alias = d.quote(word)
	}
	name := joined.aliasSQL
	if name == "" {
		name = d.identText(to.base)
	}
	typesOn := !quoted && !sp.joinedAs && strings.HasPrefix("on", lower) && !taken[joined.goesBy()]
	onLower := lowerWords
	if word != "" {
		onLower = word == lower
	}
	var aliased, plain []candidate
	eachLink(sp.joinFrom[:len(sp.joinFrom)-1], tables, func(r tableRef, from *dbTable, schema, base string, toColumns, fromColumns []string) {
		if findTable(tables, schema, base) != to {
			return
		}
		link := newJoinLink(from, to.schema, to.base, toColumns, fromColumns)
		if typesAlias {
			text := alias + " " + onCondition(d, lowerWords, alias, r, from, toColumns, fromColumns)
			aliased = append(aliased, candidate{suggestion{text, kindJoin, &link}, matchPrefix})
		}
		if typesOn {
			text := onCondition(d, onLower, name, r, from, toColumns, fromColumns)
			plain = append(plain, candidate{suggestion{text, kindJoin, &link}, matchPrefix})
		}
	})
	return append(history.sorted(aliased), history.sorted(plain)...)
}

// goesBy is the lower-case name that the rest of the query knows a table by.
func (r tableRef) goesBy() string {
	if r.alias != "" {
		return strings.ToLower(r.alias)
	}
	return strings.ToLower(r.name)
}

// eachLink calls visit for each link of the tables in refs, with the other table's
// name and the columns on either side: first the links from those tables, then the
// links to them. Declared keys come before the links that column names suggest.
func eachLink(refs []tableRef, tables []*dbTable, visit func(r tableRef, from *dbTable, schema, base string, toColumns, fromColumns []string)) {
	for _, pointing := range []bool{true, false} {
		for _, r := range refs {
			from := findTable(tables, r.schema, r.name)
			if from == nil {
				continue
			}
			for _, k := range from.links(tables) {
				switch {
				case pointing && strings.EqualFold(k.schema, from.schema) && strings.EqualFold(k.table, from.base):
					visit(r, from, k.refSchema, k.refTable, k.refColumns, k.columns)
				case !pointing && strings.EqualFold(k.refSchema, from.schema) && strings.EqualFold(k.refTable, from.base):
					visit(r, from, k.schema, k.table, k.columns, k.refColumns)
				}
			}
		}
	}
}

// onCondition writes ON and the condition that links a table going by toName to r.
func onCondition(d dialect, lowerWords bool, toName string, r tableRef, from *dbTable, toColumns, fromColumns []string) string {
	on, and := "ON", "AND"
	if lowerWords {
		on, and = "on", "and"
	}
	fromName := r.aliasSQL
	if fromName == "" {
		fromName = d.identText(from.base)
	}
	pairs := make([]string, len(toColumns))
	for i := range toColumns {
		pairs[i] = toName + "." + d.identText(toColumns[i]) + " = " + fromName + "." + d.identText(fromColumns[i])
	}
	return on + " " + strings.Join(pairs, " "+and+" ")
}

// completions returns what could replace the word being typed. before and after
// are the query text on each side of the cursor.
func completions(before, after string, tables []*dbTable, d dialect) completionSet {
	return completionsWith(before, after, tables, d, nil)
}

// completionsWith is completions with the joins accepted before, which come first.
func completionsWith(before, after string, tables []*dbTable, d dialect, history joinHistory) completionSet {
	var out completionSet
	toks, end, openAt := d.lex(before)
	var word string // the typed part of the name, without its quote
	quoted := false
	switch end {
	case endString, endComment:
		return out
	case endIdent:
		out.prefix = before[openAt:]
		if strings.Contains(out.prefix, "\n") {
			return completionSet{}
		}
		quoted = true
		q := string(d.identQuote())
		word = strings.ReplaceAll(out.prefix[1:], q+q, q)
		// A closing quote on this line belongs to the name being replaced.
		line, _, _ := strings.Cut(after, "\n")
		if i := strings.Index(line, q); i >= 0 {
			out.tail = after[:i+1]
		}
	default:
		out.prefix = before[len(strings.TrimRightFunc(before, isWordRune)):]
		word = out.prefix
		out.tail = after[:len(after)-len(strings.TrimLeftFunc(after, isWordRune))]
		if out.prefix == "" {
			if out.tail != "" {
				return completionSet{} // Before a word: nothing was typed to complete.
			}
		} else {
			if r, _ := utf8.DecodeRuneInString(out.prefix); unicode.IsDigit(r) {
				return completionSet{}
			}
			toks = toks[:len(toks)-1]
		}
	}
	rest := after[len(out.tail):]
	out.spaceAfter = out.tail == "" && (rest == "" || rest[0] == '\n')

	// Names ending in a dot qualify the word being typed.
	var qualifier []string
	for len(toks) >= 2 && toks[len(toks)-1].isPunct(".") && toks[len(toks)-2].isName(d) {
		qualifier = append([]string{toks[len(toks)-2].text}, qualifier...)
		toks = toks[:len(toks)-2]
	}

	lastKeywordLower := false
	for i := len(toks) - 1; i >= 0; i-- {
		if toks[i].kind == tokWord && d.words().has[toks[i].keyword()] {
			lastKeywordLower = toks[i].text == strings.ToLower(toks[i].text)
			break
		}
	}

	afterToks, _, _ := d.lex(rest)
	sp := newScan(slices.Concat(toks, afterToks), len(toks), d).spotAt()

	// The columns of every table in the statement are read before they are asked for.
	var resolved []*dbTable
	for _, r := range sp.refs {
		if t := findTable(tables, r.schema, r.name); t != nil && !slices.Contains(resolved, t) {
			resolved = append(resolved, t)
		}
	}
	var named *dbTable // what a qualifier refers to
	if qualifier != nil {
		named = qualifierTable(qualifier, sp.refs, tables)
	}
	for _, t := range append(slices.Clone(resolved), named) {
		if t != nil && !t.loaded && !t.columnsAsked && !slices.Contains(out.need, t) {
			out.need = append(out.need, t)
		}
	}
	for _, t := range resolved {
		if !t.keysAsked {
			out.needKeys = append(out.needKeys, t)
		}
	}

	lower := strings.ToLower(word)
	columnsOf := func(ts ...*dbTable) []candidate {
		var cs []candidate
		for _, t := range ts {
			for _, c := range t.knownColumns() {
				if rank := matchName(lower, c); rank != matchNone {
					cs = append(cs, candidate{suggestion{text: d.nameText(c, quoted), kind: kindColumn}, rank})
				}
			}
		}
		return cs
	}
	matchingTables := func() []candidate {
		var cs []candidate
		for _, t := range tables {
			if rank := bestMatch(matchName(lower, t.base), matchName(lower, t.name)); rank != matchNone {
				cs = append(cs, candidate{suggestion{text: t.completionText(quoted), kind: kindTable}, rank})
			}
		}
		return cs
	}
	tablesInSchema := func(schema string) []candidate {
		var cs []candidate
		for _, t := range tables {
			if !strings.EqualFold(t.schema, schema) {
				continue
			}
			if rank := matchName(lower, t.base); rank != matchNone {
				cs = append(cs, candidate{suggestion{text: d.nameText(t.base, quoted), kind: kindTable}, rank})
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
	var fitting, others []suggestion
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
		case !quoted && out.tail == "" && (upper == "JOIN" || upper == "STRAIGHT_JOIN") &&
			d.words().has[upper] && slices.Contains(sp.words, upper):
			// The keyword is written but the cursor is still on it: it stays as typed.
			joins = sp.joinCandidates(tables, d, history, "", false, word == lower)
			for i := range joins {
				joins[i].text = word + " " + joins[i].text
			}
		case sp.joined != nil && (out.tail == "" || (quoted && out.tail == string(d.identQuote()))):
			joins = sp.conditionCandidates(tables, d, history, word, quoted, lastKeywordLower)
		}
		if !sp.tables && word != "" {
			secondary = matchingTables()
		}
		if !quoted && !sp.noWords && (word != "" || sp.wordsAlone) {
			for _, w := range sp.words {
				if kind := d.words().kindOf(w); kind != "" && wordFits(w, lower) {
					fitting = append(fitting, suggestion{text: wordCase(w), kind: kind})
				}
			}
			if word != "" && !sp.tables {
				for _, it := range d.words().all {
					if strings.HasPrefix(strings.ToLower(it.text), lower) {
						others = append(others, suggestion{text: wordCase(it.text), kind: it.kind})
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
	var items []suggestion
	take := func(cs []candidate, starts bool) {
		for _, c := range cs {
			if (c.rank == matchExact || c.rank == matchPrefix) == starts {
				items = append(items, c.suggestion)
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
	typed := out.prefix + out.tail
	seen := map[string]bool{}
	for _, it := range items {
		key := strings.ToLower(it.text)
		if seen[key] {
			continue
		}
		seen[key] = true
		if strings.EqualFold(it.text, typed) {
			if out.tail != "" {
				out.items = nil // The cursor is inside a word that is already right.
				return out
			}
			continue
		}
		out.items = append(out.items, it)
	}
	return out
}

// queryState reads the completions at the SQL box's cursor, even while hidden.
func (m *model) queryState() completionSet {
	lines := strings.Split(m.query.Value(), "\n")
	row := m.query.Line()
	if row >= len(lines) {
		return completionSet{}
	}
	info := m.query.LineInfo()
	current := []rune(lines[row])
	col := min(info.StartColumn+info.ColumnOffset, len(current))
	before := strings.Join(append(lines[:row:row], string(current[:col])), "\n")
	after := strings.Join(append([]string{string(current[col:])}, lines[row+1:]...), "\n")
	return completionsWith(before, after, m.tables, m.dialect(), m.joinHistory())
}

// queryCompletions returns what the SQL box offers at its cursor.
func (m *model) queryCompletions() completionSet {
	if m.suggHidden {
		return completionSet{}
	}
	return m.queryState()
}

// acceptCompletion replaces the word being typed with item. A keyword brings its
// space, so that what follows it is offered at once.
func (m *model) acceptCompletion(c completionSet, item suggestion) tea.Cmd {
	for range []rune(c.tail) {
		m.query, _ = m.query.Update(tea.KeyMsg{Type: tea.KeyDelete})
	}
	for range []rune(c.prefix) {
		m.query, _ = m.query.Update(tea.KeyMsg{Type: tea.KeyBackspace})
	}
	if item.link != nil {
		m.rememberJoin(*item.link)
	}
	addSpace := c.spaceAfter && (item.kind == kindKeyword || item.kind == kindType)
	text := item.text
	if addSpace {
		text += " "
	}
	// Paste keeps the textarea from reading words like "end" or "left" as keys.
	var cmd tea.Cmd
	m.query, cmd = m.query.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(text), Paste: true})
	m.suggIdx, m.suggHidden, m.suggSpace = 0, !addSpace, addSpace
	return cmd
}

// absorbAddedSpace keeps habits working after a keyword brought its own space: a
// typed space is not doubled, and punctuation closes up to the word. It reports
// whether nothing is left of msg.
func (m *model) absorbAddedSpace(msg tea.KeyMsg) (tea.KeyMsg, bool) {
	if !m.suggSpace {
		return msg, false
	}
	m.suggSpace = false
	if msg.Paste || (msg.Type != tea.KeyRunes && msg.Type != tea.KeySpace) || len(msg.Runes) == 0 {
		return msg, false
	}
	switch msg.Runes[0] {
	case ' ':
		msg.Runes = msg.Runes[1:]
		return msg, len(msg.Runes) == 0
	case ';', ',', ')':
		m.query, _ = m.query.Update(tea.KeyMsg{Type: tea.KeyBackspace})
	}
	return msg, false
}

// columnsMsg carries columns read for completion.
type columnsMsg struct {
	columns map[*dbTable][]string
}

// fetchColumns reads the columns of tables the statement names, once per table.
// Failing leaves those tables without column completion until the next reload: it
// must not interrupt typing.
func (m *model) fetchColumns() tea.Cmd {
	need := m.queryState().need
	if len(need) == 0 || m.db == nil {
		return nil
	}
	type target struct {
		table               *dbTable
		query, schema, base string
	}
	targets := make([]target, len(need))
	for i, t := range need {
		t.columnsAsked = true
		targets[i] = target{t, t.d.columnsSQL(), t.schema, t.base}
	}
	db, parent := m.db, m.asideCtx
	return m.spawn(func() tea.Msg {
		ctx, cancel := context.WithTimeout(parent, 10*time.Second)
		defer cancel()
		found := map[*dbTable][]string{}
		for _, t := range targets {
			rows, err := db.QueryAside(ctx, t.query, t.schema, t.base)
			if err != nil {
				continue
			}
			if _, data, _, err := readRows(rows, 0, nil); err == nil {
				names := make([]string, len(data))
				for i, r := range data {
					names[i] = r[0]
				}
				found[t.table] = names
			}
		}
		return columnsMsg{found}
	})
}

// applyColumns stores columns that were read. The list changes under the cursor, so
// the selection returns to its top.
func (m *model) applyColumns(msg columnsMsg) {
	for t, names := range msg.columns {
		t.listedColumns = names
	}
	if len(msg.columns) > 0 {
		m.suggIdx = 0
	}
}

// foreignKeysMsg carries foreign keys read for completion, and the columns whose
// names point to a table.
type foreignKeysMsg struct {
	keys, guessed map[*dbTable][]foreignKey
}

// fetchForCompletion reads what completion lacks about the tables the statement names.
func (m *model) fetchForCompletion() tea.Cmd {
	return tea.Batch(m.fetchColumns(), m.fetchForeignKeys())
}

// fetchForeignKeys reads the foreign keys of tables the statement names, once per
// table. Like fetchColumns, it stays silent on failure: joins are then offered
// without a condition, as plain tables.
func (m *model) fetchForeignKeys() tea.Cmd {
	need := m.queryState().needKeys
	if len(need) == 0 || m.db == nil {
		return nil
	}
	type target struct {
		table               *dbTable
		query, schema, base string
		guessQuery          string
		guessArgs           []any
	}
	targets := make([]target, len(need))
	for i, t := range need {
		t.keysAsked = true
		targets[i] = target{table: t, query: t.d.foreignKeysSQL(), schema: t.schema, base: t.base}
		targets[i].guessQuery, targets[i].guessArgs = t.guessedKeysQuery()
	}
	db, parent := m.db, m.asideCtx
	return m.spawn(func() tea.Msg {
		ctx, cancel := context.WithTimeout(parent, 10*time.Second)
		defer cancel()
		read := func(query string, args ...any) ([][]string, bool) {
			rows, err := db.QueryAside(ctx, query, args...)
			if err != nil {
				return nil, false
			}
			_, data, _, err := readRows(rows, 0, nil)
			return data, err == nil
		}
		msg := foreignKeysMsg{map[*dbTable][]foreignKey{}, map[*dbTable][]foreignKey{}}
		for _, t := range targets {
			if data, ok := read(t.query, t.schema, t.base, t.schema, t.base); ok {
				msg.keys[t.table] = foreignKeysFrom(data)
			}
			if data, ok := read(t.guessQuery, t.guessArgs...); ok {
				msg.guessed[t.table] = guessedKeysFrom(t.schema, t.base, data)
			}
		}
		return msg
	})
}

// applyForeignKeys stores keys that were read. The list changes under the cursor, so
// the selection returns to its top.
func (m *model) applyForeignKeys(msg foreignKeysMsg) {
	for t, keys := range msg.keys {
		t.foreignKeys = keys
	}
	for t, keys := range msg.guessed {
		t.guessedKeys = keys
	}
	if len(msg.keys) > 0 || len(msg.guessed) > 0 {
		m.suggIdx = 0
	}
}

// viewQueryHeader is the SQL label, with the selected completion's place in the list.
func (m *model) viewQueryHeader() string {
	label := muted.Render("SQL")
	items := m.queryCompletions().items
	if len(items) == 0 {
		return label
	}
	return label + muted.Render(fmt.Sprintf("  %d/%d", m.suggIdx%len(items)+1, len(items)))
}

const (
	popupRows      = 6
	popupNameWidth = 72 // room for a join's condition
	popupKindWidth = 8  // "function"
)

// withCompletions draws the completion list over the rows above the SQL box, lined
// up with the word being typed. The textarea does not tell how far it has scrolled,
// so the list sits above the box rather than next to the cursor's row.
func (m *model) withCompletions(view string) string {
	if m.focus != focusQuery {
		return view
	}
	set := m.queryCompletions()
	if len(set.items) == 0 {
		return view
	}
	const padding = 3 // around the name, and between it and the kind
	left := sidebarWidth + 1
	boxWidth := m.w - sidebarWidth - 2
	selected := m.suggIdx % len(set.items)
	rows := min(popupRows, len(set.items), m.gridHeight()-1)
	first := max(selected-rows+1, 0)
	shown := set.items[first : first+rows]

	// A name comes from the server, so it must not reach the terminal as it is.
	nameWidth := 1
	for _, it := range shown {
		nameWidth = max(nameWidth, lipgloss.Width(cleanCell(it.text)))
	}
	nameWidth = min(nameWidth, popupNameWidth, boxWidth-popupKindWidth-padding)
	width := nameWidth + popupKindWidth + padding

	gutter := max(boxWidth-m.query.Width(), 0)
	x := left + gutter + m.query.LineInfo().CharOffset - lipgloss.Width(set.prefix)
	x = max(min(x, m.w-1-width), left)

	lines := strings.Split(view, "\n")
	top := 1 + m.gridHeight() - rows // Below the title, ending on the row above the box.
	for i, it := range shown {
		name := fit(cleanCell(it.text), nameWidth)
		kind := fit(it.kind, popupKindWidth)
		var row string
		if first+i == selected {
			row = lipgloss.NewStyle().Foreground(cInk).Background(cCyan).Bold(true).Render(" " + name + " " + kind + " ")
		} else {
			row = fg.Background(cRowBg).Render(" "+name+" ") + muted.Background(cRowBg).Render(kind+" ")
		}
		y := top + i
		lines[y] = ansi.Truncate(lines[y], x, "") + row + ansi.TruncateLeft(lines[y], x+width, "")
	}
	return strings.Join(lines, "\n")
}
