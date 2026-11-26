package main

import (
	"github.com/rishi-sangare/sleuth/internal/telemetry"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rishi-sangare/sleuth/internal/agent"
	"github.com/rishi-sangare/sleuth/internal/corpus"
	"github.com/rishi-sangare/sleuth/internal/files"
	"github.com/rishi-sangare/sleuth/internal/llm"
	"github.com/rishi-sangare/sleuth/internal/nav"
	"github.com/rishi-sangare/sleuth/internal/retrieve"
	"github.com/rishi-sangare/sleuth/internal/runlog"
	"github.com/rishi-sangare/sleuth/internal/tools"
	"github.com/rishi-sangare/sleuth/internal/zoekt"
)

// cmdAsk runs the agent on one question and streams its steps.
func cmdAsk(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("ask", flag.ExitOnError)
	model := fs.String("model", "claude-opus-5-5", "Claude model")
	effort := fs.String("effort", "medium", "low | medium | high | xhigh | max")
	maxSteps := fs.Int("max-steps", agent.DefaultBudget.MaxSteps, "max model calls")
	maxCost := fs.Float64("max-cost", agent.DefaultBudget.MaxCostUSD, "max estimated USD for this run")
	maxWall := fs.Duration("max-time", agent.DefaultBudget.MaxWall, "max wall-clock time")
	addr := fs.String("zoekt", "http://localhost:6070", "zoekt-webserver address")
	jsonOut := fs.Bool("json", false, "print the full result as JSON")
	nls := fs.Bool("nls", true, "give the agent nls_search (needs embed/server.py on :6071)")
	fs.Parse(reorder(args))
	q := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if q == "" {
		return fmt.Errorf(`usage: sleuth ask [-model M] [-effort E] [-max-cost 0.5] "question"`)
	}
	if os.Getenv("ANTHROPIC_API_KEY") == "" && os.Getenv("ANTHROPIC_AUTH_TOKEN") == "" {
		return fmt.Errorf("no Claude credentials: export ANTHROPIC_API_KEY in your shell first")
	}

	db, err := openDB(ctx)
	if err != nil {
		return err
	}
	defer db.Close()
	repos, err := repoInfo()
	if err != nil {
		return err
	}
	fstore := &files.Store{Root: "data/repos"}
	provider := llm.NewAnthropic(*model, *effort)
	a := &agent.Agent{
		Provider: telemetry.WrapProvider(provider),
		Tools:    tools.All(deps(db, *addr, fstore, *nls)),
		Files:    fstore,
		Repos:    repos,
		Budget:   agent.Budget{MaxSteps: *maxSteps, MaxCostUSD: *maxCost, MaxWall: *maxWall},
	}
	if !*jsonOut {
		a.OnEvent = printEvent
		fmt.Printf("Q: %s\n   %s, effort %s, budget %d steps / $%.2f / %s\n\n", q, *model, *effort, *maxSteps, *maxCost, *maxWall)
	}

	ctx, span := telemetry.Tracer().Start(ctx, "invoke_agent sleuth", trace.WithAttributes(
		attribute.String("gen_ai.operation.name", "invoke_agent"),
		attribute.String("gen_ai.agent.name", "sleuth"),
		attribute.String("gen_ai.request.model", *model)))
	res := a.Run(ctx, q)
	span.SetAttributes(attribute.String("sleuth.outcome", string(res.Outcome)),
		attribute.Int("sleuth.steps", res.Steps), attribute.Int("sleuth.tool_calls", res.ToolCalls),
		attribute.Float64("sleuth.cost_usd", res.CostUSD))
	span.End()
	id, saveErr := runlog.SaveRun(ctx, db, provider.Name()+"/"+*effort, res)

	if *jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(res)
	}
	fmt.Printf("\n────────────────────────────────────────\n%s\n────────────────────────────────────────\n", strings.TrimSpace(res.Answer))
	for _, c := range res.Citations {
		mark := "✓"
		if c.Status != agent.Verified {
			mark = "✗ " + string(c.Status) + ": " + c.Reason
		}
		fmt.Printf("  %s  %s\n", c.Raw, mark)
	}
	fmt.Printf("\n%s · %d steps · %d tool calls · %d files read · %s · $%.3f (in %d, out %d, cache read %d)",
		res.Outcome, res.Steps, res.ToolCalls, res.FilesSeen, res.Duration.Round(time.Second), res.CostUSD,
		res.Usage.InputTokens, res.Usage.OutputTokens, res.Usage.CacheReadTokens)
	if res.Repaired {
		fmt.Print(" · citations repaired")
	}
	if saveErr != nil {
		fmt.Printf("\nwarning: run not saved: %v", saveErr)
	} else {
		fmt.Printf(" · run #%d", id)
	}
	fmt.Println()
	if res.Error != "" {
		return fmt.Errorf("%s", res.Error)
	}
	return nil
}

func printEvent(e agent.Event) {
	switch e.Kind {
	case "model":
		if t := strings.TrimSpace(e.Text); t != "" {
			fmt.Printf("[%d] %s\n", e.Step, oneLine(t, 160))
		}
	case "tool":
		mark := "→"
		if e.IsError {
			mark = "✗"
		}
		fmt.Printf("    %s %s %s  %s (%s)\n", mark, e.Tool, oneLine(string(e.Input), 90), oneLine(e.Text, 70), e.Duration.Round(time.Millisecond))
	case "note":
		fmt.Printf("    ! %s\n", oneLine(e.Text, 200))
	}
}

func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

// repoInfo combines lock.json (exact tags) with notes from repos.yaml.
func repoInfo() ([]agent.RepoInfo, error) {
	cfg, err := corpus.Load("corpus/repos.yaml")
	if err != nil {
		return nil, err
	}
	var out []agent.RepoInfo
	for _, r := range cfg.Repos {
		out = append(out, agent.RepoInfo{Name: r.Name, Tag: r.Tag, Note: r.Note})
	}
	return out, nil
}

// deps builds the tool backends. nls_search is included only when asked for
// and the embedding server answers, so the agent never gets a tool that
// can only fail.
func deps(db *pgxpool.Pool, zoektAddr string, fstore *files.Store, nls bool) tools.Deps {
	zc := &zoekt.Client{BaseURL: zoektAddr}
	d := tools.Deps{Zoekt: zc, Nav: &nav.Nav{DB: db}, Files: fstore}
	if nls {
		if resp, err := http.Get("http://localhost:6071/"); err == nil {
			resp.Body.Close()
			d.Retriever = &retrieve.Retriever{Zoekt: zc, DB: db, Embedder: &retrieve.Embedder{URL: "http://localhost:6071"}}
		} else {
			fmt.Fprintln(os.Stderr, "note: embedding server not running; nls_search disabled for this run")
		}
	}
	return d
}
