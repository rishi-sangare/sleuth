// Package eval scores systems on the localization set and reports metrics
// with bootstrap confidence intervals.
package eval

import (
	"math"
	"math/rand"
	"sort"
)

// Prediction is one system's ranked files for one item, plus what it cost.
type Prediction struct {
	ID      string   `json:"id"`
	Repo    string   `json:"repo"`
	Ranked  []string `json:"ranked"` // repo-relative paths, best first
	CostUSD float64  `json:"cost_usd,omitempty"`
	Steps   int      `json:"steps,omitempty"`
	Millis  int64    `json:"millis"`
	Outcome string   `json:"outcome,omitempty"`
	RunID   int64    `json:"run_id,omitempty"`
	Error   string   `json:"error,omitempty"`
}

// Scores are per-item metric values (0 or 1, except recall and RR).
type Scores struct {
	AccAt1, AccAt5, AccAt10 float64 // all gold files in the top k
	AnyAt5                  float64 // at least one gold file in the top 5
	RecallAt5, RecallAt10   float64 // fraction of gold files in the top k
	RR                      float64 // 1 / rank of the first gold file
}

// Score compares a ranking against the gold files. Duplicates in the
// ranking are ignored after their first occurrence.
func Score(ranked, gold []string) Scores {
	g := map[string]bool{}
	for _, x := range gold {
		g[x] = true
	}
	var s Scores
	seen := map[string]bool{}
	hits := 0
	rank := 0
	for _, f := range ranked {
		if seen[f] {
			continue
		}
		seen[f] = true
		rank++
		if g[f] {
			hits++
			if s.RR == 0 {
				s.RR = 1 / float64(rank)
			}
		}
		n := float64(hits) / float64(len(gold))
		switch rank {
		case 1:
			s.AccAt1 = b(hits == len(gold))
		case 5:
			s.AccAt5, s.RecallAt5, s.AnyAt5 = b(hits == len(gold)), n, b(hits > 0)
		case 10:
			s.AccAt10, s.RecallAt10 = b(hits == len(gold)), n
		}
	}
	// Rankings shorter than k keep their final values for the larger ks.
	final := float64(hits) / float64(len(gold))
	if rank < 1 {
		s.AccAt1 = 0
	}
	if rank < 5 {
		s.AccAt5, s.RecallAt5, s.AnyAt5 = b(hits == len(gold) && hits > 0), final, b(hits > 0)
		if rank < 1 {
			s.AccAt5 = 0
		}
	}
	if rank < 10 {
		s.AccAt10, s.RecallAt10 = b(hits == len(gold) && hits > 0), final
	}
	return s
}

func b(v bool) float64 {
	if v {
		return 1
	}
	return 0
}

// Metric names in report order.
var Metrics = []string{"Acc@1", "Acc@5", "Acc@10", "Any@5", "Recall@5", "Recall@10", "MRR"}

// Get returns a named metric.
func (s Scores) Get(name string) float64 {
	switch name {
	case "Acc@1":
		return s.AccAt1
	case "Acc@5":
		return s.AccAt5
	case "Acc@10":
		return s.AccAt10
	case "Any@5":
		return s.AnyAt5
	case "Recall@5":
		return s.RecallAt5
	case "Recall@10":
		return s.RecallAt10
	case "MRR":
		return s.RR
	}
	return math.NaN()
}

// Interval is a mean with a 95% bootstrap confidence interval.
type Interval struct{ Mean, Lo, Hi float64 }

// Bootstrap resamples whole repos (not items), because items from one repo
// are correlated: a system that's good at kubernetes is good at most
// kubernetes questions. Resampling items would give intervals that are too
// narrow. values[repo] holds that repo's per-item values.
func Bootstrap(values map[string][]float64, iters int, seed int64) Interval {
	repos := make([]string, 0, len(values))
	var all []float64
	for r, v := range values {
		repos = append(repos, r)
		all = append(all, v...)
	}
	sort.Strings(repos)
	if len(all) == 0 {
		return Interval{}
	}
	rng := rand.New(rand.NewSource(seed))
	means := make([]float64, iters)
	for i := range means {
		var sum float64
		var n int
		for range repos {
			v := values[repos[rng.Intn(len(repos))]]
			for _, x := range v {
				sum += x
			}
			n += len(v)
		}
		if n > 0 {
			means[i] = sum / float64(n)
		}
	}
	sort.Float64s(means)
	return Interval{Mean: mean(all), Lo: means[int(0.025*float64(iters))], Hi: means[int(0.975*float64(iters))-1]}
}

func mean(v []float64) float64 {
	var s float64
	for _, x := range v {
		s += x
	}
	return s / float64(len(v))
}
