package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rishi-sangare/sleuth/internal/files"
	"github.com/rishi-sangare/sleuth/internal/llm"
	"github.com/rishi-sangare/sleuth/internal/tools"
)

// ---- scripted fake model -------------------------------------------------

// fake plays back a script of turns and records what the harness sent.
type fake struct {
	turns    []llm.Turn
	i        int
	sent     []string // user texts, tool results and notes, in order
	costEach float64
}

func (f *fake) Name() string                         { return "fake" }
func (f *fake) Price(string, llm.Usage) float64      { return f.costEach }
func (f *fake) Start(string, []llm.Tool) llm.Session { return f }

func (f *fake) next() (llm.Turn, error) {
	if f.i >= len(f.turns) {
		return llm.Turn{}, errors.New("script ran out")
	}
	t := f.turns[f.i]
	f.i++
	if t.Stop == "" {
		t.Stop = llm.StopEndTurn
		if len(t.ToolCalls) > 0 {
			t.Stop = llm.StopToolUse
		}
	}
	return t, nil
}

func (f *fake) SendUser(_ context.Context, text string) (llm.Turn, error) {
	f.sent = append(f.sent, "user: "+text)
	return f.next()
}

func (f *fake) SendToolResults(_ context.Context, rs []llm.ToolResult, note string) (llm.Turn, error) {
	for _, r := range rs {
		f.sent = append(f.sent, fmt.Sprintf("result(%s,err=%v): %s", r.CallID, r.IsError, r.Content))
	}
	if note != "" {
		f.sent = append(f.sent, "note: "+note)
	}
	return f.next()
}

func call(id, name, input string) llm.ToolCall {
	return llm.ToolCall{ID: id, Name: name, Input: json.RawMessage(input)}
}

// ---- fixtures -------------------------------------------------------------

// repoFS makes data/repos/lib/thing.go with 20 lines.
func repoFS(t *testing.T) *files.Store {
	t.Helper()
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, "lib"), 0o755)
	var b strings.Builder
	for i := 1; i <= 20; i++ {
		fmt.Fprintf(&b, "line %d\n", i)
	}
	os.WriteFile(filepath.Join(root, "lib", "thing.go"), []byte(b.String()), 0o644)
	return &files.Store{Root: root}
}

// readTool shows lines of lib/thing.go and records them as seen.
func readTool(fs *files.Store) tools.Tool {
	return tools.Tool{
		Timeout: time.Second,
		Def:     llm.Tool{Name: "read_file"},
		Run: func(_ context.Context, raw json.RawMessage) (tools.Result, error) {
			var in struct {
				Start int `json:"start_line"`
				End   int `json:"end_line"`
			}
			json.Unmarshal(raw, &in)
			ex, err := fs.Read("lib", "thing.go", in.Start, in.End)
			if err != nil {
				return tools.Result{}, err
			}
			return tools.Result{Text: ex.Format(), Spans: []tools.Span{{Repo: "lib", Path: "thing.go", Start: ex.StartLine, End: ex.EndLine}}}, nil
		},
	}
}

func slowTool() tools.Tool {
	return tools.Tool{
		Timeout: 20 * time.Millisecond,
		Def:     llm.Tool{Name: "slow"},
		Run: func(ctx context.Context, _ json.RawMessage) (tools.Result, error) {
			<-ctx.Done()
			return tools.Result{}, ctx.Err()
		},
	}
}

func newAgent(t *testing.T, f *fake) *Agent {
	fs := repoFS(t)
	return &Agent{
		Provider: f, Files: fs,
		Tools:  []tools.Tool{readTool(fs), slowTool()},
		Repos:  []RepoInfo{{Name: "lib", Tag: "v1"}},
		Budget: Budget{MaxSteps: 10, MaxCostUSD: 1, MaxWall: time.Minute},
	}
}

// ---- tests ----------------------------------------------------------------

func TestAnswerWithVerifiedCitation(t *testing.T) {
	f := &fake{turns: []llm.Turn{
		{ToolCalls: []llm.ToolCall{call("1", "read_file", `{"start_line":5,"end_line":9}`)}},
		{Text: "It happens in lib/thing.go:6-8."},
	}}
	res := newAgent(t, f).Run(context.Background(), "where?")
	if res.Outcome != Answered || len(res.Citations) != 1 || res.Citations[0].Status != Verified {
		t.Fatalf("outcome=%s citations=%+v", res.Outcome, res.Citations)
	}
	if res.Steps != 2 || res.ToolCalls != 1 || res.Repaired {
		t.Fatalf("steps=%d calls=%d repaired=%v", res.Steps, res.ToolCalls, res.Repaired)
	}
}

func TestUnseenCitationTriggersOneRepair(t *testing.T) {
	f := &fake{turns: []llm.Turn{
		{ToolCalls: []llm.ToolCall{call("1", "read_file", `{"start_line":1,"end_line":3}`)}},
		{Text: "See lib/thing.go:15 and lib/nope.go:1 and other/x.go:2."}, // 15 never read, nope missing, other unknown
		{ToolCalls: []llm.ToolCall{call("2", "read_file", `{"start_line":14,"end_line":16}`)}},
		{Text: "See lib/thing.go:15."},
	}}
	res := newAgent(t, f).Run(context.Background(), "q")
	if !res.Repaired || res.Outcome != Answered {
		t.Fatalf("repaired=%v outcome=%s citations=%+v", res.Repaired, res.Outcome, res.Citations)
	}
	repairMsg := strings.Join(f.sent, "\n")
	for _, want := range []string{"lib/thing.go:15: the agent never viewed", "lib/nope.go:1: file does not exist", `other/x.go:2: unknown repo "other"`} {
		if !strings.Contains(repairMsg, want) {
			t.Errorf("repair message missing %q\n%s", want, repairMsg)
		}
	}
}

func TestRepairThatFailsIsMarkedBad(t *testing.T) {
	f := &fake{turns: []llm.Turn{
		{Text: "It's at lib/thing.go:99."},        // past EOF
		{Text: "Sorry, it's at lib/thing.go:99."}, // still wrong
	}}
	res := newAgent(t, f).Run(context.Background(), "q")
	if res.Outcome != AnsweredBad || res.Citations[0].Status != Invalid {
		t.Fatalf("outcome=%s citations=%+v", res.Outcome, res.Citations)
	}
}

func TestThrashGuardRefusesExactRepeat(t *testing.T) {
	f := &fake{turns: []llm.Turn{
		{ToolCalls: []llm.ToolCall{call("1", "read_file", `{"start_line":1,"end_line":2}`)}},
		// Same arguments, different key order: still a repeat.
		{ToolCalls: []llm.ToolCall{call("2", "read_file", `{"end_line":2,"start_line":1}`)}},
		{Text: "done lib/thing.go:1"},
	}}
	newAgent(t, f).Run(context.Background(), "q")
	log := strings.Join(f.sent, "\n")
	if !strings.Contains(log, "result(2,err=true): You already made this exact call at step 1") {
		t.Fatalf("repeat not refused:\n%s", log)
	}
}

func TestToolTimeoutAndUnknownToolAreErrors(t *testing.T) {
	f := &fake{turns: []llm.Turn{
		{ToolCalls: []llm.ToolCall{call("1", "slow", `{}`), call("2", "nope", `{}`)}},
		{Text: "could not check"},
	}}
	res := newAgent(t, f).Run(context.Background(), "q")
	log := strings.Join(f.sent, "\n")
	if !strings.Contains(log, "result(1,err=true): Tool timed out") || !strings.Contains(log, `result(2,err=true): Unknown tool "nope"`) {
		t.Fatalf("log:\n%s", log)
	}
	if res.Outcome != Answered {
		t.Fatalf("outcome = %s", res.Outcome)
	}
}

func TestStepBudgetWarnsThenForcesAnswer(t *testing.T) {
	var turns []llm.Turn
	for i := 0; i < 6; i++ {
		turns = append(turns, llm.Turn{ToolCalls: []llm.ToolCall{call(fmt.Sprint(i), "read_file", fmt.Sprintf(`{"start_line":%d,"end_line":%d}`, i+1, i+1))}})
	}
	turns = append(turns, llm.Turn{Text: "partial: lib/thing.go:1"})
	f := &fake{turns: turns}
	a := newAgent(t, f)
	a.Budget.MaxSteps = 5
	res := a.Run(context.Background(), "q")
	log := strings.Join(f.sent, "\n")
	if !strings.Contains(log, "Budget check") {
		t.Errorf("no warning before the limit:\n%s", log)
	}
	if !strings.Contains(log, "Budget exhausted (budget_steps)") {
		t.Fatalf("no forced answer:\n%s", log)
	}
	// After "answer now" the script still asks for a tool, so the run stops.
	if res.Outcome != OutOfSteps {
		t.Fatalf("outcome = %s", res.Outcome)
	}
}

func TestCostBudget(t *testing.T) {
	f := &fake{costEach: 0.30, turns: []llm.Turn{
		{ToolCalls: []llm.ToolCall{call("1", "read_file", `{"start_line":1,"end_line":1}`)}},
		{ToolCalls: []llm.ToolCall{call("2", "read_file", `{"start_line":2,"end_line":2}`)}},
		{ToolCalls: []llm.ToolCall{call("3", "read_file", `{"start_line":3,"end_line":3}`)}},
		{Text: "lib/thing.go:2"},
	}}
	a := newAgent(t, f)
	a.Budget.MaxCostUSD = 0.80
	res := a.Run(context.Background(), "q")
	if !strings.Contains(strings.Join(f.sent, "\n"), "Budget exhausted (budget_cost)") {
		t.Fatalf("cost budget not enforced; cost=%.2f", res.CostUSD)
	}
	if res.Outcome != Answered { // it answered when told to
		t.Fatalf("outcome = %s", res.Outcome)
	}
}

func TestRefusalStops(t *testing.T) {
	f := &fake{turns: []llm.Turn{{Stop: llm.StopRefusal}}}
	if res := newAgent(t, f).Run(context.Background(), "q"); res.Outcome != Refused {
		t.Fatalf("outcome = %s", res.Outcome)
	}
}

func TestCitationParsing(t *testing.T) {
	led := NewLedger()
	led.Add([]tools.Span{{Repo: "lib", Path: "thing.go", Start: 1, End: 10}})
	fs := repoFS(t)
	cs := CheckCitations("prose 3:4 and `lib/thing.go:2-4` twice lib/thing.go:2-4, v1.2 not a cite", map[string]bool{"lib": true}, fs, led)
	if len(cs) != 1 || cs[0].Start != 2 || cs[0].End != 4 || cs[0].Status != Verified {
		t.Fatalf("got %+v", cs)
	}
}
