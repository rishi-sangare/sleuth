package eval

import (
	"context"
	"time"

	"github.com/rishi-sangare/sleuth/internal/evalset"
	"github.com/rishi-sangare/sleuth/internal/retrieve"
)

// queryText is what the retrieval systems see: the issue title plus the start
// of the body. The embedding model reads at most 512 tokens anyway.
func queryText(it evalset.Item) string {
	body := it.Body
	if len(body) > 1500 {
		body = body[:1500]
	}
	return it.Title + "\n\n" + body
}

// Dense ranks files by embedding similarity of their best function chunk.
type Dense struct{ R *retrieve.Retriever }

func (Dense) Name() string { return "dense" }

func (s Dense) Predict(ctx context.Context, it evalset.Item) Prediction {
	start := time.Now()
	hits, err := s.R.Dense(ctx, queryText(it), retrieve.Options{Repo: it.Repo, Limit: 20})
	return toPrediction(it, hits, err, start)
}

// Hybrid merges BM25 and dense with reciprocal rank fusion.
type Hybrid struct{ R *retrieve.Retriever }

func (Hybrid) Name() string { return "hybrid" }

func (s Hybrid) Predict(ctx context.Context, it evalset.Item) Prediction {
	start := time.Now()
	hits, err := s.R.Hybrid(ctx, queryText(it), retrieve.Keywords(it.Title+"\n"+it.Body, 12), retrieve.Options{Repo: it.Repo, Limit: 20})
	return toPrediction(it, hits, err, start)
}

func toPrediction(it evalset.Item, hits []retrieve.Hit, err error, start time.Time) Prediction {
	p := Prediction{ID: it.ID, Repo: it.Repo, Millis: time.Since(start).Milliseconds()}
	if err != nil {
		p.Error = err.Error()
	}
	for _, h := range hits {
		p.Ranked = append(p.Ranked, h.Path)
	}
	return p
}
