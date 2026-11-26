package qassist

import (
	"context"
	"strings"
	"time"

	"github.com/rishi-sangare/sleuth/internal/llm"
	"github.com/rishi-sangare/sleuth/internal/telemetry"
)

// Claude translates with any llm.Provider (in practice Claude), using the
// same system prompt and few-shot examples as the local big model. No
// grammar and no logprobs: the cascade only escalates *to* it.
type Claude struct {
	Provider llm.Provider
	System   string
	Shots    []Shot
}

func (c *Claude) Name() string { return c.Provider.Name() }

func (c *Claude) Translate(ctx context.Context, text string) (a Answer, err error) {
	ctx, end := telemetry.ModelCall(ctx, "chat", "anthropic", c.Name())
	defer func() { end(a.Model, a.InTokens, a.OutTokens, err) }()
	return c.translate(ctx, text)
}

func (c *Claude) translate(ctx context.Context, text string) (Answer, error) {
	start := time.Now()
	var sb strings.Builder
	for _, s := range c.Shots {
		sb.WriteString("Request: " + s.Request + "\nQuery: " + s.Query + "\n\n")
	}
	sb.WriteString("Request: " + text + "\nQuery:")
	turn, err := c.Provider.Start(c.System, nil).SendUser(ctx, sb.String())
	a := Answer{Model: turn.Model, Ms: since(start),
		InTokens: int(turn.Usage.InputTokens), OutTokens: int(turn.Usage.OutputTokens)}
	if a.Model == "" {
		a.Model = c.Name()
	}
	if err != nil {
		return a, err
	}
	a.Query = firstLine(strings.TrimPrefix(strings.TrimSpace(turn.Text), "Query:"))
	if a.Query == "" {
		return a, ErrEmpty
	}
	return a, nil
}
