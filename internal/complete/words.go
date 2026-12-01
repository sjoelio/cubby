package complete

import (
	"slices"
	"strings"

	"cubby/internal/sqltext"
)

// Each list is in ranking order: tab accepts the first match, so the most used
// word for each letter comes first.
var (
	commonKeywords = strings.Fields(`
		SELECT FROM WHERE AND OR NOT NULL IS IN LIKE GROUP BY HAVING ORDER LIMIT OFFSET
		DISTINCT AS ASC DESC JOIN LEFT INNER RIGHT OUTER CROSS NATURAL ON USING
		UNION ALL INTERSECT EXCEPT CASE WHEN THEN ELSE END EXISTS BETWEEN CAST
		INSERT INTO VALUES DEFAULT UPDATE SET DELETE TRUNCATE
		CREATE TABLE ALTER DROP INDEX VIEW TRIGGER ADD COLUMN RENAME TO IF SCHEMA
		PRIMARY KEY FOREIGN REFERENCES UNIQUE CHECK CONSTRAINT CASCADE RESTRICT
		WITH RECURSIVE EXPLAIN ANALYZE SHOW OVER PARTITION
		BEGIN COMMIT ROLLBACK TRANSACTION TRUE FALSE`)
	postgresKeywords = strings.Fields(`
		FULL ILIKE SIMILAR RETURNING LATERAL ONLY NULLS FIRST LAST FILTER
		CONFLICT DO NOTHING MATERIALIZED SEQUENCE EXTENSION VACUUM`)
	mysqlKeywords = strings.Fields(`
		REPLACE REGEXP DESCRIBE USE TABLES COLUMNS DATABASES DATABASE DUPLICATE IGNORE
		STRAIGHT_JOIN MODIFY CHANGE ENGINE AUTO_INCREMENT`)

	commonTypes   = strings.Fields(`INTEGER BIGINT SMALLINT TEXT VARCHAR CHAR BOOLEAN NUMERIC DECIMAL REAL DATE TIME TIMESTAMP`)
	postgresTypes = strings.Fields(`UUID JSONB JSON BYTEA SERIAL BIGSERIAL TIMESTAMPTZ INTERVAL`)
	mysqlTypes    = strings.Fields(`INT TINYINT DATETIME BLOB JSON ENUM DOUBLE FLOAT`)

	commonFunctions = strings.Fields(`
		COUNT SUM AVG MIN MAX COALESCE NULLIF LENGTH LOWER UPPER SUBSTRING SUBSTR TRIM
		ROUND ABS CONCAT REPLACE NOW EXTRACT ROW_NUMBER RANK CURRENT_TIMESTAMP CURRENT_DATE`)
	postgresFunctions = strings.Fields(`STRING_AGG ARRAY_AGG JSON_AGG TO_CHAR DATE_TRUNC GENERATE_SERIES`)
	mysqlFunctions    = strings.Fields(`IFNULL GROUP_CONCAT DATE_FORMAT DATE_ADD UNIX_TIMESTAMP LAST_INSERT_ID`)
)

// What fits in each spot of a statement, in ranking order.
var (
	startWords = strings.Fields(`
		SELECT INSERT UPDATE DELETE WITH CREATE ALTER DROP TRUNCATE EXPLAIN
		BEGIN COMMIT ROLLBACK SET SHOW DESCRIBE USE`)
	// joinWords holds every way to write a join. A dialect offers those whose words
	// it has, so FULL and STRAIGHT_JOIN follow the server.
	joinWords = []string{
		"JOIN", "LEFT JOIN", "INNER JOIN", "RIGHT JOIN", "FULL JOIN", "CROSS JOIN", "NATURAL JOIN", "STRAIGHT_JOIN",
		"LEFT OUTER JOIN", "RIGHT OUTER JOIN", "FULL OUTER JOIN",
		"NATURAL LEFT JOIN", "NATURAL RIGHT JOIN", "NATURAL FULL JOIN", "NATURAL INNER JOIN",
		"NATURAL LEFT OUTER JOIN", "NATURAL RIGHT OUTER JOIN", "NATURAL FULL OUTER JOIN",
	}
	afterFromWords = slices.Concat([]string{"WHERE"}, joinWords,
		strings.Fields(`GROUP ORDER LIMIT OFFSET HAVING UNION AS`))
	afterJoinWords   = append(strings.Fields(`ON USING`), afterFromWords...)
	afterDeleteWords = strings.Fields(`WHERE USING ORDER LIMIT RETURNING AS`)
	afterIntoWords   = strings.Fields(`VALUES SELECT DEFAULT SET`)
	afterAlterWords  = strings.Fields(`ADD DROP ALTER RENAME MODIFY CHANGE`)
	afterDropWords   = strings.Fields(`CASCADE RESTRICT`)

	// nextWords holds what must follow a word, shown without any typing.
	nextWords = map[string][]string{
		"GROUP": {"BY"}, "ORDER": {"BY"}, "PARTITION": {"BY"},
		"LEFT": {"JOIN", "OUTER JOIN"}, "RIGHT": {"JOIN", "OUTER JOIN"}, "FULL": {"JOIN", "OUTER JOIN"},
		"INNER": {"JOIN"}, "CROSS": {"JOIN"}, "OUTER": {"JOIN"},
		"NATURAL": {
			"JOIN", "LEFT JOIN", "RIGHT JOIN", "FULL JOIN", "INNER JOIN",
			"LEFT OUTER JOIN", "RIGHT OUTER JOIN", "FULL OUTER JOIN",
		},
		"INSERT": {"INTO"}, "DELETE": {"FROM"}, "REPLACE": {"INTO"},
		"CREATE":  {"TABLE", "INDEX", "UNIQUE", "VIEW", "SCHEMA", "TRIGGER"},
		"DROP":    {"TABLE", "INDEX", "VIEW", "SCHEMA", "TRIGGER"},
		"ALTER":   {"TABLE"},
		"UNION":   {"ALL", "SELECT"},
		"PRIMARY": {"KEY"}, "FOREIGN": {"KEY"},
		"IF": {"EXISTS", "NOT"}, "IS": {"NULL", "NOT", "TRUE", "FALSE"}, "NULLS": {"FIRST", "LAST"},
		"EXPLAIN": {"ANALYZE", "SELECT"},
	}
	// alterNextWords replaces nextWords inside ALTER TABLE.
	alterNextWords = map[string][]string{
		"ADD":    {"COLUMN", "CONSTRAINT", "INDEX", "PRIMARY", "FOREIGN", "UNIQUE"},
		"DROP":   {"COLUMN", "CONSTRAINT", "INDEX"},
		"ALTER":  {"COLUMN"},
		"RENAME": {"COLUMN", "TO"},
	}

	exprWords     = strings.Fields(`NOT EXISTS NULL TRUE FALSE CASE CAST`)
	valueWords    = strings.Fields(`DEFAULT NULL TRUE FALSE`)
	ddlBodyWords  = strings.Fields(`PRIMARY FOREIGN UNIQUE CHECK CONSTRAINT NOT NULL DEFAULT REFERENCES`)
	slotWords     = strings.Fields(`IF NOT EXISTS ONLY LATERAL`)
	conditionNext = strings.Fields(`AND OR IS IN LIKE ILIKE NOT BETWEEN`)
	whereNext     = append(slices.Clone(conditionNext), strings.Fields(`GROUP ORDER LIMIT OFFSET RETURNING UNION`)...)
	onNext        = slices.Concat(conditionNext, joinWords, strings.Fields(`WHERE GROUP ORDER LIMIT`))
	havingNext    = append(slices.Clone(conditionNext), strings.Fields(`ORDER LIMIT OFFSET`)...)
	caseNext      = strings.Fields(`THEN WHEN ELSE END`)
	clauseNext    = map[string][]string{
		"SELECT": {"FROM", "AS"}, "RETURNING": {"AS"}, "FROM": afterFromWords,
		"WHERE": whereNext, "ON": onNext, "HAVING": havingNext,
		"GROUP BY": {"HAVING", "ORDER", "LIMIT"}, "ORDER BY": {"ASC", "DESC", "NULLS", "LIMIT", "OFFSET"},
		"PARTITION BY": {"ORDER"}, "SET": {"WHERE", "FROM", "RETURNING"}, "VALUES": {"ON", "RETURNING"},
		"LIMIT": {"OFFSET"}, "OFFSET": {"LIMIT", "FETCH"},
	}
)

// The word lists per dialect, built once.
type wordList struct {
	all       []Suggestion // every word, in ranking order
	functions []string
	types     []string
	has       map[string]bool
	kind      map[string]string
}

var (
	postgresWords = newWordList(postgresKeywords, postgresTypes, postgresFunctions)
	mysqlWords    = newWordList(mysqlKeywords, mysqlTypes, mysqlFunctions)
)

func newWordList(keywords, types, functions []string) *wordList {
	l := &wordList{has: map[string]bool{}, kind: map[string]string{}}
	add := func(kind string, groups ...[]string) {
		for _, g := range groups {
			for _, w := range g {
				if !l.has[w] {
					l.has[w] = true
					l.kind[w] = kind
					l.all = append(l.all, Suggestion{Text: w, Kind: kind})
				}
			}
		}
	}
	add(KindKeyword, commonKeywords, keywords)
	add(KindType, commonTypes, types)
	add(KindFunction, commonFunctions, functions)
	l.functions = slices.Concat(commonFunctions, functions)
	l.types = slices.Concat(commonTypes, types)
	return l
}

// kindOf returns what a word is, or "" if the dialect lacks it. A phrase needs all
// of its words.
func (l *wordList) kindOf(word string) string {
	parts := strings.Fields(word)
	if len(parts) == 1 {
		return l.kind[word]
	}
	for _, p := range parts {
		if !l.has[p] {
			return ""
		}
	}
	return KindKeyword
}

// wordFits reports whether a lower-case typed word leads to w. Typing towards JOIN
// reaches every join, not only those that start with it.
func wordFits(w, lower string) bool {
	return strings.HasPrefix(strings.ToLower(w), lower) ||
		(strings.HasSuffix(w, "JOIN") && strings.HasPrefix("join", lower))
}

func wordsOf(d sqltext.Dialect) *wordList {
	if d == sqltext.Postgres {
		return postgresWords
	}
	return mysqlWords
}
