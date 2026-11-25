package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/rishi-sangare/sleuth/internal/chunks"
	"github.com/rishi-sangare/sleuth/internal/files"
)

// cmdChunks writes every function/method/type body to a JSONL file for the
// Python embedder (embed/embed.py).
func cmdChunks(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("chunks", flag.ExitOnError)
	out := fs.String("out", "data/chunks.jsonl", "output file")
	fs.Parse(args)
	db, err := openDB(ctx)
	if err != nil {
		return err
	}
	defer db.Close()
	f, err := os.Create(*out)
	if err != nil {
		return err
	}
	defer f.Close()
	w := bufio.NewWriter(f)
	start := time.Now()
	byRepo := map[string]int{}
	n, err := chunks.Export(ctx, db, &files.Store{Root: "data/repos"}, func(c chunks.Chunk) error {
		byRepo[c.Repo]++
		b, err := json.Marshal(c)
		if err != nil {
			return err
		}
		_, err = w.Write(append(b, '\n'))
		return err
	})
	if err != nil {
		return err
	}
	if err := w.Flush(); err != nil {
		return err
	}
	fmt.Printf("%d chunks written to %s in %s\n", n, *out, time.Since(start).Round(time.Second))
	for r, c := range byRepo {
		fmt.Printf("  %-12s %6d\n", r, c)
	}
	return nil
}
