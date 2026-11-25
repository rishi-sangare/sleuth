package eval

import (
	"math"
	"strings"
	"testing"
)

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestScore(t *testing.T) {
	gold := []string{"a.go", "b.go"}
	cases := []struct {
		name   string
		ranked []string
		want   Scores
	}{
		{"perfect", []string{"a.go", "b.go"}, Scores{AccAt1: 0, AccAt5: 1, AccAt10: 1, AnyAt5: 1, RecallAt5: 1, RecallAt10: 1, RR: 1}},
		{"one of two", []string{"x.go", "a.go"}, Scores{AnyAt5: 1, RecallAt5: 0.5, RecallAt10: 0.5, RR: 0.5}},
		{"second at rank 6", []string{"a.go", "1", "2", "3", "4", "b.go"}, Scores{AccAt10: 1, AnyAt5: 1, RecallAt5: 0.5, RecallAt10: 1, RR: 1}},
		{"nothing", nil, Scores{}},
		{"duplicates ignored", []string{"x.go", "x.go", "a.go"}, Scores{AnyAt5: 1, RecallAt5: 0.5, RecallAt10: 0.5, RR: 0.5}},
	}
	for _, c := range cases {
		got := Score(c.ranked, gold)
		for _, m := range Metrics {
			if !near(got.Get(m), c.want.Get(m)) {
				t.Errorf("%s: %s = %v, want %v", c.name, m, got.Get(m), c.want.Get(m))
			}
		}
	}
	if s := Score([]string{"a.go"}, []string{"a.go"}); s.AccAt1 != 1 || s.AccAt5 != 1 {
		t.Errorf("single gold at rank 1: %+v", s)
	}
}

func TestBootstrapByRepo(t *testing.T) {
	// One repo always right, one always wrong: the mean is 0.5 and the
	// interval must be wide because there are only two clusters.
	v := map[string][]float64{"a": {1, 1, 1, 1}, "b": {0, 0, 0, 0}}
	iv := Bootstrap(v, 2000, 1)
	if !near(iv.Mean, 0.5) || iv.Lo > 0.01 || iv.Hi < 0.99 {
		t.Fatalf("interval = %+v", iv)
	}
}

func TestKeywords(t *testing.T) {
	text := "`kubectl apply --server-side` drops fields\n\nWhen calling ApplyPatch on a CRD the managedFields are lost. See pkg/apply.go and https://example.com/x.\n```\ngoroutine 1 [running]: panic panic panic\n```"
	got := Keywords(text, 8)
	want := map[string]bool{"ApplyPatch": true, "managedFields": true, "pkg/apply.go": false}
	has := map[string]bool{}
	for _, k := range got {
		has[k] = true
	}
	for k, w := range want {
		if w && !has[k] {
			t.Errorf("missing %q in %v", k, got)
		}
	}
	if has["panic"] {
		t.Errorf("words from code blocks should be skipped: %v", got)
	}
	if has["https://example.com/x"] {
		t.Errorf("urls should be dropped: %v", got)
	}
}

func TestKeywordsAreSafeForZoekt(t *testing.T) {
	for _, k := range Keywords("use `--server-side` and \"quoted\" and `foo(bar)` then x-y", 10) {
		if strings.ContainsAny(k, `"'()- `) {
			t.Errorf("unsafe keyword %q", k)
		}
	}
}
