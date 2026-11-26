package qassist

import (
	"context"
	"math"

	"github.com/rishi-sangare/sleuth/internal/qlang"
	"github.com/rishi-sangare/sleuth/internal/telemetry"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// Policy decides when the small model's answer is not good enough to serve.
// The thresholds are a product decision (cost and latency vs accuracy);
// notes/week-07.md has the curve they were picked from.
type Policy struct {
	// Escalate when the lowest token logprob is below this. -Inf disables it.
	MinLogprob float64
	// Escalate when the query parses but finds no files.
	OnNoResults bool
}

// DefaultPolicy is the starting point picked on the validation split.
var DefaultPolicy = Policy{MinLogprob: -1.0, OnNoResults: true}

// NoConfidence turns the logprob check off (validity and results only).
var NoConfidence = Policy{MinLogprob: math.Inf(-1), OnNoResults: true}

// Escalation reasons, also used as metric labels.
const (
	KeptSmall     = ""
	ReasonError   = "error"
	ReasonInvalid = "invalid"
	ReasonUnsure  = "low_confidence"
	ReasonNoFiles = "no_results"
)

// Decide returns why the small model's answer should be escalated, or
// KeptSmall. files < 0 means the query wasn't run.
func (p Policy) Decide(a Answer, err error, files int) string {
	switch {
	case err != nil:
		return ReasonError
	case qlang.Valid(a.Query) != nil:
		return ReasonInvalid
	case a.HasLogprobs && a.MinLogprob < p.MinLogprob:
		return ReasonUnsure
	case p.OnNoResults && files == 0:
		return ReasonNoFiles
	}
	return KeptSmall
}

// SearchFunc runs a query and returns how many files it matched.
type SearchFunc func(ctx context.Context, q string) (int, error)

// Cascade serves the small model and falls back to the big one.
type Cascade struct {
	Small, Big Translator
	Policy     Policy
	Search     SearchFunc
}

// Result is what the cascade served and how it got there.
type Result struct {
	Answer    Answer  `json:"answer"` // what was served
	Small     *Answer `json:"small,omitempty"`
	Escalated bool    `json:"escalated"`
	Reason    string  `json:"reason,omitempty"`
	Files     int     `json:"files"` // files the served query matched (-1: not run)
	Ms        float64 `json:"ms"`
}

func (c *Cascade) Name() string { return c.Small.Name() + ">" + c.Big.Name() }

func (c *Cascade) count(ctx context.Context, q string) int {
	if c.Search == nil || qlang.Valid(q) != nil {
		return -1
	}
	ctx, span := telemetry.Tracer().Start(ctx, "zoekt.search", trace.WithAttributes(attribute.String("sleuth.query", q)))
	defer span.End()
	n, err := c.Search(ctx, q)
	span.SetAttributes(attribute.Int("sleuth.files", n))
	if err != nil {
		return -1
	}
	return n
}

func (c *Cascade) Translate(ctx context.Context, text string) (r Result, err error) {
	ctx, span := telemetry.Tracer().Start(ctx, "qassist.cascade")
	defer func() {
		span.SetAttributes(attribute.Bool("sleuth.escalated", r.Escalated),
			attribute.String("sleuth.escalation_reason", r.Reason),
			attribute.String("sleuth.served_model", r.Answer.Model),
			attribute.Int("sleuth.files", r.Files))
		if err != nil {
			span.RecordError(err)
		}
		span.End()
	}()
	return c.translate(ctx, text)
}

func (c *Cascade) translate(ctx context.Context, text string) (Result, error) {
	small, err := c.Small.Translate(ctx, text)
	files := -1
	if err == nil && qlang.Valid(small.Query) == nil {
		files = c.count(ctx, small.Query)
	}
	reason := c.Policy.Decide(small, err, files)
	r := Result{Answer: small, Small: &small, Files: files, Ms: small.Ms}
	if reason == KeptSmall {
		return r, nil
	}
	r.Escalated, r.Reason = true, reason
	big, berr := c.Big.Translate(ctx, text)
	r.Ms += big.Ms
	if berr != nil {
		// The big model failed too: serve the small answer if it is at
		// least valid, rather than nothing.
		if err == nil && reason != ReasonInvalid {
			return r, nil
		}
		return r, berr
	}
	r.Answer = big
	r.Files = c.count(ctx, big.Query)
	return r, nil
}
