package qlang

import (
	_ "embed"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

//go:embed grammar.gbnf
var baseGrammar string

var reponameRule = regexp.MustCompile(`(?m)^reponame ::= .*$`)

// Grammar returns the GBNF grammar for llama-server. With repo names, the
// repo: filter can only name one of them; with none, any name is allowed.
func Grammar(repos []string) string {
	if len(repos) == 0 {
		return baseGrammar
	}
	names := append([]string(nil), repos...)
	sort.Strings(names)
	alts := make([]string, len(names))
	for i, n := range names {
		alts[i] = fmt.Sprintf("%q", n)
	}
	return reponameRule.ReplaceAllLiteralString(baseGrammar, "reponame ::= "+strings.Join(alts, " | "))
}
