package main

import (
	"context"
	"flag"
	"fmt"
	"math"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/rishi-sangare/sleuth/internal/qassist"
	"github.com/rishi-sangare/sleuth/internal/qlang"
	"github.com/rishi-sangare/sleuth/internal/zoekt"
)

// fileSets runs queries on Zoekt and caches the result files.
type fileSets struct {
	zc    *zoekt.Client
	mu    sync.Mutex
	cache map[string]map[string]bool
}

func newFileSets(addr string) *fileSets {
	return &fileSets{zc: &zoekt.Client{BaseURL: addr}, cache: map[string]map[string]bool{}}
}

// get returns the files a query matches (nil if it is invalid or fails).
func (f *fileSets) get(ctx context.Context, q string) map[string]bool {
	f.mu.Lock()
	s, ok := f.cache[q]
	f.mu.Unlock()
	if ok {
		return s
	}
	if qlang.Valid(q) == nil {
		res, err := f.zc.Search(ctx, q, &zoekt.Options{MaxDocDisplayCount: 20, MaxWallTime: 5 * time.Second})
		if err == nil {
			s = map[string]bool{}
			for _, x := range res.Files {
				s[x.Repository+"/"+x.FileName] = true
			}
		}
	}
	f.mu.Lock()
	f.cache[q] = s
	f.mu.Unlock()
	return s
}

func sameSet(a, b map[string]bool) bool {
	if a == nil || b == nil || len(a) != len(b) {
		return false
	}
	for k := range a {
		if !b[k] {
			return false
		}
	}
	return true
}

type predRow struct {
	qpred
	MinLogprob float64 `json:"min_logprob"`
	Err        string  `json:"err,omitempty"`
}

// cmdQcascade replays saved predictions of a small and a big model through
// the cascade policy at several confidence thresholds. It is exact for the
// live cascade (decoding is greedy, so the same request gives the same
// answer) and costs no model calls. Pick thresholds on -split valid; report
// on test.
func cmdQcascade(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("qcascade", flag.ExitOnError)
	small := fs.String("small", "q8-grammar", "small model predictions (with logprobs)")
	big := fs.String("big", "big-7b", "big model predictions")
	fs.Parse(reorder(args))
	sp, err := readJSONL[predRow](filepath.Join("eval/qmodel", *small+".jsonl"))
	if err != nil {
		return err
	}
	bp, err := readJSONL[predRow](filepath.Join("eval/qmodel", *big+".jsonl"))
	if err != nil {
		return err
	}
	bigBy := map[string]predRow{}
	for _, b := range bp {
		bigBy[b.ID+"\x00"+b.NL] = b
	}
	fsets := newFileSets("http://localhost:6070")

	type item struct {
		small, big         predRow
		smallOK, bigOK     bool
		smallFiles, nfiles int
	}
	items := make([]item, 0, len(sp))
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	for _, s := range sp {
		b, ok := bigBy[s.ID+"\x00"+s.NL]
		if !ok {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(s, b predRow) {
			defer wg.Done()
			defer func() { <-sem }()
			gold := fsets.get(ctx, s.Gold)
			ss := fsets.get(ctx, s.Pred)
			it := item{small: s, big: b, smallOK: sameSet(ss, gold), bigOK: sameSet(fsets.get(ctx, b.Pred), gold), smallFiles: -1}
			if ss != nil {
				it.smallFiles = len(ss)
			}
			mu.Lock()
			items = append(items, it)
			mu.Unlock()
		}(s, b)
	}
	wg.Wait()
	n := float64(len(items))
	if n == 0 {
		return fmt.Errorf("no requests in common between %s and %s", *small, *big)
	}

	type row struct {
		label           string
		esc, acc, ms    float64
		keptAcc, escAcc float64
		byReason        map[string]int
	}
	sim := func(label string, p qassist.Policy) row {
		r := row{label: label, byReason: map[string]int{}}
		var kept, keptOK, escN, escOK int
		for _, it := range items {
			a := qassist.Answer{Query: it.small.Pred, MinLogprob: it.small.MinLogprob, HasLogprobs: true}
			var err error
			if it.small.Err != "" {
				err = fmt.Errorf("%s", it.small.Err)
			}
			reason := p.Decide(a, err, it.smallFiles)
			r.ms += it.small.Ms
			if reason == qassist.KeptSmall {
				kept++
				keptOK += b2i(it.smallOK)
				continue
			}
			r.byReason[reason]++
			escN++
			escOK += b2i(it.bigOK)
			r.ms += it.big.Ms
		}
		r.esc = float64(escN) / n
		r.acc = float64(keptOK+escOK) / n
		r.ms /= n
		if kept > 0 {
			r.keptAcc = float64(keptOK) / float64(kept)
		}
		if escN > 0 {
			r.escAcc = float64(escOK) / float64(escN)
		}
		return r
	}

	var smallOK, bigOK, either int
	var smallMs, bigMs float64
	for _, it := range items {
		smallOK += b2i(it.smallOK)
		bigOK += b2i(it.bigOK)
		either += b2i(it.smallOK || it.bigOK)
		smallMs += it.small.Ms
		bigMs += it.big.Ms
	}
	fmt.Printf("%d requests. small alone %.3f (%.0f ms), big alone %.3f (%.0f ms), oracle (best of both) %.3f\n\n",
		len(items), float64(smallOK)/n, smallMs/n, float64(bigOK)/n, bigMs/n, float64(either)/n)
	fmt.Printf("%-22s %9s %9s %9s %10s %9s  %s\n", "policy", "escalate", "accuracy", "kept acc", "escal. acc", "ms", "escalated because")
	rows := []row{sim("valid + results only", qassist.NoConfidence)}
	for _, t := range []float64{-0.05, -0.1, -0.25, -0.5, -1, -2, -4} {
		rows = append(rows, sim(fmt.Sprintf("min logprob < %g", t), qassist.Policy{MinLogprob: t, OnNoResults: true}))
	}
	rows = append(rows, sim("always escalate", qassist.Policy{MinLogprob: math.Inf(1), OnNoResults: true}))
	for _, r := range rows {
		var reasons []string
		for k := range r.byReason {
			reasons = append(reasons, k)
		}
		sort.Strings(reasons)
		why := ""
		for _, k := range reasons {
			why += fmt.Sprintf("%s %d  ", k, r.byReason[k])
		}
		fmt.Printf("%-22s %9.3f %9.3f %9.3f %10.3f %9.0f  %s\n", r.label, r.esc, r.acc, r.keptAcc, r.escAcc, r.ms, why)
	}

	// How well does the lowest logprob separate right from wrong answers?
	// AUROC: the chance a random correct answer has a higher min logprob
	// than a random wrong one (0.5 = useless, 1 = perfect).
	var pos, neg []float64
	for _, it := range items {
		if it.smallOK {
			pos = append(pos, it.small.MinLogprob)
		} else {
			neg = append(neg, it.small.MinLogprob)
		}
	}
	fmt.Printf("\nmin-logprob AUROC for 'small model is right': %.3f (%d right, %d wrong)\n", auroc(pos, neg), len(pos), len(neg))
	return nil
}

func auroc(pos, neg []float64) float64 {
	if len(pos) == 0 || len(neg) == 0 {
		return math.NaN()
	}
	wins := 0.0
	for _, p := range pos {
		for _, q := range neg {
			switch {
			case p > q:
				wins++
			case p == q:
				wins += 0.5
			}
		}
	}
	return wins / float64(len(pos)*len(neg))
}
