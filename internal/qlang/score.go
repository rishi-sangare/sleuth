package qlang

import (
	"regexp"
	"strings"
)

// Filters returns the set of filter prefixes a query uses (repo, file,
// -file, sym, lang, case, type, content), plus "regex" for quoted strings and
// "or" for disjunctions. Used to classify mistakes.
func Filters(q string) map[string]bool {
	out := map[string]bool{}
	for _, p := range splitTop(q) {
		neg := strings.HasPrefix(p, "-")
		body := strings.TrimPrefix(p, "-")
		if i := strings.Index(body, ":"); i > 0 && !strings.HasPrefix(body, `"`) && !strings.HasPrefix(body, "(") {
			name := body[:i]
			if neg {
				name = "-" + name
			}
			out[name] = true
			continue
		}
		if strings.HasPrefix(body, `"`) {
			out["regex"] = true
		}
		if strings.HasPrefix(body, "(") && strings.Contains(body, " or ") {
			out["or"] = true
		}
	}
	return out
}

var repoFilterRe = regexp.MustCompile(`repo:\^?([A-Za-z0-9_.\\-]+)\$?`)

// RepoOf returns the repo named in a query's repo: filter, or "".
func RepoOf(q string) string {
	m := repoFilterRe.FindStringSubmatch(q)
	if m == nil {
		return ""
	}
	return strings.ReplaceAll(m[1], `\`, "")
}

// Mistake classifies a wrong prediction against the gold query. It returns
// the first category that applies, in order of how badly it hurts.
func Mistake(pred, gold string, knownRepos map[string]bool) string {
	switch {
	case strings.TrimSpace(pred) == "":
		return "empty"
	case Valid(pred) != nil:
		if strings.Contains(pred, `"`) {
			return "invalid: regex/escaping"
		}
		return "invalid: syntax"
	}
	pr, gr := RepoOf(pred), RepoOf(gold)
	switch {
	case pr != "" && !knownRepos[pr]:
		return "invented repo name"
	case gr != "" && pr == "":
		return "dropped repo filter"
	case gr != pr:
		return "wrong repo"
	}
	pf, gf := Filters(pred), Filters(gold)
	for _, f := range []string{"-file", "case", "lang", "type", "file", "sym", "or"} {
		if gf[f] && !pf[f] {
			return "missing " + f + " filter"
		}
	}
	for _, f := range []string{"-file", "case", "lang", "type", "file", "sym"} {
		if pf[f] && !gf[f] {
			return "extra " + f + " filter"
		}
	}
	if gf["regex"] && pf["regex"] {
		return "regex differs"
	}
	return "different terms or values"
}
