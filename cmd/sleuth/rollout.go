package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/rishi-sangare/sleuth/internal/qassist"
	"github.com/rishi-sangare/sleuth/internal/qgen"
	"github.com/rishi-sangare/sleuth/internal/rollout"
	"github.com/rishi-sangare/sleuth/internal/telemetry"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// cachedTranslator answers from a disk-backed cache of earlier calls, so a
// replay of thousands of requests costs one model call per unique request.
// Decoding is greedy, so a cached answer is the answer the model would give.
type cachedTranslator struct {
	inner qassist.Translator
	mu    sync.Mutex
	cache map[string]cachedAnswer
}

type cachedAnswer struct {
	A   qassist.Answer `json:"a"`
	Err string         `json:"err,omitempty"`
}

func (c *cachedTranslator) Name() string { return c.inner.Name() }

func (c *cachedTranslator) Translate(ctx context.Context, text string) (qassist.Answer, error) {
	c.mu.Lock()
	hit, ok := c.cache[text]
	c.mu.Unlock()
	if !ok {
		a, err := c.inner.Translate(ctx, text)
		hit = cachedAnswer{A: a}
		if err != nil {
			hit.Err = err.Error()
		}
		c.mu.Lock()
		c.cache[text] = hit
		c.mu.Unlock()
	}
	if hit.Err != "" {
		return hit.A, fmt.Errorf("%s", hit.Err)
	}
	return hit.A, nil
}

func cachePath(model string) string {
	return filepath.Join("data/rollout-cache", strings.NewReplacer("/", "_", ":", "_").Replace(model)+".json")
}

func loadCache(t qassist.Translator) *cachedTranslator {
	c := &cachedTranslator{inner: t, cache: map[string]cachedAnswer{}}
	if b, err := os.ReadFile(cachePath(t.Name())); err == nil {
		json.Unmarshal(b, &c.cache)
	}
	return c
}

func (c *cachedTranslator) save() error {
	os.MkdirAll("data/rollout-cache", 0o755)
	c.mu.Lock()
	defer c.mu.Unlock()
	b, _ := json.Marshal(c.cache)
	return os.WriteFile(cachePath(c.Name()), b, 0o644)
}

// warm fills the cache for every text, with a few requests in flight.
func (c *cachedTranslator) warm(ctx context.Context, texts []string, workers int) {
	jobs := make(chan string)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for t := range jobs {
				c.Translate(ctx, t)
			}
		}()
	}
	start := time.Now()
	for i, t := range texts {
		jobs <- t
		if (i+1)%200 == 0 {
			fmt.Fprintf(os.Stderr, "  warm %s: %d/%d %.0fs\n", c.Name(), i+1, len(texts), time.Since(start).Seconds())
		}
	}
	close(jobs)
	wg.Wait()
}

type trafficReq struct {
	Text, Gold, Shape string
}

// cmdRollout replays query-assist traffic through the rollout controller:
// the incumbent (big model) against the candidate (cascade: fine-tuned
// small model, falling back to the big one). It prints the stage timeline
// and, because the replay has gold answers, what users actually got.
func cmdRollout(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("rollout", flag.ExitOnError)
	candURL := fs.String("candidate", "http://localhost:6073", "small model server (llama-server)")
	candName := fs.String("candidate-name", "qmodel-1.5b-Q8_0", "small model name")
	incURL := fs.String("incumbent", "http://localhost:6076", "big model server (mlx_lm.server)")
	incRemote := fs.String("incumbent-model", "mlx-community/Qwen2.5-7B-Instruct-4bit", "big model id")
	scenario := fs.String("traffic", "healthy", "healthy | shift (or-queries arrive halfway)")
	n := fs.Int("n", 4000, "requests to replay")
	seed := fs.Int64("seed", 7, "traffic seed")
	out := fs.String("out", "", "write the timeline as JSON here")
	pace := fs.Duration("pace", 0, "sleep between requests (to spread metrics over time)")
	// One at a time by default, so recorded latencies are single-request
	// latencies, not latencies under the warm-up's own load.
	judge := fs.Float64("judge", 0.5, "share of disagreements sent to the judge (gold answers stand in for an LLM judge)")
	warmWorkers := fs.Int("warm-workers", 1, "concurrent requests while filling the cache")
	fs.Parse(reorder(args))

	split, err := readJSONL[qgen.Example]("data/qgen/split.jsonl")
	if err != nil {
		return err
	}
	shapeOf := map[string]string{}
	for _, e := range split {
		shapeOf[e.ID] = e.Shape
	}
	var normal, orq []trafficReq
	for _, sp := range []string{"valid", "test"} {
		exs, err := loadChat(sp)
		if err != nil {
			return err
		}
		for _, e := range exs {
			r := trafficReq{Text: e.Messages[1].Content, Gold: e.Messages[2].Content, Shape: shapeOf[e.ID]}
			if r.Shape == "or_terms" {
				orq = append(orq, r)
			} else {
				normal = append(normal, r)
			}
		}
	}

	sys, shots := systemPrompt(), fewShots(8)
	small := loadCache(smallModel(*candURL, *candName, true))
	small.inner.(*qassist.Chat).Provider = "llama.cpp"
	big := loadCache(&qassist.Chat{BaseURL: *incURL, Model: "qwen2.5-7b-instruct-4bit", Remote: *incRemote,
		System: sys, Shots: shots, Provider: "mlx"})
	var texts []string
	for _, r := range append(append([]trafficReq{}, normal...), orq...) {
		texts = append(texts, r.Text)
	}
	fmt.Fprintf(os.Stderr, "warming caches for %d unique requests\n", len(texts))
	small.warm(ctx, texts, *warmWorkers)
	big.warm(ctx, texts, *warmWorkers)
	if err := small.save(); err != nil {
		return err
	}
	if err := big.save(); err != nil {
		return err
	}

	fsets := newFileSets("http://localhost:6070")
	search := func(ctx context.Context, q string) (int, error) {
		s := fsets.get(ctx, q)
		if s == nil {
			return 0, fmt.Errorf("search failed")
		}
		return len(s), nil
	}
	cascade := &qassist.Cascade{Small: small, Big: big, Policy: qassist.DefaultPolicy, Search: search}
	ctl := rollout.New(rollout.DefaultConfig)
	m := telemetry.M()

	rng := rand.New(rand.NewSource(*seed))
	type seg struct {
		reqs, cand, ok, esc, shadowed, agree int
		judged, won, lost                    int
		ifInc, ifCand                        int // counterfactual: one arm served everything
		percent                              int
	}
	segs := []*seg{}
	const segSize = 250
	start := time.Now()
	for i := 0; i < *n; i++ {
		pool := normal
		if *scenario == "shift" && i >= *n/2 && rng.Float64() < 0.6 {
			pool = orq
		}
		req := pool[rng.Intn(len(pool))]
		key := fmt.Sprintf("user-%d", rng.Intn(2000))
		if i%segSize == 0 {
			segs = append(segs, &seg{percent: ctl.Percent()})
		}
		sg := segs[len(segs)-1]
		sg.reqs++

		useCand := ctl.UseCandidate(key)
		shadow := ctl.Shadow()
		needInc := !useCand || shadow || ctl.ShadowCanary(key)
		needCand := useCand || shadow

		rctx, span := telemetry.Tracer().Start(ctx, "qassist.request")
		var incAns qassist.Answer
		var incFiles map[string]bool
		var incErr error
		if needInc {
			incAns, incErr = big.Translate(rctx, req.Text)
			if incErr == nil {
				incFiles = fsets.get(rctx, incAns.Query)
			}
			bad := incErr != nil || incFiles == nil || len(incFiles) == 0
			ctl.Observe(rollout.Outcome{Candidate: false, Bad: bad, Ms: incAns.Ms})
			outcome := "ok"
			if bad {
				outcome = "bad"
			}
			m.Requests.Add(rctx, 1, metric.WithAttributes(attribute.String("arm", "incumbent"),
				attribute.String("outcome", outcome), attribute.Bool("served", !useCand || shadow), attribute.String("reason", "")))
			m.Duration.Record(rctx, incAns.Ms/1000, metric.WithAttributes(attribute.String("arm", "incumbent")))
		}
		var served map[string]bool
		if needCand {
			res, cerr := cascade.Translate(rctx, req.Text)
			var cf map[string]bool
			if cerr == nil {
				cf = fsets.get(rctx, res.Answer.Query)
			}
			bad := cerr != nil || cf == nil || len(cf) == 0
			o := rollout.Outcome{Candidate: true, Bad: bad, Escalated: res.Escalated, Ms: res.Ms}
			if needInc {
				ag := sameSet(cf, incFiles) || (cf != nil && incFiles != nil && len(cf) == 0 && len(incFiles) == 0)
				o.Agree = &ag
				sg.shadowed++
				sg.agree += b2i(ag)
				verdict := ""
				if !ag && float64(rng.Intn(1000)) < *judge*1000 {
					// The replay knows the gold answer, so it plays the judge.
					// In production: an LLM judge or a person on a sample.
					gold := fsets.get(rctx, req.Gold)
					candOK, incOK := sameSet(cf, gold), sameSet(incFiles, gold)
					switch {
					case candOK && !incOK:
						verdict = rollout.VerdictCandidate
					case incOK && !candOK:
						verdict = rollout.VerdictIncumbent
					default:
						verdict = rollout.VerdictNeither
					}
					o.Verdict = verdict
					sg.judged++
					sg.won += b2i(verdict == rollout.VerdictCandidate)
					sg.lost += b2i(verdict == rollout.VerdictIncumbent)
				}
				m.Agreement.Add(rctx, 1, metric.WithAttributes(attribute.Bool("agree", ag), attribute.String("verdict", verdict)))
			}
			if ev := ctl.Observe(o); ev != nil {
				m.Events.Add(rctx, 1, metric.WithAttributes(attribute.String("kind", ev.Kind)))
				fmt.Printf("  request %5d  %-8s %3d%% -> %3d%%  %s\n", i+1, ev.Kind, ev.From, ev.To, ev.Why)
			}
			outcome := "ok"
			if bad {
				outcome = "bad"
			}
			m.Requests.Add(rctx, 1, metric.WithAttributes(attribute.String("arm", "candidate"),
				attribute.String("outcome", outcome), attribute.Bool("served", useCand && !shadow), attribute.String("reason", res.Reason)))
			m.Duration.Record(rctx, res.Ms/1000, metric.WithAttributes(attribute.String("arm", "candidate")))
			if useCand && !shadow {
				served = cf
				sg.cand++
				sg.esc += b2i(res.Escalated)
			}
		}
		if served == nil {
			served = incFiles
		}
		gold := fsets.get(rctx, req.Gold)
		sg.ok += b2i(sameSet(served, gold))
		// Counterfactuals from the cache, for the report only (the controller
		// never sees them): what if one arm had served everything?
		if a, err := big.Translate(ctx, req.Text); err == nil {
			sg.ifInc += b2i(sameSet(fsets.get(ctx, a.Query), gold))
		}
		if r, err := cascade.Translate(context.WithoutCancel(ctx), req.Text); err == nil {
			sg.ifCand += b2i(sameSet(fsets.get(ctx, r.Answer.Query), gold))
		}
		span.SetAttributes(attribute.Bool("sleuth.candidate", useCand && !shadow), attribute.Bool("sleuth.shadow", shadow),
			attribute.Int("sleuth.rollout_percent", ctl.Percent()))
		span.End()
		m.Percent.Record(ctx, int64(ctl.Percent()))
		if *pace > 0 {
			time.Sleep(*pace)
		}
	}

	fmt.Printf("\n%-12s %8s %8s %10s %10s %12s %10s %8s %8s\n", "requests", "stage", "cand %", "escalated", "agreement", "judged w/l", "served ok", "if inc", "if cand")
	for i, s := range segs {
		stage := fmt.Sprintf("%d%%", s.percent)
		if s.percent == 0 {
			stage = "shadow/0"
		}
		ag, esc := "-", "-"
		if s.shadowed > 0 {
			ag = fmt.Sprintf("%.2f", float64(s.agree)/float64(s.shadowed))
		}
		if s.cand > 0 {
			esc = fmt.Sprintf("%.2f", float64(s.esc)/float64(s.cand))
		}
		wl := "-"
		if s.judged > 0 {
			wl = fmt.Sprintf("%d/%d", s.won, s.lost)
		}
		fmt.Printf("%5d-%-6d %8s %8.2f %10s %10s %12s %10.3f %8.3f %8.3f\n", i*segSize+1, i*segSize+s.reqs, stage,
			float64(s.cand)/float64(s.reqs), esc, ag, wl, float64(s.ok)/float64(s.reqs),
			float64(s.ifInc)/float64(s.reqs), float64(s.ifCand)/float64(s.reqs))
	}
	fmt.Printf("\nfinal stage %d%%, rolled back: %v, %.1fs\n", ctl.Percent(), ctl.RolledBack(), time.Since(start).Seconds())
	if *out != "" {
		b, _ := json.MarshalIndent(ctl.Events(), "", "  ")
		return os.WriteFile(*out, b, 0o644)
	}
	return nil
}
