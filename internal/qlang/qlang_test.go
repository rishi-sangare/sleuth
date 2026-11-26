package qlang

import (
	"strings"
	"testing"
)

func TestValid(t *testing.T) {
	ok := []string{
		`sym:ExecuteC repo:^cobra$`,
		`lang:go "context deadline exceeded" -file:_test\.go$`,
		`(retry or backoff) repo:grpc-go file:balancer/`,
		`"func \\(c \\*Command\\) Execute"`,
		`type:file kubectl case:yes`,
	}
	for _, q := range ok {
		if err := Valid(q); err != nil {
			t.Errorf("Valid(%q) = %v", q, err)
		}
	}
	bad := []string{`"func (c"`, `case:maybe foo`, `(unclosed`, `-`}
	for _, q := range bad {
		if Valid(q) == nil {
			t.Errorf("Valid(%q) = nil, want an error", q)
		}
	}
}

func TestNormalize(t *testing.T) {
	cases := [][2]string{
		{`repo:cobra  sym:Execute`, `repo:cobra sym:Execute`},
		{`sym:Execute repo:cobra`, `repo:cobra sym:Execute`},
		{`"a b" repo:x`, `"a b" repo:x`},
		{`repo:x "a b"`, `"a b" repo:x`},
		{`b or a`, `b or a`}, // top-level OR: order kept
		{`(b or a) repo:x`, `(b or a) repo:x`},
	}
	for _, c := range cases {
		if got := Normalize(c[0]); got != c[1] {
			t.Errorf("Normalize(%q) = %q, want %q", c[0], got, c[1])
		}
	}
	if Normalize(`sym:A repo:b`) != Normalize(`repo:b   sym:A`) {
		t.Error("reordered queries should normalize equal")
	}
}

func TestMistake(t *testing.T) {
	repos := map[string]bool{"cobra": true, "caddy": true}
	cases := []struct{ pred, gold, want string }{
		{`"func (c"`, `sym:X`, "invalid: regex/escaping"},
		{`sym:X repo:^cobraa$`, `sym:X repo:^cobra$`, "invented repo name"},
		{`sym:X`, `sym:X repo:^cobra$`, "dropped repo filter"},
		{`sym:X repo:^caddy$`, `sym:X repo:^cobra$`, "wrong repo"},
		{`X repo:^cobra$`, `X repo:^cobra$ -file:_test\.go$`, "missing -file filter"},
		{`X repo:^cobra$`, `sym:X repo:^cobra$`, "missing sym filter"},
		{`sym:Y repo:^cobra$`, `sym:X repo:^cobra$`, "different terms or values"},
	}
	for _, c := range cases {
		if got := Mistake(c.pred, c.gold, repos); got != c.want {
			t.Errorf("Mistake(%q, %q) = %q, want %q", c.pred, c.gold, got, c.want)
		}
	}
}

func TestGrammarRepoList(t *testing.T) {
	g := Grammar([]string{"cobra", "etcd"})
	if !strings.Contains(g, `reponame ::= "cobra" | "etcd"`) {
		t.Errorf("repo rule not replaced:\n%s", g)
	}
	if Grammar(nil) != baseGrammar {
		t.Error("no repos should keep the open rule")
	}
}
