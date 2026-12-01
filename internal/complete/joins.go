package complete

import (
	"fmt"
	"slices"
	"strings"

	"cubby/internal/db"
)

// JoinLink is what is remembered of an accepted join: the table it starts from, and
// the table and columns it links to, both in lower case.
type JoinLink struct {
	from, to string
}

func newJoinLink(from *db.Table, schema, base string, toColumns, fromColumns []string) JoinLink {
	return JoinLink{
		from: strings.ToLower(from.Schema + "." + from.Base),
		to:   strings.ToLower(fmt.Sprintf("%s.%s(%s)=(%s)", schema, base, strings.Join(toColumns, ","), strings.Join(fromColumns, ","))),
	}
}

// JoinHistory holds, for each table, the joins last accepted from it, newest first.
type JoinHistory map[string][]string

const JoinsKept = 10

// per table

// Add puts l first, once.
func (h JoinHistory) Add(l JoinLink) {
	recent := slices.DeleteFunc(slices.Clone(h[l.from]), func(s string) bool { return s == l.to })
	recent = slices.Insert(recent, 0, l.to)
	h[l.from] = recent[:min(len(recent), JoinsKept)]
}

// sorted puts the joins accepted before first, newest first, and keeps the order of
// the rest.
func (h JoinHistory) sorted(cs []candidate) []candidate {
	if len(h) == 0 {
		return cs
	}
	age := func(c candidate) int {
		if c.Link != nil {
			if i := slices.Index(h[c.Link.from], c.Link.to); i >= 0 {
				return i
			}
		}
		return JoinsKept
	}
	slices.SortStableFunc(cs, func(a, b candidate) int { return age(a) - age(b) })
	return cs
}
