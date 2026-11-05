package main

import (
	"slices"
	"strings"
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

// The words each server refuses as a bare table or column name. TestServers checks
// them against the server's own list. Quoting a name needlessly is harmless, so a
// word reserved only in another server version stays listed.
var (
	postgresReserved = wordSet(`
		ALL ANALYSE ANALYZE AND ANY ARRAY AS ASC ASYMMETRIC AUTHORIZATION BINARY BOTH CASE
		CAST CHECK COLLATE COLLATION COLUMN CONCURRENTLY CONSTRAINT CREATE CROSS
		CURRENT_CATALOG CURRENT_DATE CURRENT_ROLE CURRENT_SCHEMA CURRENT_TIME
		CURRENT_TIMESTAMP CURRENT_USER DEFAULT DEFERRABLE DESC DISTINCT DO ELSE END EXCEPT
		FALSE FETCH FOR FOREIGN FREEZE FROM FULL GRANT GROUP HAVING ILIKE IN INITIALLY INNER
		INTERSECT INTO IS ISNULL JOIN LATERAL LEADING LEFT LIKE LIMIT LOCALTIME LOCALTIMESTAMP
		NATURAL NOT NOTNULL NULL OFFSET ON ONLY OR ORDER OUTER OVERLAPS PLACING PRIMARY
		REFERENCES RETURNING RIGHT SELECT SESSION_USER SIMILAR SOME SYMMETRIC SYSTEM_USER
		TABLE TABLESAMPLE THEN TO TRAILING TRUE UNION UNIQUE USER USING VARIADIC VERBOSE WHEN
		WHERE WINDOW WITH`)
	mysqlReserved = wordSet(`
		ACCESSIBLE ADD ALL ALTER ANALYZE AND AS ASC ASENSITIVE BEFORE BETWEEN BIGINT BINARY
		BLOB BOTH BY CALL CASCADE CASE CHANGE CHAR CHARACTER CHECK COLLATE COLUMN CONDITION
		CONSTRAINT CONTINUE CONVERT CREATE CROSS CUBE CUME_DIST CURRENT_DATE CURRENT_TIME
		CURRENT_TIMESTAMP CURRENT_USER CURSOR DATABASE DATABASES DAY_HOUR DAY_MICROSECOND
		DAY_MINUTE DAY_SECOND DEC DECIMAL DECLARE DEFAULT DELAYED DELETE DENSE_RANK DESC
		DESCRIBE DETERMINISTIC DISTINCT DISTINCTROW DIV DOUBLE DROP DUAL EACH ELSE ELSEIF
		EMPTY ENCLOSED ESCAPED EXCEPT EXISTS EXIT EXPLAIN FALSE FETCH FIRST_VALUE FLOAT FLOAT4
		FLOAT8 FOR FORCE FOREIGN FROM FULLTEXT FUNCTION GENERATED GET GRANT GROUP GROUPING
		GROUPS HAVING HIGH_PRIORITY HOUR_MICROSECOND HOUR_MINUTE HOUR_SECOND IF IGNORE IN
		INDEX INFILE INNER INOUT INSENSITIVE INSERT INT INT1 INT2 INT3 INT4 INT8 INTEGER
		INTERSECT INTERVAL INTO IO_AFTER_GTIDS IO_BEFORE_GTIDS IS ITERATE JOIN JSON_TABLE KEY
		KEYS KILL LAG LAST_VALUE LATERAL LEAD LEADING LEAVE LEFT LIKE LIMIT LINEAR LINES LOAD
		LOCALTIME LOCALTIMESTAMP LOCK LONG LONGBLOB LONGTEXT LOOP LOW_PRIORITY MANUAL
		MASTER_BIND MASTER_SSL_VERIFY_SERVER_CERT MATCH MAXVALUE MEDIUMBLOB MEDIUMINT
		MEDIUMTEXT MIDDLEINT MINUTE_MICROSECOND MINUTE_SECOND MOD MODIFIES NATURAL NOT
		NO_WRITE_TO_BINLOG NTH_VALUE NTILE NULL NUMERIC OF ON OPTIMIZE OPTIMIZER_COSTS OPTION
		OPTIONALLY OR ORDER OUT OUTER OUTFILE OVER PARALLEL PARTITION PERCENT_RANK PRECISION
		PRIMARY PROCEDURE PURGE QUALIFY RANGE RANK READ READS READ_WRITE REAL RECURSIVE
		REFERENCES REGEXP RELEASE RENAME REPEAT REPLACE REQUIRE RESIGNAL RESTRICT RETURN
		REVOKE RIGHT RLIKE ROW ROWS ROW_NUMBER SCHEMA SCHEMAS SECOND_MICROSECOND SELECT
		SENSITIVE SEPARATOR SET SHOW SIGNAL SMALLINT SPATIAL SPECIFIC SQL SQLEXCEPTION
		SQLSTATE SQLWARNING SQL_BIG_RESULT SQL_CALC_FOUND_ROWS SQL_SMALL_RESULT SSL STARTING
		STORED STRAIGHT_JOIN SYSTEM TABLE TABLESAMPLE TERMINATED THEN TINYBLOB TINYINT
		TINYTEXT TO TRAILING TRIGGER TRUE UNDO UNION UNIQUE UNLOCK UNSIGNED UPDATE USAGE USE
		USING UTC_DATE UTC_TIME UTC_TIMESTAMP VALUES VARBINARY VARCHAR VARCHARACTER VARYING
		VIRTUAL WHEN WHERE WHILE WINDOW WITH WRITE XOR YEAR_MONTH ZEROFILL`)

	// clauseWords can follow a table name, so they are not read as its alias, or
	// can come before a parenthesis without making it a function call. Some are not
	// reserved on every server.
	clauseWords = wordSet(`
		ADD ALL ALTER AND ANY AS BETWEEN BY CASCADE CHANGE CONFLICT CROSS DELETE DROP DUPLICATE
		EXCEPT EXISTS FETCH FOR FORCE FROM FULL GROUP HAVING IGNORE IN INNER INSERT INTERSECT
		JOIN LEFT LIMIT MODIFY NATURAL NOT OFFSET ON OR ORDER OUTER PARTITION RENAME RESTRICT
		RETURNING RIGHT SELECT SET SOME STRAIGHT_JOIN TABLESAMPLE UNION UPDATE USE USING VALUES
		WHEN WHERE WINDOW`)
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

func wordSet(words string) map[string]bool {
	set := map[string]bool{}
	for _, w := range strings.Fields(words) {
		set[w] = true
	}
	return set
}

func (d dialect) reserved() map[string]bool {
	if d == dPostgres {
		return postgresReserved
	}
	return mysqlReserved
}

// isKeyword reports a word that cannot be read as an alias or a function's name.
func (d dialect) isKeyword(upper string) bool {
	return clauseWords[upper] || d.reserved()[upper]
}

// The word lists per dialect, built once.
type wordList struct {
	all       []suggestion // every word, in ranking order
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
					l.all = append(l.all, suggestion{text: w, kind: kind})
				}
			}
		}
	}
	add(kindKeyword, commonKeywords, keywords)
	add(kindType, commonTypes, types)
	add(kindFunction, commonFunctions, functions)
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
	return kindKeyword
}

// wordFits reports whether a lower-case typed word leads to w. Typing towards JOIN
// reaches every join, not only those that start with it.
func wordFits(w, lower string) bool {
	return strings.HasPrefix(strings.ToLower(w), lower) ||
		(strings.HasSuffix(w, "JOIN") && strings.HasPrefix("join", lower))
}

func (d dialect) words() *wordList {
	if d == dPostgres {
		return postgresWords
	}
	return mysqlWords
}
