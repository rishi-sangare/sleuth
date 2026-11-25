// Package agent is Sleuth's research loop: the model calls tools, the
// harness runs them, and the loop ends with an answer whose citations have
// been checked against what the agent actually read.
//
// It is hand-written on purpose (no agent framework) so every control is
// visible:
//   - budgets on steps, dollars and wall-clock time, with a warning before
//     each runs out and a forced "answer now" when it does
//   - a thrash guard that refuses an exact repeat of an earlier tool call
//   - per-tool timeouts and output caps (in package tools)
//   - an evidence ledger of every line shown to the model, and a citation
//     check with one repair round before the answer is accepted
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/rishi-sangare/sleuth/internal/files"
	"github.com/rishi-sangare/sleuth/internal/llm"
	"github.com/rishi-sangare/sleuth/internal/tools"
)

// Budget limits one run.
type Budget struct {
	MaxSteps   int           // model calls
	MaxCostUSD float64       // estimated from token usage
	MaxWall    time.Duration // whole run
}

// DefaultBudget is roughly what Deep Search allows (about 4 minutes).
var DefaultBudget = Budget{MaxSteps: 25, MaxCostUSD: 0.50, MaxWall: 4 * time.Minute}

// warnAt is the fraction of a budget at which the model is told to wrap up.
const warnAt = 0.8

// Outcome says how a run ended.
type Outcome string

const (
	Answered    Outcome = "answered"     // final answer, all citations verified
	AnsweredBad Outcome = "answered_bad" // final answer, some citations failed the check
	OutOfSteps  Outcome = "budget_steps"
	OutOfMoney  Outcome = "budget_cost"
	OutOfTime   Outcome = "budget_time"
	Refused     Outcome = "refused"
	Failed      Outcome = "error"
)

// Event is streamed to the caller as the run progresses.
type Event struct {
	Kind     string // "model", "tool", "note", "final"
	Step     int
	Text     string
	Tool     string
	Input    json.RawMessage
	IsError  bool
	Duration time.Duration
	CostUSD  float64 // running total
}

// StepRecord is one row of the run trace (stored in Postgres by the caller).
type StepRecord struct {
	Step     int             `json:"step"`
	Kind     string          `json:"kind"` // model | tool
	Tool     string          `json:"tool,omitempty"`
	Input    json.RawMessage `json:"input,omitempty"`
	Output   string          `json:"output,omitempty"`
	IsError  bool            `json:"is_error,omitempty"`
	Duration time.Duration   `json:"duration"`
	Usage    llm.Usage       `json:"usage"`
	Model    string          `json:"model,omitempty"`
}

// Result is the outcome of one run.
type Result struct {
	Question  string        `json:"question"`
	Answer    string        `json:"answer"`
	Outcome   Outcome       `json:"outcome"`
	Citations []Citation    `json:"citations"`
	Steps     int           `json:"steps"`
	ToolCalls int           `json:"tool_calls"`
	Usage     llm.Usage     `json:"usage"`
	CostUSD   float64       `json:"cost_usd"`
	Duration  time.Duration `json:"duration"`
	Repaired  bool          `json:"repaired"` // a citation repair round ran
	Error     string        `json:"error,omitempty"`
	Trace     []StepRecord  `json:"trace"`
	FilesSeen int           `json:"files_seen"`
}

// Agent holds everything a run needs.
type Agent struct {
	Provider llm.Provider
	Tools    []tools.Tool
	Files    *files.Store
	Repos    []RepoInfo
	Budget   Budget
	OnEvent  func(Event) // optional
}

// RepoInfo describes one repo in the system prompt.
type RepoInfo struct{ Name, Tag, Note string }

type run struct {
	a      *Agent
	res    *Result
	ledger *Ledger
	seen   map[string]int // tool call fingerprint -> step first seen
	start  time.Time
	byName map[string]tools.Tool
}

// Run answers one question.
func (a *Agent) Run(ctx context.Context, question string) *Result {
	if a.Budget == (Budget{}) {
		a.Budget = DefaultBudget
	}
	r := &run{
		a: a, res: &Result{Question: question}, ledger: NewLedger(),
		seen: map[string]int{}, start: time.Now(), byName: map[string]tools.Tool{},
	}
	defs := make([]llm.Tool, 0, len(a.Tools))
	for _, t := range a.Tools {
		defs = append(defs, t.Def)
		r.byName[t.Def.Name] = t
	}
	// The wall-clock budget is also a hard context deadline, so a slow tool
	// or API call can't overrun it. A little grace lets the final answer land.
	ctx, cancel := context.WithTimeout(ctx, a.Budget.MaxWall+30*time.Second)
	defer cancel()

	r.loop(ctx, a.Provider.Start(SystemPrompt(a.Repos), defs), question)
	r.res.Duration = time.Since(r.start)
	r.res.FilesSeen = r.ledger.Files()
	return r.res
}

func (r *run) emit(e Event) {
	e.CostUSD = r.res.CostUSD
	if r.a.OnEvent != nil {
		r.a.OnEvent(e)
	}
}

// account adds a model turn's usage and records it in the trace.
func (r *run) account(t llm.Turn, d time.Duration) {
	r.res.Steps++
	r.res.Usage = r.res.Usage.Add(t.Usage)
	r.res.CostUSD += r.a.Provider.Price(t.Model, t.Usage)
	r.res.Trace = append(r.res.Trace, StepRecord{Step: r.res.Steps, Kind: "model", Output: t.Text,
		Duration: d, Usage: t.Usage, Model: t.Model})
	if t.Text != "" || len(t.ToolCalls) > 0 {
		r.emit(Event{Kind: "model", Step: r.res.Steps, Text: t.Text, Duration: d})
	}
}

// overBudget returns which budget is exhausted, or "".
func (r *run) overBudget() Outcome {
	b := r.a.Budget
	switch {
	case r.res.Steps >= b.MaxSteps:
		return OutOfSteps
	case r.res.CostUSD >= b.MaxCostUSD:
		return OutOfMoney
	case time.Since(r.start) >= b.MaxWall:
		return OutOfTime
	}
	return ""
}

// budgetNote warns the model once any budget passes warnAt.
func (r *run) budgetNote() string {
	b := r.a.Budget
	stepFrac := float64(r.res.Steps) / float64(b.MaxSteps)
	costFrac := r.res.CostUSD / b.MaxCostUSD
	timeFrac := float64(time.Since(r.start)) / float64(b.MaxWall)
	if max(stepFrac, costFrac, timeFrac) < warnAt {
		return ""
	}
	return fmt.Sprintf("[harness] Budget check: %d of %d steps, $%.2f of $%.2f, %s of %s used. "+
		"Finish soon: answer with what you have verified and say what you could not check.",
		r.res.Steps, b.MaxSteps, r.res.CostUSD, b.MaxCostUSD,
		time.Since(r.start).Round(time.Second), b.MaxWall)
}

func (r *run) loop(ctx context.Context, s llm.Session, question string) {
	t0 := time.Now()
	turn, err := s.SendUser(ctx, question)
	if err != nil {
		r.fail(err)
		return
	}
	r.account(turn, time.Since(t0))
	forcedFinal := false

	for {
		switch {
		case turn.Stop == llm.StopRefusal:
			r.res.Outcome, r.res.Answer = Refused, turn.Text
			return
		case len(turn.ToolCalls) == 0:
			r.finish(ctx, s, turn.Text)
			return
		case forcedFinal:
			// We told it to answer and it asked for more tools anyway.
			r.res.Outcome = r.overBudget()
			if r.res.Outcome == "" {
				r.res.Outcome = OutOfSteps
			}
			r.res.Answer = turn.Text
			r.res.Citations = CheckCitations(turn.Text, r.repoSet(), r.a.Files, r.ledger)
			return
		}

		results := r.runTools(ctx, turn.ToolCalls)
		note := r.budgetNote()
		if over := r.overBudget(); over != "" {
			note = fmt.Sprintf("[harness] Budget exhausted (%s). Do not call more tools. "+
				"Write your final answer now from what you have verified, and say what you could not check.", over)
			forcedFinal = true
			r.emit(Event{Kind: "note", Text: note})
		}
		t0 = time.Now()
		turn, err = s.SendToolResults(ctx, results, note)
		if err != nil {
			r.fail(err)
			return
		}
		r.account(turn, time.Since(t0))
	}
}

// runTools executes one turn's tool calls concurrently and returns results in
// the original order.
func (r *run) runTools(ctx context.Context, calls []llm.ToolCall) []llm.ToolResult {
	results := make([]llm.ToolResult, len(calls))
	records := make([]StepRecord, len(calls))
	var wg sync.WaitGroup
	for i, c := range calls {
		r.res.ToolCalls++
		fp := c.Name + " " + canonical(c.Input)
		if first, dup := r.seen[fp]; dup {
			// Thrash guard: an identical call returns the identical result,
			// so refuse it and say where the earlier result is.
			msg := fmt.Sprintf("You already made this exact call at step %d and its result is above. "+
				"Use that result or try a different query/position.", first)
			results[i] = llm.ToolResult{CallID: c.ID, Content: msg, IsError: true}
			records[i] = StepRecord{Step: r.res.Steps, Kind: "tool", Tool: c.Name, Input: c.Input, Output: msg, IsError: true}
			r.emit(Event{Kind: "tool", Step: r.res.Steps, Tool: c.Name, Input: c.Input, Text: "refused: repeat of step " + fmt.Sprint(first), IsError: true})
			continue
		}
		r.seen[fp] = r.res.Steps

		wg.Add(1)
		go func(i int, c llm.ToolCall) {
			defer wg.Done()
			start := time.Now()
			out, spans, isErr := r.runOne(ctx, c)
			d := time.Since(start)
			results[i] = llm.ToolResult{CallID: c.ID, Content: out, IsError: isErr}
			records[i] = StepRecord{Step: r.res.Steps, Kind: "tool", Tool: c.Name, Input: c.Input,
				Output: out, IsError: isErr, Duration: d}
			if !isErr {
				r.ledgerAdd(spans)
			}
			r.emit(Event{Kind: "tool", Step: r.res.Steps, Tool: c.Name, Input: c.Input,
				Text: summary(out), IsError: isErr, Duration: d})
		}(i, c)
	}
	wg.Wait()
	r.res.Trace = append(r.res.Trace, records...)
	return results
}

var ledgerMu sync.Mutex

func (r *run) ledgerAdd(spans []tools.Span) {
	ledgerMu.Lock()
	defer ledgerMu.Unlock()
	r.ledger.Add(spans)
}

// runOne runs a single tool with its timeout and turns every failure into a
// message the model can act on.
func (r *run) runOne(ctx context.Context, c llm.ToolCall) (string, []tools.Span, bool) {
	t, ok := r.byName[c.Name]
	if !ok {
		return fmt.Sprintf("Unknown tool %q. Available: %s.", c.Name, strings.Join(r.toolNames(), ", ")), nil, true
	}
	tctx, cancel := context.WithTimeout(ctx, t.Timeout)
	defer cancel()
	res, err := t.Run(tctx, c.Input)
	switch {
	case err == nil:
		return res.Text, res.Spans, false
	case errors.Is(err, tools.ErrBadInput):
		return "Invalid input: " + err.Error(), nil, true
	case errors.Is(tctx.Err(), context.DeadlineExceeded):
		return fmt.Sprintf("Tool timed out after %s. Try a narrower request.", t.Timeout), nil, true
	default:
		return "Tool failed: " + err.Error() + ". This is a backend error, not an empty result.", nil, true
	}
}

// finish checks citations and runs at most one repair round.
func (r *run) finish(ctx context.Context, s llm.Session, answer string) {
	cites := CheckCitations(answer, r.repoSet(), r.a.Files, r.ledger)
	bad := Bad(cites)
	if len(bad) > 0 && r.overBudget() == "" {
		r.res.Repaired = true
		var b strings.Builder
		b.WriteString("[harness] Some citations in your answer failed the check:\n")
		for _, c := range bad {
			fmt.Fprintf(&b, "- %s: %s\n", c.Raw, c.Reason)
		}
		b.WriteString("Fix them: read the lines you mean to cite (you may use tools), or remove the claim. " +
			"Then give the complete final answer again.")
		r.emit(Event{Kind: "note", Text: b.String()})
		t0 := time.Now()
		turn, err := s.SendUser(ctx, b.String())
		if err == nil {
			r.account(turn, time.Since(t0))
			// Let it use tools to fix citations, within budget.
			for len(turn.ToolCalls) > 0 && r.overBudget() == "" {
				results := r.runTools(ctx, turn.ToolCalls)
				t0 = time.Now()
				if turn, err = s.SendToolResults(ctx, results, r.budgetNote()); err != nil {
					break
				}
				r.account(turn, time.Since(t0))
			}
			if err == nil && len(turn.ToolCalls) == 0 && strings.TrimSpace(turn.Text) != "" {
				answer = turn.Text
				cites = CheckCitations(answer, r.repoSet(), r.a.Files, r.ledger)
			}
		}
	}
	r.res.Answer = answer
	r.res.Citations = cites
	r.res.Outcome = Answered
	if len(Bad(cites)) > 0 {
		r.res.Outcome = AnsweredBad
	}
	r.emit(Event{Kind: "final", Text: answer})
}

func (r *run) fail(err error) {
	r.res.Outcome = Failed
	r.res.Error = err.Error()
	r.emit(Event{Kind: "note", Text: "error: " + err.Error(), IsError: true})
}

func (r *run) repoSet() map[string]bool {
	m := map[string]bool{}
	for _, x := range r.a.Repos {
		m[x.Name] = true
	}
	return m
}

func (r *run) toolNames() []string {
	var n []string
	for k := range r.byName {
		n = append(n, k)
	}
	sort.Strings(n)
	return n
}

// canonical re-encodes JSON with sorted keys so {"a":1,"b":2} and
// {"b":2,"a":1} count as the same call.
func canonical(raw json.RawMessage) string {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return string(raw)
	}
	b, _ := json.Marshal(v) // encoding/json sorts map keys
	return string(b)
}

func summary(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	if len(line) > 120 {
		line = line[:120] + "…"
	}
	return line
}
