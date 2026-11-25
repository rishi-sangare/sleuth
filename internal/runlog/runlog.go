// Package runlog saves agent runs and their step-by-step traces to Postgres.
package runlog

import (
	"context"
	"encoding/json"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rishi-sangare/sleuth/internal/agent"
)

// SaveRun stores a finished run and its full trace. Returns the run id.
func SaveRun(ctx context.Context, db *pgxpool.Pool, provider string, r *agent.Result) (int64, error) {
	cites, _ := json.Marshal(r.Citations)
	tx, err := db.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	var id int64
	err = tx.QueryRow(ctx, `
		INSERT INTO runs (question, provider, outcome, answer, citations, steps, tool_calls,
		  input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, cost_usd,
		  duration_ms, repaired, files_seen, error)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16) RETURNING id`,
		r.Question, provider, string(r.Outcome), r.Answer, cites, r.Steps, r.ToolCalls,
		r.Usage.InputTokens, r.Usage.OutputTokens, r.Usage.CacheReadTokens, r.Usage.CacheWriteTokens,
		r.CostUSD, r.Duration.Milliseconds(), r.Repaired, r.FilesSeen, r.Error).Scan(&id)
	if err != nil {
		return 0, err
	}
	rows := make([][]any, 0, len(r.Trace))
	for i, s := range r.Trace {
		var input any
		if len(s.Input) > 0 && json.Valid(s.Input) {
			input = string(s.Input)
		}
		out := s.Output
		if len(out) > 20000 {
			out = out[:20000]
		}
		rows = append(rows, []any{id, i + 1, s.Step, s.Kind, s.Tool, input, out, s.IsError,
			int(s.Duration.Milliseconds()), s.Model, s.Usage.InputTokens, s.Usage.OutputTokens})
	}
	if _, err := tx.CopyFrom(ctx, pgx.Identifier{"run_steps"},
		[]string{"run_id", "seq", "step", "kind", "tool", "input", "output", "is_error", "duration_ms", "model", "input_tokens", "output_tokens"},
		pgx.CopyFromRows(rows)); err != nil {
		return 0, err
	}
	return id, tx.Commit(ctx)
}
