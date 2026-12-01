package tui

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"cubby/internal/db"
)

// joinLink is what is remembered of an accepted join: the table it starts from, and
// the table and columns it links to, both in lower case.
type joinLink struct {
	from, to string
}

func newJoinLink(from *db.Table, schema, base string, toColumns, fromColumns []string) joinLink {
	return joinLink{
		from: strings.ToLower(from.Schema + "." + from.Base),
		to:   strings.ToLower(fmt.Sprintf("%s.%s(%s)=(%s)", schema, base, strings.Join(toColumns, ","), strings.Join(fromColumns, ","))),
	}
}

// joinHistory holds, for each table, the joins last accepted from it, newest first.
type joinHistory map[string][]string

const joinsKept = 10 // per table

// add puts l first, once.
func (h joinHistory) add(l joinLink) {
	recent := slices.DeleteFunc(slices.Clone(h[l.from]), func(s string) bool { return s == l.to })
	recent = slices.Insert(recent, 0, l.to)
	h[l.from] = recent[:min(len(recent), joinsKept)]
}

// sorted puts the joins accepted before first, newest first, and keeps the order of
// the rest.
func (h joinHistory) sorted(cs []candidate) []candidate {
	if len(h) == 0 {
		return cs
	}
	age := func(c candidate) int {
		if c.link != nil {
			if i := slices.Index(h[c.link.from], c.link.to); i >= 0 {
				return i
			}
		}
		return joinsKept
	}
	slices.SortStableFunc(cs, func(a, b candidate) int { return age(a) - age(b) })
	return cs
}

// joinHistory is the history of the open connection, if any.
func (m *model) joinHistory() joinHistory {
	if m.activeConn < 0 || m.activeConn >= len(m.conns) {
		return nil
	}
	return m.joins[m.conns[m.activeConn].Name]
}

// rememberJoin puts an accepted join first in the open connection's history, and
// saves it. A failed save is shown, but the history stays until quit.
func (m *model) rememberJoin(l joinLink) {
	if m.activeConn < 0 || m.activeConn >= len(m.conns) {
		return
	}
	if m.joins == nil {
		m.joins = map[string]joinHistory{}
	}
	name := m.conns[m.activeConn].Name
	if m.joins[name] == nil {
		m.joins[name] = joinHistory{}
	}
	m.joins[name].add(l)
	if m.joinsPath == "" {
		return
	}
	if err := saveJoins(m.joinsPath, m.joins); err != nil {
		m.flash, m.failed = "Recent joins not saved: "+oneLine(err), true
	}
}

// loadJoins reads the join history. A missing file means none is kept yet.
func loadJoins(path string) (map[string]joinHistory, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]joinHistory{}, nil
	}
	if err != nil {
		return nil, err
	}
	joins := map[string]joinHistory{}
	if err := json.Unmarshal(data, &joins); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return joins, nil
}

func saveJoins(path string, joins map[string]joinHistory) error {
	data, err := json.MarshalIndent(joins, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(path, append(data, '\n'))
}

// joinsPathBeside is the file for the join history, next to the connections file.
func joinsPathBeside(connsPath string) string {
	return filepath.Join(filepath.Dir(connsPath), "joins.json")
}
