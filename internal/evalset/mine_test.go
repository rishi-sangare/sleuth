package evalset

import "testing"

func TestExcluded(t *testing.T) {
	cases := map[string]string{
		"command.go":                             "",
		"pkg/kubelet/kubelet.go":                 "",
		"src/router/trie.ts":                     "",
		"command_test.go":                        "test",
		"src/foo.test.ts":                        "test",
		"test/e2e/storage/foo.go":                "test",
		"pkg/apis/core/zz_generated.deepcopy.go": "generated",
		"api/v1/rpc.pb.go":                       "generated",
		"vendor/github.com/x/y.go":               "vendored",
		"go.mod":                                 "not source (.mod)",
		"README.md":                              "not source (.md)",
		"src/types.d.ts":                         "type declarations",
	}
	for p, want := range cases {
		if got := excluded(p, "MODIFIED"); got != want {
			t.Errorf("excluded(%q) = %q, want %q", p, got, want)
		}
	}
	if excluded("main.go", "DELETED") != "deleted" {
		t.Error("deleted files must be excluded")
	}
}

func TestMentionsGold(t *testing.T) {
	gold := []string{"pkg/kubelet/kubelet.go"}
	if !mentionsGold("crash in kubelet.go line 40", gold) {
		t.Error("file name mention should count")
	}
	if mentionsGold("the kubelet crashes on start", gold) {
		t.Error("component name alone is not a leak")
	}
}

func TestCleanBody(t *testing.T) {
	got := cleanBody("<!-- template: please fill -->\nreal text")
	if got != "real text" {
		t.Errorf("got %q", got)
	}
}
