package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/rishi-sangare/sleuth/internal/qassist"
	"github.com/rishi-sangare/sleuth/internal/qlang"
)

// chatExample is one line of train/data/*.jsonl (written by train/prep.py).
type chatExample struct {
	ID       string `json:"id"`
	Messages []struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	} `json:"messages"`
}

func loadChat(split string) ([]chatExample, error) {
	return readJSONL[chatExample](filepath.Join("train/data", split+".jsonl"))
}

// fewShots picks the first training example of each shape, up to n, so the
// prompt shows the variety of the query language.
func fewShots(n int) []qassist.Shot {
	if n == 0 {
		return nil
	}
	train, err := loadChat("train")
	if err != nil {
		return nil
	}
	seen := map[string]bool{}
	var out []qassist.Shot
	for _, t := range train {
		shape := t.ID[:strings.LastIndex(t.ID, "-")]
		if seen[shape] {
			continue
		}
		seen[shape] = true
		out = append(out, qassist.Shot{Request: t.Messages[1].Content, Query: t.Messages[2].Content})
		if len(out) == n {
			break
		}
	}
	return out
}

// systemPrompt is the prompt the model was trained with.
func systemPrompt() string {
	ex, err := loadChat("valid")
	if err != nil || len(ex) == 0 {
		return "Translate the developer's request into one Zoekt code search query. Reply with the query only."
	}
	return ex[0].Messages[0].Content
}

func repoNames() []string {
	infos, err := repoInfo()
	if err != nil {
		return nil
	}
	var names []string
	for _, r := range infos {
		names = append(names, r.Name)
	}
	return names
}

// smallModel is the fine-tuned 1.5B on llama-server.
func smallModel(url, name string, grammar bool) *qassist.Chat {
	c := &qassist.Chat{BaseURL: url, Model: name, System: systemPrompt(), Logprobs: true}
	if grammar {
		c.Grammar = qlang.Grammar(repoNames())
	}
	return c
}

// cmdQpredict runs one served model over a split and writes predictions in
// the format `sleuth qeval` scores, plus the logprobs the cascade uses.
func cmdQpredict(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("qpredict", flag.ExitOnError)
	url := fs.String("url", "http://localhost:6073", "OpenAI-compatible server")
	name := fs.String("name", "", "output name: eval/qmodel/<name>.jsonl")
	split := fs.String("split", "test", "test or valid")
	grammar := fs.Bool("grammar", true, "send the GBNF grammar (llama-server only)")
	shots := fs.Int("fewshot", 0, "few-shot examples in the prompt")
	logprobs := fs.Bool("logprobs", true, "ask for token logprobs")
	workers := fs.Int("workers", 8, "concurrent requests")
	remote := fs.String("remote-model", "", "model id to request (mlx_lm.server)")
	fs.Parse(reorder(args))
	if *name == "" {
		return fmt.Errorf("usage: sleuth qpredict -url URL -name NAME [-split test|valid] [-grammar=false] [-fewshot N]")
	}
	model := smallModel(*url, *name, *grammar)
	model.Shots = fewShots(*shots)
	model.Logprobs = *logprobs
	model.Remote = *remote
	exs, err := loadChat(*split)
	if err != nil {
		return err
	}
	type row struct {
		qpred
		MinLogprob  float64 `json:"min_logprob"`
		MeanLogprob float64 `json:"mean_logprob"`
		Err         string  `json:"err,omitempty"`
	}
	rows := make([]row, len(exs))
	var wg sync.WaitGroup
	jobs := make(chan int)
	start := time.Now()
	for w := 0; w < *workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				e := exs[i]
				a, err := model.Translate(ctx, e.Messages[1].Content)
				r := row{qpred: qpred{ID: e.ID, NL: e.Messages[1].Content, Gold: e.Messages[2].Content, Pred: a.Query, Ms: a.Ms},
					MinLogprob: a.MinLogprob, MeanLogprob: a.MeanLogprob}
				if err != nil {
					r.Err = err.Error()
				}
				rows[i] = r
			}
		}()
	}
	for i := range exs {
		jobs <- i
		if (i+1)%100 == 0 {
			fmt.Fprintf(os.Stderr, "%d/%d %.0fs\n", i+1, len(exs), time.Since(start).Seconds())
		}
	}
	close(jobs)
	wg.Wait()
	path := filepath.Join("eval/qmodel", *name+".jsonl")
	if err := writeJSONL(path, rows); err != nil {
		return err
	}
	errs := 0
	for _, r := range rows {
		if r.Err != "" {
			errs++
		}
	}
	wall := time.Since(start).Seconds()
	fmt.Printf("wrote %s: %d predictions, %d errors, %.1fs wall (%.1f req/s at %d workers)\n",
		path, len(rows), errs, wall, float64(len(rows))/wall, *workers)
	if errs > 0 {
		for _, r := range rows {
			if r.Err != "" {
				b, _ := json.Marshal(r.Err)
				fmt.Println("  first error:", string(b))
				break
			}
		}
	}
	return nil
}
