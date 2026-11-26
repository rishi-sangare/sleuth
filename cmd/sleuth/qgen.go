package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/rishi-sangare/sleuth/internal/corpus"
	"github.com/rishi-sangare/sleuth/internal/qgen"
	"github.com/rishi-sangare/sleuth/internal/zoekt"
)

// cmdQgen builds query-model training queries from the corpus (week 6).
func cmdQgen(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("qgen", flag.ExitOnError)
	per := fs.Int("per-shape", 300, "examples per query shape")
	seed := fs.Int64("seed", 6, "random seed")
	out := fs.String("out", "data/qgen/queries.jsonl", "output")
	fs.Parse(args)
	cfg, err := corpus.Load("corpus/repos.yaml")
	if err != nil {
		return err
	}
	langs := map[string]string{}
	for _, r := range cfg.Repos {
		langs[r.Name] = r.Lang
	}
	src, err := qgen.Load("data/chunks.jsonl", langs)
	if err != nil {
		return fmt.Errorf("load chunks (run `sleuth chunks` first): %w", err)
	}
	exs, err := qgen.Generate(ctx, src, &zoekt.Client{BaseURL: "http://localhost:6070"}, *per, *seed, func(s string) { fmt.Println(s) })
	if err != nil {
		return err
	}
	os.MkdirAll(filepath.Dir(*out), 0o755)
	if err := writeJSONL(*out, exs); err != nil {
		return err
	}
	fmt.Printf("\n%d validated queries written to %s\n", len(exs), *out)
	return nil
}
