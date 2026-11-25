package retrieve

import (
	"strings"
	"testing"
)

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
