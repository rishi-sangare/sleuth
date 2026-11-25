// Package llm is the boundary between the agent loop and a model provider.
//
// The loop only sees these small types. Each provider keeps its own native
// conversation history inside a Session, so provider-specific content (for
// Claude: thinking blocks, which must be sent back unchanged) never leaks into
// the loop. This is also what lets a scripted fake model drive the loop in
// tests, and a local model plug in later (week 7).
package llm

import (
	"context"
	"encoding/json"
)

// Tool is a tool definition the model can call.
type Tool struct {
	Name        string
	Description string
	// JSON Schema for the input object: {"type":"object","properties":...,"required":[...]}
	Schema map[string]any
}

// ToolCall is one tool request from the model.
type ToolCall struct {
	ID    string
	Name  string
	Input json.RawMessage
}

// ToolResult answers one ToolCall.
type ToolResult struct {
	CallID  string
	Content string
	IsError bool
}

// Usage is token counts for one model call.
type Usage struct {
	InputTokens      int64
	OutputTokens     int64
	CacheReadTokens  int64
	CacheWriteTokens int64
}

// Add returns the sum of two usages.
func (u Usage) Add(o Usage) Usage {
	return Usage{u.InputTokens + o.InputTokens, u.OutputTokens + o.OutputTokens,
		u.CacheReadTokens + o.CacheReadTokens, u.CacheWriteTokens + o.CacheWriteTokens}
}

// Stop says why the model stopped.
type Stop string

const (
	StopEndTurn   Stop = "end_turn"
	StopToolUse   Stop = "tool_use"
	StopMaxTokens Stop = "max_tokens"
	StopRefusal   Stop = "refusal"
	StopOther     Stop = "other"
)

// Turn is one model response.
type Turn struct {
	Text      string // visible text (empty when it only calls tools)
	ToolCalls []ToolCall
	Stop      Stop
	Usage     Usage
	Model     string // the model that actually answered (may differ after a fallback)
}

// Session is one conversation. Not safe for concurrent use.
type Session interface {
	// SendUser adds a user message and gets the model's next turn.
	SendUser(ctx context.Context, text string) (Turn, error)
	// SendToolResults answers every tool call from the previous turn, in one
	// message (splitting them teaches the model to stop calling in parallel),
	// plus an optional note from the harness (e.g. "budget nearly used").
	SendToolResults(ctx context.Context, results []ToolResult, note string) (Turn, error)
}

// Provider starts sessions.
type Provider interface {
	Name() string
	Start(system string, tools []Tool) Session
	// Price returns USD for a usage, so the loop can enforce a dollar budget.
	Price(model string, u Usage) float64
}
