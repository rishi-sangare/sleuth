// Package qassist turns a plain-English request into a Zoekt query: the
// query model from week 6, served.
//
//   - Chat is a client for any OpenAI-compatible chat server: llama-server
//     for the 1.5B model (with the GBNF grammar and token logprobs) and
//     mlx_lm.server for the big local model.
//   - Claude uses the agent's llm.Provider, so the big model can be Claude
//     when ANTHROPIC_API_KEY is set.
//   - Cascade tries the small model first and escalates to the big one when
//     the answer is invalid, unsure, or finds nothing.
package qassist

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"
)

// Answer is one translation.
type Answer struct {
	Query string `json:"query"`
	Model string `json:"model"`
	// Logprobs of the generated tokens, when the server returns them. The
	// cascade's confidence signal is the lowest one: a single unsure token
	// (a repo name, a filter) is what makes a query wrong.
	MinLogprob  float64 `json:"min_logprob"`
	MeanLogprob float64 `json:"mean_logprob"`
	HasLogprobs bool    `json:"has_logprobs"`
	InTokens    int     `json:"in_tokens"`
	OutTokens   int     `json:"out_tokens"`
	Ms          float64 `json:"ms"`
}

// Translator is one model behind the query assist.
type Translator interface {
	Name() string
	Translate(ctx context.Context, text string) (Answer, error)
}

// Shot is a worked example for few-shot prompting.
type Shot struct{ Request, Query string }

// firstLine keeps the first non-empty line and strips code fences, so a chatty
// model's "Here is the query: ..." on a second line doesn't leak through.
func firstLine(s string) string {
	for _, l := range strings.Split(s, "\n") {
		l = strings.TrimSpace(strings.Trim(strings.TrimSpace(l), "`"))
		if l != "" {
			return l
		}
	}
	return ""
}

func logprobStats(lps []float64) (minLP, mean float64) {
	if len(lps) == 0 {
		return 0, 0
	}
	minLP = math.Inf(1)
	sum := 0.0
	for _, lp := range lps {
		sum += lp
		minLP = math.Min(minLP, lp)
	}
	return minLP, sum / float64(len(lps))
}

func since(t time.Time) float64 { return float64(time.Since(t).Microseconds()) / 1000 }

// ErrEmpty is returned when the model produced no query.
var ErrEmpty = fmt.Errorf("model returned an empty query")
