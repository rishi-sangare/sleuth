package llm

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

// Anthropic is the Claude provider (Messages API, beta namespace for
// server-side fallbacks). Credentials come from the environment
// (ANTHROPIC_API_KEY or an `ant auth login` profile).
type Anthropic struct {
	Client    anthropic.Client
	Model     string // e.g. "claude-opus-5-5"
	Effort    string // low | medium | high | xhigh | max
	MaxTokens int64
}

// NewAnthropic builds a provider with sensible defaults.
func NewAnthropic(model, effort string, opts ...option.RequestOption) *Anthropic {
	if model == "" {
		model = "claude-opus-5-5"
	}
	if effort == "" {
		// Opus 5.5 defaults to medium; set it explicitly so runs are comparable.
		effort = "medium"
	}
	return &Anthropic{Client: anthropic.NewClient(opts...), Model: model, Effort: effort, MaxTokens: 16000}
}

func (a *Anthropic) Name() string { return "anthropic:" + a.Model }

// Prices in USD per million tokens (first-party API, Nov 2026).
// Cache writes are billed at 1.25x input; cache reads as listed. The Haiku
// cache-read price is an estimate (10% of input), not a published figure.
var prices = map[string]struct{ in, out, cacheRead float64 }{
	"claude-opus-5-5":   {4, 20, 0.20},
	"claude-opus-5":     {5, 25, 0.50},
	"claude-sonnet-5-5": {2, 10, 0.10},
	"claude-haiku-5-5":  {0.10, 0.50, 0.01},
}

func (a *Anthropic) Price(model string, u Usage) float64 {
	p, ok := prices[model]
	if !ok {
		p = prices[a.Model]
	}
	return (float64(u.InputTokens)*p.in +
		float64(u.CacheWriteTokens)*p.in*1.25 +
		float64(u.CacheReadTokens)*p.cacheRead +
		float64(u.OutputTokens)*p.out) / 1e6
}

func (a *Anthropic) Start(system string, tools []Tool) Session {
	params := make([]anthropic.BetaToolUnionParam, 0, len(tools))
	for i, t := range tools {
		tp := &anthropic.BetaToolParam{
			Name:        t.Name,
			Description: anthropic.String(t.Description),
			InputSchema: anthropic.BetaToolInputSchemaParam{
				Properties: t.Schema["properties"],
				Required:   toStrings(t.Schema["required"]),
			},
		}
		if i == len(tools)-1 {
			// Cache the tool list + system prompt: identical on every call.
			tp.CacheControl = anthropic.NewBetaCacheControlEphemeralParam()
		}
		params = append(params, anthropic.BetaToolUnionParam{OfTool: tp})
	}
	return &anthropicSession{p: a, system: system, tools: params}
}

func toStrings(v any) []string {
	switch x := v.(type) {
	case []string:
		return x
	case []any:
		out := make([]string, 0, len(x))
		for _, s := range x {
			out = append(out, fmt.Sprint(s))
		}
		return out
	}
	return nil
}

type anthropicSession struct {
	p        *Anthropic
	system   string
	tools    []anthropic.BetaToolUnionParam
	messages []anthropic.BetaMessageParam
}

func (s *anthropicSession) SendUser(ctx context.Context, text string) (Turn, error) {
	s.messages = append(s.messages, anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock(text)))
	return s.call(ctx)
}

func (s *anthropicSession) SendToolResults(ctx context.Context, results []ToolResult, note string) (Turn, error) {
	blocks := make([]anthropic.BetaContentBlockParamUnion, 0, len(results)+1)
	for _, r := range results {
		blocks = append(blocks, anthropic.NewBetaToolResultBlock(r.CallID, r.Content, r.IsError))
	}
	if note != "" {
		// A text block after the tool results is how the harness talks to
		// the model mid-loop without editing earlier history.
		blocks = append(blocks, anthropic.NewBetaTextBlock(note))
	}
	s.messages = append(s.messages, anthropic.NewBetaUserMessage(blocks...))
	return s.call(ctx)
}

func (s *anthropicSession) call(ctx context.Context) (Turn, error) {
	resp, err := s.p.Client.Beta.Messages.New(ctx, anthropic.BetaMessageNewParams{
		Model:     s.p.Model,
		MaxTokens: s.p.MaxTokens,
		System: []anthropic.BetaTextBlockParam{{
			Text:         s.system,
			CacheControl: anthropic.NewBetaCacheControlEphemeralParam(),
		}},
		Tools:        s.tools,
		Messages:     s.messages,
		OutputConfig: anthropic.BetaOutputConfigParam{Effort: anthropic.BetaOutputConfigEffort(s.p.Effort)},
		// If a safety classifier declines, let the API re-serve the request
		// on a fallback model instead of the run just stopping.
		Fallbacks: anthropic.BetaFallbacksParamOfDefault(),
		Betas:     []anthropic.AnthropicBeta{anthropic.AnthropicBetaServerSideFallback2026_07_01},
		// Cache the growing conversation too (auto-placed breakpoint).
		CacheControl: anthropic.NewBetaCacheControlEphemeralParam(),
	})
	if err != nil {
		var apiErr *anthropic.Error
		if errors.As(err, &apiErr) {
			return Turn{}, fmt.Errorf("claude API %d: %w", apiErr.StatusCode, err)
		}
		return Turn{}, err
	}
	// Append the full response (thinking blocks included, unchanged) before
	// anything else, so the next request replays history exactly.
	s.messages = append(s.messages, resp.ToParam())

	t := Turn{
		Model: string(resp.Model),
		Usage: Usage{
			InputTokens:      resp.Usage.InputTokens,
			OutputTokens:     resp.Usage.OutputTokens,
			CacheReadTokens:  resp.Usage.CacheReadInputTokens,
			CacheWriteTokens: resp.Usage.CacheCreationInputTokens,
		},
	}
	var text []string
	for _, block := range resp.Content {
		switch b := block.AsAny().(type) {
		case anthropic.BetaTextBlock:
			text = append(text, b.Text)
		case anthropic.BetaToolUseBlock:
			t.ToolCalls = append(t.ToolCalls, ToolCall{ID: b.ID, Name: b.Name, Input: []byte(b.JSON.Input.Raw())})
		}
	}
	t.Text = strings.Join(text, "\n")
	switch resp.StopReason {
	case anthropic.BetaStopReasonEndTurn:
		t.Stop = StopEndTurn
	case anthropic.BetaStopReasonToolUse:
		t.Stop = StopToolUse
	case anthropic.BetaStopReasonMaxTokens:
		t.Stop = StopMaxTokens
	case anthropic.BetaStopReasonRefusal:
		t.Stop = StopRefusal
	default:
		t.Stop = StopOther
	}
	return t, nil
}
