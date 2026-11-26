package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/rishi-sangare/sleuth/internal/llm"
	"github.com/rishi-sangare/sleuth/internal/qassist"
)

// cmdQassist translates one request through the cascade and runs the query.
//
//	sleuth qassist "where is the raft snapshot sent in etcd"
//
// Small model: llama-server on :6073. Big model: Claude if
// ANTHROPIC_API_KEY is set, else the local 7B on mlx_lm.server (:6076).
func cmdQassist(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("qassist", flag.ExitOnError)
	smallURL := fs.String("small", "http://localhost:6073", "small model server")
	bigURL := fs.String("big", "http://localhost:6076", "local big model server (when no Claude key)")
	claudeModel := fs.String("claude-model", "claude-haiku-5-5", "Claude model for escalations")
	minLP := fs.Float64("min-logprob", qassist.DefaultPolicy.MinLogprob, "escalate below this token logprob")
	n := fs.Int("n", 10, "files to show")
	fs.Parse(reorder(args))
	text := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if text == "" {
		return fmt.Errorf(`usage: sleuth qassist "plain-English request"`)
	}
	sys, shots := systemPrompt(), fewShots(8)
	small := smallModel(*smallURL, "qmodel-1.5b-Q8_0", true)
	small.Provider = "llama.cpp"
	var big qassist.Translator = &qassist.Chat{BaseURL: *bigURL, Model: "qwen2.5-7b-instruct-4bit",
		Remote: "mlx-community/Qwen2.5-7B-Instruct-4bit", System: sys, Shots: shots, Provider: "mlx"}
	if os.Getenv("ANTHROPIC_API_KEY") != "" {
		big = &qassist.Claude{Provider: llm.NewAnthropic(*claudeModel, "low"), System: sys, Shots: shots}
	}
	fsets := newFileSets("http://localhost:6070")
	c := &qassist.Cascade{Small: small, Big: big,
		Policy: qassist.Policy{MinLogprob: *minLP, OnNoResults: true},
		Search: func(ctx context.Context, q string) (int, error) {
			s := fsets.get(ctx, q)
			if s == nil {
				return 0, fmt.Errorf("search failed")
			}
			return len(s), nil
		}}
	r, err := c.Translate(ctx, text)
	if r.Small != nil {
		fmt.Printf("small  %-34s %4.0f ms  min logprob %.2f\n", r.Small.Query, r.Small.Ms, r.Small.MinLogprob)
	}
	if r.Escalated {
		fmt.Printf("       escalated: %s\n", r.Reason)
		fmt.Printf("big    %-34s %4.0f ms  (%s)\n", r.Answer.Query, r.Answer.Ms, r.Answer.Model)
	}
	if err != nil {
		return err
	}
	files := fsets.get(ctx, r.Answer.Query)
	var list []string
	for f := range files {
		list = append(list, f)
	}
	sort.Strings(list)
	fmt.Printf("\n%s  ->  %d files\n", r.Answer.Query, len(list))
	for i, f := range list {
		if i == *n {
			fmt.Printf("  ... %d more\n", len(list)-*n)
			break
		}
		fmt.Println("  " + f)
	}
	return nil
}
