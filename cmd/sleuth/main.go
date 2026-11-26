// Command sleuth is the CLI for the Sleuth code research agent.
//
//	sleuth corpus sync   clone every repo in corpus/repos.yaml at its pinned tag
//	sleuth index         build the Zoekt index for every cloned repo
//	sleuth search QUERY  run a Zoekt query and print ranked results
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/rishi-sangare/sleuth/internal/corpus"
	"github.com/rishi-sangare/sleuth/internal/telemetry"
	"github.com/rishi-sangare/sleuth/internal/zoekt"
)

const usage = `sleuth: a code research agent

usage:
  sleuth corpus sync   [-config corpus/repos.yaml] [-dir data/repos]
  sleuth index         [-config corpus/repos.yaml] [-dir data/repos] [-index data/index]
  sleuth search [flags] QUERY
  sleuth scip load [REPO ...]          load data/scip/<repo>/*.scip into Postgres
  sleuth def  REPO PATH:LINE:COL        go to definition (1-based line and column)
  sleuth def  -name NAME [-repo R] [-kind K]
  sleuth refs REPO PATH:LINE:COL [-n 50] [-vendor] [-in REPO]
  sleuth read REPO PATH[:START[-END]]
  sleuth ls   REPO [DIR] [-glob '*.go'] [-vendor]
  sleuth ask  [-model M] [-effort E] [-max-steps N] [-max-cost USD] "QUESTION"
              (needs ANTHROPIC_API_KEY; every run is saved to Postgres)
  sleuth eval mine | run | report   (run "sleuth eval" for options)

query model (weeks 6-7; servers: scripts/serve-qmodel.sh, see notes/week-07.md):
  sleuth qassist "REQUEST"              plain English -> query, via the cascade
  sleuth qpredict -url URL -name NAME   predictions for a split, for qeval
  sleuth qeval [NAME ...]               score predictions (valid, exact, same files)
  sleuth qcascade -small A -big B       replay the cascade policy over saved predictions
  sleuth rollout -traffic healthy|shift replay traffic through shadow -> canary -> full

Postgres: $SLEUTH_DB, default postgres://sleuth:sleuth@localhost:5433/sleuth

search flags:
  -zoekt URL   zoekt-webserver address (default http://localhost:6070)
  -n N         max files to show (default 10)
  -bm25        rank with BM25 (filename and symbol matches boosted)
  -context N   lines of context around each match (default 0)

query examples (Zoekt syntax):
  sleuth search 'func Execute repo:cobra'
  sleuth search -bm25 'lang:go sym:NewServer'
  sleuth search 'file:_test\.go$ "context deadline exceeded"'
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	ctx := context.Background()
	// Traces and metrics go out only when OTEL_EXPORTER_OTLP_ENDPOINT is set.
	shutdown, err := telemetry.Setup(ctx, "sleuth")
	if err != nil {
		fmt.Fprintln(os.Stderr, "telemetry:", err)
		shutdown = func(context.Context) error { return nil }
	}
	defer shutdown(context.Background())
	switch os.Args[1] {
	case "corpus":
		if len(os.Args) < 3 || os.Args[2] != "sync" {
			err = fmt.Errorf("usage: sleuth corpus sync")
			break
		}
		err = cmdCorpusSync(ctx, os.Args[3:])
	case "index":
		err = cmdIndex(ctx, os.Args[2:])
	case "search":
		err = cmdSearch(ctx, os.Args[2:])
	case "scip":
		if len(os.Args) < 3 || os.Args[2] != "load" {
			err = fmt.Errorf("usage: sleuth scip load [REPO ...]")
			break
		}
		err = cmdScipLoad(ctx, os.Args[3:])
	case "def":
		err = cmdDef(ctx, os.Args[2:])
	case "refs":
		err = cmdRefs(ctx, os.Args[2:])
	case "qeval":
		err = cmdQeval(ctx, os.Args[2:])
	case "qgen":
		err = cmdQgen(ctx, os.Args[2:])
	case "qpredict":
		err = cmdQpredict(ctx, os.Args[2:])
	case "qassist":
		err = cmdQassist(ctx, os.Args[2:])
	case "rollout":
		err = cmdRollout(ctx, os.Args[2:])
	case "qcascade":
		err = cmdQcascade(ctx, os.Args[2:])
	case "chunks":
		err = cmdChunks(ctx, os.Args[2:])
	case "eval":
		err = cmdEval(ctx, os.Args[2:])
	case "ask":
		err = cmdAsk(ctx, os.Args[2:])
	case "read":
		err = cmdRead(os.Args[2:])
	case "ls":
		err = cmdLs(ctx, os.Args[2:])
	case "-h", "--help", "help":
		fmt.Print(usage)
		return
	default:
		err = fmt.Errorf("unknown command %q\n\n%s", os.Args[1], usage)
	}
	if err != nil {
		shutdown(context.Background())
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func cmdCorpusSync(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("corpus sync", flag.ExitOnError)
	config := fs.String("config", "corpus/repos.yaml", "repo list")
	dir := fs.String("dir", "data/repos", "where to clone")
	lockPath := fs.String("lock", "corpus/lock.json", "where to record resolved commits")
	fs.Parse(args)

	cfg, err := corpus.Load(*config)
	if err != nil {
		return err
	}
	var locked []corpus.Locked
	for _, r := range cfg.Repos {
		start := time.Now()
		fmt.Printf("%-12s %-10s ", r.Name, r.Tag)
		l, err := corpus.Sync(ctx, r, *dir)
		if err != nil {
			fmt.Println("FAILED")
			return err
		}
		fmt.Printf("%s  (%s)\n", l.Commit[:12], time.Since(start).Round(time.Second))
		locked = append(locked, l)
	}
	if err := corpus.WriteLock(*lockPath, locked); err != nil {
		return err
	}
	fmt.Printf("\n%d repos pinned, commits written to %s\n", len(locked), *lockPath)
	return nil
}

func cmdIndex(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("index", flag.ExitOnError)
	config := fs.String("config", "corpus/repos.yaml", "repo list")
	dir := fs.String("dir", "data/repos", "cloned repos")
	index := fs.String("index", "data/index", "Zoekt index directory")
	fs.Parse(args)

	cfg, err := corpus.Load(*config)
	if err != nil {
		return err
	}
	if _, err := exec.LookPath("zoekt-git-index"); err != nil {
		return fmt.Errorf("zoekt-git-index not on PATH; run: go install github.com/sourcegraph/zoekt/cmd/zoekt-git-index@latest")
	}
	if err := os.MkdirAll(*index, 0o755); err != nil {
		return err
	}
	// Zoekt looks for a binary called "universal-ctags" or $CTAGS_COMMAND.
	// Homebrew installs universal-ctags as plain "ctags", so point Zoekt at it.
	env := os.Environ()
	if os.Getenv("CTAGS_COMMAND") == "" {
		if _, err := exec.LookPath("universal-ctags"); err != nil {
			if p, err := exec.LookPath("ctags"); err == nil {
				env = append(env, "CTAGS_COMMAND="+p)
			}
		}
	}
	for _, r := range cfg.Repos {
		start := time.Now()
		fmt.Printf("indexing %-12s ", r.Name)
		// -require_ctags makes indexing fail loudly if ctags is missing,
		// instead of silently producing an index without symbol data.
		cmd := exec.CommandContext(ctx, "zoekt-git-index",
			"-index", *index, "-require_ctags", "-branches", "HEAD",
			filepath.Join(*dir, r.Name))
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			fmt.Println("FAILED")
			return fmt.Errorf("zoekt-git-index %s: %w\n%s", r.Name, err, out)
		}
		fmt.Printf("done (%s)\n", time.Since(start).Round(time.Second))
	}
	return nil
}

func cmdSearch(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("search", flag.ExitOnError)
	addr := fs.String("zoekt", "http://localhost:6070", "zoekt-webserver address")
	n := fs.Int("n", 10, "max files to show")
	bm25 := fs.Bool("bm25", false, "rank with BM25")
	ctxLines := fs.Int("context", 0, "lines of context")
	fs.Parse(args)
	q := strings.Join(fs.Args(), " ")
	if q == "" {
		return fmt.Errorf("give a query, e.g. sleuth search 'func Execute repo:cobra'")
	}

	c := &zoekt.Client{BaseURL: *addr}
	res, err := c.Search(ctx, q, &zoekt.Options{
		MaxDocDisplayCount: *n,
		NumContextLines:    *ctxLines,
		UseBM25Scoring:     *bm25,
		MaxWallTime:        10 * time.Second,
	})
	if err != nil {
		return err
	}
	fmt.Printf("%d files, %d matches in %s\n\n", res.FileCount, res.MatchCount, time.Duration(res.Duration).Round(time.Millisecond))
	for i, f := range res.Files {
		fmt.Printf("%2d. %s/%s  (score %.1f)\n", i+1, f.Repository, f.FileName, f.Score)
		for j, lm := range f.LineMatches {
			if j == 3 {
				fmt.Printf("      … %d more matches in this file\n", len(f.LineMatches)-3)
				break
			}
			fmt.Printf("    %5d  %s\n", lm.LineNumber, strings.TrimSpace(string(lm.Line)))
		}
	}
	return nil
}
