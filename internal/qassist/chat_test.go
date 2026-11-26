package qassist

import (
	"context"
	"os"
	"testing"

	"github.com/rishi-sangare/sleuth/internal/qlang"
)

// TestGrammarLoadsInLlamaServer sends the real grammar to a running
// llama-server. Week 6's grammar passed every Go test and still failed to
// load here, so this is the test that counts. It runs only when
// SLEUTH_QMODEL_URL is set (e.g. http://localhost:6073).
func TestGrammarLoadsInLlamaServer(t *testing.T) {
	url := os.Getenv("SLEUTH_QMODEL_URL")
	if url == "" {
		t.Skip("SLEUTH_QMODEL_URL not set")
	}
	c := &Chat{BaseURL: url, Model: "qmodel", Logprobs: true,
		System:  "Translate the request into one Zoekt query. Reply with the query only.",
		Grammar: qlang.Grammar([]string{"cobra", "etcd"})}
	a, err := c.Translate(context.Background(), "where is Execute defined in cobra")
	if err != nil {
		t.Fatal(err)
	}
	if err := qlang.Valid(a.Query); err != nil {
		t.Errorf("grammar-constrained output %q does not parse: %v", a.Query, err)
	}
	if !a.HasLogprobs {
		t.Error("no logprobs returned")
	}
	t.Logf("%q (min logprob %.3f)", a.Query, a.MinLogprob)
}
