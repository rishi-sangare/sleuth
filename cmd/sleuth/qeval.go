package main

import (
	"context"
	"flag"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/rishi-sangare/sleuth/internal/qgen"
	"github.com/rishi-sangare/sleuth/internal/qlang"
	"github.com/rishi-sangare/sleuth/internal/zoekt"
)

type qpred struct {
	ID   string  `json:"id"`
	NL   string  `json:"nl"`
	Gold string  `json:"gold"`
	Pred string  `json:"pred"`
	Ms   float64 `json:"ms"`
}

// cmdQeval scores query-model predictions (eval/qmodel/<name>.jsonl, written
// by train/predict.py): does it parse, does it match the reference after
// normalising, and does it find the same files when run.
func cmdQeval(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("qeval", flag.ExitOnError)
	showErrors := fs.Int("examples", 0, "print N wrong predictions per setup")
	fs.Parse(reorder(args))
	names := fs.Args()
	if len(names) == 0 {
		paths, _ := filepath.Glob("eval/qmodel/*.jsonl")
		for _, p := range paths {
			names = append(names, strings.TrimSuffix(filepath.Base(p), ".jsonl"))
		}
	}
	split, err := readJSONL[qgen.Example]("data/qgen/split.jsonl")
	if err != nil {
		return err
	}
	meta := map[string]qgen.Example{}
	for _, e := range split {
		meta[e.ID] = e
	}
	repos := map[string]bool{}
	if infos, err := repoInfo(); err == nil {
		for _, r := range infos {
			repos[r.Name] = true
		}
	}
	zc := &zoekt.Client{BaseURL: "http://localhost:6070"}
	run := func(q string) map[string]bool {
		res, err := zc.Search(ctx, q, &zoekt.Options{MaxDocDisplayCount: 20, MaxWallTime: 5 * time.Second})
		if err != nil {
			return nil
		}
		out := map[string]bool{}
		for _, f := range res.Files {
			out[f.Repository+"/"+f.FileName] = true
		}
		return out
	}
	goldCache := map[string]map[string]bool{}

	group := func(e qgen.Example) string {
		switch {
		case e.Shape == "or_terms":
			return "held-out shape (or_terms)"
		case e.Repo == "":
			return "cross-repo queries"
		default:
			return "held-out repos (etcd, vitest)"
		}
	}

	fmt.Printf("%-24s %5s %7s %7s %9s %8s %8s %7s\n", "setup", "n", "valid", "exact", "same res", "jaccard", "recall", "ms")
	type agg struct {
		n, valid, exact, same int
		jac, rec, ms          float64
	}
	details := map[string]map[string]*agg{}
	mistakes := map[string]map[string]int{}
	for _, name := range names {
		preds, err := readJSONL[qpred](filepath.Join("eval/qmodel", name+".jsonl"))
		if err != nil {
			return err
		}
		total := &agg{}
		details[name] = map[string]*agg{}
		mistakes[name] = map[string]int{}
		shown := 0
		for _, p := range preds {
			g := group(meta[p.ID])
			if details[name][g] == nil {
				details[name][g] = &agg{}
			}
			for _, a := range []*agg{total, details[name][g]} {
				a.n++
				a.ms += p.Ms
			}
			valid := qlang.Valid(p.Pred) == nil
			exact := valid && qlang.Normalize(p.Pred) == qlang.Normalize(p.Gold)
			var jac, rec float64
			if valid {
				gs, ok := goldCache[p.Gold]
				if !ok {
					gs = run(p.Gold)
					goldCache[p.Gold] = gs
				}
				ps := run(p.Pred)
				inter := 0
				for f := range ps {
					if gs[f] {
						inter++
					}
				}
				union := len(ps) + len(gs) - inter
				if union > 0 {
					jac = float64(inter) / float64(union)
				}
				if len(gs) > 0 {
					rec = float64(inter) / float64(len(gs))
				}
			}
			same := valid && jac == 1
			for _, a := range []*agg{total, details[name][g]} {
				a.valid += b2i(valid)
				a.exact += b2i(exact)
				a.same += b2i(same)
				a.jac += jac
				a.rec += rec
			}
			if !same {
				m := qlang.Mistake(p.Pred, p.Gold, repos)
				mistakes[name][m]++
				if shown < *showErrors {
					shown++
					fmt.Printf("    [%s] %q\n      gold: %s\n      pred: %s\n", m, p.NL, p.Gold, p.Pred)
				}
			}
		}
		n := float64(max(total.n, 1))
		fmt.Printf("%-24s %5d %7.3f %7.3f %9.3f %8.3f %8.3f %7.0f\n", name, total.n,
			float64(total.valid)/n, float64(total.exact)/n, float64(total.same)/n, total.jac/n, total.rec/n, total.ms/n)
	}

	fmt.Println("\nSame results by test group:")
	for _, name := range names {
		var groups []string
		for g := range details[name] {
			groups = append(groups, g)
		}
		sort.Strings(groups)
		for _, g := range groups {
			a := details[name][g]
			fmt.Printf("  %-24s %-30s n=%4d  same=%.3f  valid=%.3f\n", name, g, a.n, float64(a.same)/float64(a.n), float64(a.valid)/float64(a.n))
		}
	}
	fmt.Println("\nMistakes (predictions that don't return the same files):")
	for _, name := range names {
		type kv struct {
			k string
			v int
		}
		var list []kv
		for k, v := range mistakes[name] {
			list = append(list, kv{k, v})
		}
		sort.Slice(list, func(i, j int) bool { return list[i].v > list[j].v })
		var parts []string
		for _, x := range list {
			parts = append(parts, fmt.Sprintf("%s %d", x.k, x.v))
		}
		fmt.Printf("  %-24s %s\n", name, strings.Join(parts, ", "))
	}
	return nil
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}
