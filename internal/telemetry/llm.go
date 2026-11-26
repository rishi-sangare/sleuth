package telemetry

import (
	"context"
	"strings"

	"github.com/rishi-sangare/sleuth/internal/llm"
)

// WrapProvider makes every model call of an agent run a GenAI span with
// token counts, without the agent loop knowing about telemetry.
func WrapProvider(p llm.Provider) llm.Provider { return &provider{p} }

type provider struct{ llm.Provider }

func (p *provider) Start(system string, tools []llm.Tool) llm.Session {
	return &session{inner: p.Provider.Start(system, tools), p: p.Provider}
}

type session struct {
	inner llm.Session
	p     llm.Provider
}

func (s *session) names() (provider, model string) {
	name := s.p.Name() // e.g. "anthropic:claude-opus-5-5"
	if i := strings.Index(name, ":"); i > 0 {
		return name[:i], name[i+1:]
	}
	return name, name
}

func (s *session) call(ctx context.Context, f func(context.Context) (llm.Turn, error)) (llm.Turn, error) {
	prov, model := s.names()
	ctx, end := ModelCall(ctx, "chat", prov, model)
	t, err := f(ctx)
	end(t.Model, int(t.Usage.InputTokens+t.Usage.CacheReadTokens+t.Usage.CacheWriteTokens), int(t.Usage.OutputTokens), err)
	return t, err
}

func (s *session) SendUser(ctx context.Context, text string) (llm.Turn, error) {
	return s.call(ctx, func(ctx context.Context) (llm.Turn, error) { return s.inner.SendUser(ctx, text) })
}

func (s *session) SendToolResults(ctx context.Context, results []llm.ToolResult, note string) (llm.Turn, error) {
	return s.call(ctx, func(ctx context.Context) (llm.Turn, error) { return s.inner.SendToolResults(ctx, results, note) })
}
