package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/rishi-sangare/sleuth/internal/agent"
	"github.com/rishi-sangare/sleuth/internal/corpus"
	"github.com/rishi-sangare/sleuth/internal/eval"
	"github.com/rishi-sangare/sleuth/internal/evalset"
	"github.com/rishi-sangare/sleuth/internal/files"
	"github.com/rishi-sangare/sleuth/internal/llm"
	"github.com/rishi-sangare/sleuth/internal/retrieve"
	"github.com/rishi-sangare/sleuth/internal/runlog"
	"github.com/rishi-sangare/sleuth/internal/tools"
	"github.com/rishi-sangare/sleuth/internal/zoekt"
)

const evalUsage = `usage:
  sleuth eval mine   [-since 2025-07-01] [-per-repo 30] [-max-prs 200] [REPO ...]
  sleuth eval run    -system bm25|dense|hybrid|agent|memorize [-label NAME] [-n N] [-parallel 4] [-max-total-cost USD]
  sleuth eval report [LABEL ...]          (default: every results file)
`

func cmdEval(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("%s", evalUsage)
	}
	switch args[0] {
	case "mine":
		return cmdEvalMine(ctx, args[1:])
	case "run":
		return cmdEvalRun(ctx, args[1:])
	case "report":
		return cmdEvalReport(args[1:])
	}
	return fmt.Errorf("unknown eval command %q\n%s", args[0], evalUsage)
}

func cmdEvalMine(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("eval mine", flag.ExitOnError)
	since := fs.String("since", "2025-07-01", "only issues created on or after this date")
	perRepo := fs.Int("per-repo", 30, "max items kept per repo (most recent first)")
	maxPRs := fs.Int("max-prs", 200, "max merged PRs fetched per repo")
	out := fs.String("out", "eval/localization.jsonl", "output file")
	fs.Parse(reorder(args))
	sinceT, err := time.Parse("2006-01-02", *since)
	if err != nil {
		return err
	}
	cfg, err := corpus.Load("corpus/repos.yaml")
	if err != nil {
		return err
	}
	only := map[string]bool{}
	for _, r := range fs.Args() {
		only[r] = true
	}
	os.MkdirAll(filepath.Dir(*out), 0o755)

	var all []evalset.Item
	var rejected []evalset.Rejected
	for _, r := range cfg.Repos {
		if len(only) > 0 && !only[r.Name] {
			continue
		}
		parts := strings.Split(strings.TrimPrefix(r.URL, "https://github.com/"), "/")
		dir := filepath.Join("data/repos", r.Name)
		commitDate, err := exec.CommandContext(ctx, "git", "-C", dir, "log", "-1", "--format=%cI").Output()
		if err != nil {
			return fmt.Errorf("%s: %w", r.Name, err)
		}
		until, err := time.Parse(time.RFC3339, strings.TrimSpace(string(commitDate)))
		if err != nil {
			return err
		}
		start := time.Now()
		items, rej, err := evalset.Mine(ctx, evalset.MineOptions{Owner: parts[0], Name: parts[1], Repo: r.Name,
			RepoDir: dir, Since: sinceT, Until: until, MaxPRs: *maxPRs, Language: r.Lang})
		if err != nil {
			return err
		}
		sort.Slice(items, func(i, j int) bool { return items[i].Created.After(items[j].Created) })
		if len(items) > *perRepo {
			for _, it := range items[*perRepo:] {
				rej = append(rej, evalset.Rejected{ID: it.ID, Reason: fmt.Sprintf("over the per-repo cap of %d", *perRepo)})
			}
			items = items[:*perRepo]
		}
		leaky := 0
		for _, it := range items {
			if it.Leaky {
				leaky++
			}
		}
		fmt.Printf("%-12s %3d kept (%d leaky), %3d rejected  window %s..%s  (%s)\n", r.Name, len(items), leaky, len(rej),
			sinceT.Format("2006-01-02"), until.Format("2006-01-02"), time.Since(start).Round(time.Second))
		all = append(all, items...)
		rejected = append(rejected, rej...)
	}
	if err := writeJSONL(*out, all); err != nil {
		return err
	}
	if err := writeJSONL(strings.TrimSuffix(*out, ".jsonl")+".rejected.jsonl", rejected); err != nil {
		return err
	}
	reasons := map[string]int{}
	for _, r := range rejected {
		key := r.Reason
		if i := strings.IndexAny(key, "0123456789"); i >= 0 && strings.Contains(key, "files") {
			key = "too many source files (over 5, or too many to list)"
		}
		reasons[key]++
	}
	fmt.Printf("\n%d items written to %s. Rejections:\n", len(all), *out)
	for k, v := range reasons {
		fmt.Printf("  %4d  %s\n", v, k)
	}
	return nil
}

func cmdEvalRun(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("eval run", flag.ExitOnError)
	system := fs.String("system", "bm25", "bm25 | dense | hybrid | agent | memorize")
	label := fs.String("label", "", "results name (default: the system)")
	set := fs.String("set", "eval/localization.jsonl", "eval set")
	n := fs.Int("n", 0, "only the first N items (0 = all)")
	parallel := fs.Int("parallel", 4, "items run at once")
	maxTotal := fs.Float64("max-total-cost", 5, "stop starting new items after this many USD")
	model := fs.String("model", "claude-opus-5-5", "Claude model (agent, memorize)")
	effort := fs.String("effort", "medium", "effort (agent, memorize)")
	nls := fs.Bool("nls", true, "agent: include nls_search")
	maxCost := fs.Float64("max-cost", agent.DefaultBudget.MaxCostUSD, "per-item USD budget (agent)")
	fs.Parse(reorder(args))
	if *label == "" {
		*label = *system
	}

	items, err := readJSONL[evalset.Item](*set)
	if err != nil {
		return fmt.Errorf("read %s (run `sleuth eval mine` first): %w", *set, err)
	}
	if *n > 0 && *n < len(items) {
		items = items[:*n]
	}
	outPath := filepath.Join("eval/results", *label+".jsonl")
	os.MkdirAll(filepath.Dir(outPath), 0o755)
	done := map[string]bool{}
	if prev, err := readJSONL[eval.Prediction](outPath); err == nil {
		for _, p := range prev {
			if p.Error == "" {
				done[p.ID] = true
			}
		}
	}

	var sys eval.System
	zc := &zoekt.Client{BaseURL: "http://localhost:6070"}
	needsKey := *system == "agent" || *system == "memorize"
	if needsKey && os.Getenv("ANTHROPIC_API_KEY") == "" && os.Getenv("ANTHROPIC_AUTH_TOKEN") == "" {
		return fmt.Errorf("system %s calls Claude: export ANTHROPIC_API_KEY first", *system)
	}
	switch *system {
	case "bm25":
		sys = eval.BM25{Zoekt: zc}
	case "dense", "hybrid":
		db, err := openDB(ctx)
		if err != nil {
			return err
		}
		defer db.Close()
		r := &retrieve.Retriever{Zoekt: zc, DB: db, Embedder: &retrieve.Embedder{URL: "http://localhost:6071"}}
		if *system == "dense" {
			sys = eval.Dense{R: r}
		} else {
			sys = eval.Hybrid{R: r}
		}
	case "memorize":
		sys = eval.Memorize{Provider: llm.NewAnthropic(*model, *effort)}
	case "agent":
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
		toolset := tools.All(deps(db, "http://localhost:6070", fstore, *nls))
		sys = eval.AgentSystem{
			Label: *label,
			New: func() *agent.Agent {
				b := agent.DefaultBudget
				b.MaxCostUSD = *maxCost
				return &agent.Agent{Provider: provider, Tools: toolset, Files: fstore, Repos: repos, Budget: b}
			},
			OnResult: func(_ evalset.Item, r *agent.Result) int64 {
				id, _ := runlog.SaveRun(ctx, db, provider.Name()+"/"+*effort+" eval:"+*label, r)
				return id
			},
		}
	default:
		return fmt.Errorf("unknown system %q", *system)
	}

	out, err := os.OpenFile(outPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer out.Close()

	var mu sync.Mutex
	var spent float64
	var finished, skipped int
	stopped := false
	work := make(chan evalset.Item)
	var wg sync.WaitGroup
	start := time.Now()
	for w := 0; w < *parallel; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for it := range work {
				p := sys.Predict(ctx, it)
				s := eval.Score(p.Ranked, it.Gold)
				mu.Lock()
				spent += p.CostUSD
				finished++
				b, _ := json.Marshal(p)
				out.Write(append(b, '\n'))
				status := fmt.Sprintf("Acc@5=%.0f RR=%.2f", s.AccAt5, s.RR)
				if p.Error != "" {
					status = "ERROR " + oneLine(p.Error, 60)
				}
				fmt.Printf("[%3d/%d] %-22s %s  $%.3f  %.1fs  total $%.2f\n", finished, len(items)-skipped, it.ID, status, p.CostUSD, float64(p.Millis)/1000, spent)
				mu.Unlock()
			}
		}()
	}
	for _, it := range items {
		if done[it.ID] {
			skipped++
			continue
		}
		mu.Lock()
		over := spent >= *maxTotal
		mu.Unlock()
		if over {
			stopped = true
			break
		}
		work <- it
	}
	close(work)
	wg.Wait()
	fmt.Printf("\n%s: %d items run, %d already done, $%.2f spent, %s. Results in %s\n",
		*label, finished, skipped, spent, time.Since(start).Round(time.Second), outPath)
	if stopped {
		fmt.Printf("Stopped early at the $%.2f total cap; rerun the same command to continue.\n", *maxTotal)
	}
	return nil
}

func cmdEvalReport(args []string) error {
	fs := flag.NewFlagSet("eval report", flag.ExitOnError)
	set := fs.String("set", "eval/localization.jsonl", "eval set")
	fs.Parse(reorder(args))
	items, err := readJSONL[evalset.Item](*set)
	if err != nil {
		return err
	}
	byID := map[string]evalset.Item{}
	for _, it := range items {
		byID[it.ID] = it
	}
	labels := fs.Args()
	if len(labels) == 0 {
		paths, _ := filepath.Glob("eval/results/*.jsonl")
		for _, p := range paths {
			labels = append(labels, strings.TrimSuffix(filepath.Base(p), ".jsonl"))
		}
	}
	if len(labels) == 0 {
		return fmt.Errorf("no results yet; run `sleuth eval run` first")
	}

	type sysData struct {
		label  string
		scores map[string]eval.Scores // by item id
		cost   float64
		millis int64
		n      int
	}
	var systems []sysData
	for _, l := range labels {
		preds, err := readJSONL[eval.Prediction](filepath.Join("eval/results", l+".jsonl"))
		if err != nil {
			return err
		}
		sd := sysData{label: l, scores: map[string]eval.Scores{}}
		for _, p := range preds { // later lines win (reruns)
			it, ok := byID[p.ID]
			if !ok {
				continue
			}
			sd.scores[p.ID] = eval.Score(p.Ranked, it.Gold)
			sd.cost += p.CostUSD
			sd.millis += p.Millis
		}
		sd.n = len(sd.scores)
		systems = append(systems, sd)
	}

	for _, subset := range []struct {
		name string
		keep func(evalset.Item) bool
	}{
		{"all items", func(evalset.Item) bool { return true }},
		{"excluding leaky items (issue names a gold file)", func(it evalset.Item) bool { return !it.Leaky }},
	} {
		fmt.Printf("\n## %s\n\n", subset.name)
		fmt.Printf("%-22s %4s", "system", "n")
		for _, m := range eval.Metrics {
			fmt.Printf(" %-17s", m)
		}
		fmt.Printf(" %8s %7s\n", "$/item", "s/item")
		for _, sd := range systems {
			n := 0
			cols := make([]string, len(eval.Metrics))
			for i, m := range eval.Metrics {
				vals := map[string][]float64{}
				for id, s := range sd.scores {
					if it := byID[id]; subset.keep(it) {
						vals[it.Repo] = append(vals[it.Repo], s.Get(m))
						if i == 0 {
							n++
						}
					}
				}
				iv := eval.Bootstrap(vals, 2000, 7)
				cols[i] = fmt.Sprintf("%.2f [%.2f-%.2f]", iv.Mean, iv.Lo, iv.Hi)
			}
			fmt.Printf("%-22s %4d", sd.label, n)
			for _, c := range cols {
				fmt.Printf(" %-17s", c)
			}
			per := math.Max(float64(sd.n), 1)
			fmt.Printf(" %8.3f %7.1f\n", sd.cost/per, float64(sd.millis)/1000/per)
		}
	}
	fmt.Println("\nIntervals: 95% bootstrap, resampling whole repos (items within a repo are correlated).")
	fmt.Println("Acc@k = all gold files in the top k. Any@5 = at least one. MRR = 1/rank of the first gold file.")
	return nil
}

func writeJSONL[T any](path string, rows []T) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	w := bufio.NewWriter(f)
	for _, r := range rows {
		b, err := json.Marshal(r)
		if err != nil {
			return err
		}
		w.Write(append(b, '\n'))
	}
	return w.Flush()
}

func readJSONL[T any](path string) ([]T, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []T
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		if len(strings.TrimSpace(sc.Text())) == 0 {
			continue
		}
		var v T
		if err := json.Unmarshal(sc.Bytes(), &v); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		out = append(out, v)
	}
	return out, sc.Err()
}
