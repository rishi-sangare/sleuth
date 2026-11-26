// Package qlang is the search query language the query model writes: the
// subset of Zoekt syntax that Sleuth uses. Zoekt's own parser is the source
// of truth for "is this valid"; grammar.gbnf constrains decoding so the
// model can only emit strings in that subset.
package qlang

import (
	"sort"
	"strings"

	zq "github.com/sourcegraph/zoekt/query"
)

// Valid reports whether Zoekt accepts the query, and why not.
func Valid(q string) error {
	_, err := zq.Parse(q)
	return err
}

// Normalize puts a query in a canonical form so two queries that mean the
// same thing compare equal: whitespace collapsed, top-level clauses sorted.
// (Sorting is only safe at the top level, where clauses are ANDed.)
func Normalize(q string) string {
	parts := splitTop(strings.TrimSpace(q))
	if len(parts) == 0 {
		return ""
	}
	for _, p := range parts {
		if strings.EqualFold(p, "or") {
			return strings.Join(parts, " ") // contains OR at top level: order matters
		}
	}
	sort.Strings(parts)
	return strings.Join(parts, " ")
}

// splitTop splits on spaces that are outside quotes and parentheses.
func splitTop(q string) []string {
	var out []string
	var cur strings.Builder
	depth, inQuote, esc := 0, false, false
	flush := func() {
		if s := cur.String(); s != "" {
			out = append(out, s)
		}
		cur.Reset()
	}
	for _, r := range q {
		switch {
		case esc:
			esc = false
		case r == '\\' && inQuote:
			esc = true
		case r == '"':
			inQuote = !inQuote
		case !inQuote && r == '(':
			depth++
		case !inQuote && r == ')':
			depth--
		case !inQuote && depth == 0 && (r == ' ' || r == '\t' || r == '\n'):
			flush()
			continue
		}
		cur.WriteRune(r)
	}
	flush()
	return out
}
