// Package retrieve ranks files for a natural-language query in three ways:
//
//   - Keyword: Zoekt BM25 over identifiers and words pulled from the query.
//   - Dense: the query embedded with Qwen3-Embedding, nearest function chunks
//     from pgvector, rolled up to files.
//   - Hybrid: both lists merged with reciprocal rank fusion (RRF).
//
// RRF needs no score calibration between the two systems: each list
// contributes 1/(k + rank) per file. It's the standard first thing to try
// before a learned reranker, and it's what the nls_search tool uses.
package retrieve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rishi-sangare/sleuth/internal/zoekt"
)

// Hit is one ranked file, with the chunks that matched (dense) when known.
type Hit struct {
	Repo   string
	Path   string
	Score  float64
	Chunks []ChunkHit // best first; empty for keyword-only hits
}

// ChunkHit is one matched function/type body.
type ChunkHit struct {
	Name       string
	Kind       string
	Start, End int
	Similarity float64
}

// Embedder turns text into vectors via embed/server.py.
type Embedder struct {
	URL  string // http://localhost:6071
	HTTP *http.Client
}

// ErrEmbedderDown is returned when the embedding server isn't reachable.
var ErrEmbedderDown = errors.New("embedding server unreachable (start embed/server.py)")

// EmbedQuery embeds one search query.
func (e *Embedder) EmbedQuery(ctx context.Context, q string) ([]float32, error) {
	body, _ := json.Marshal(map[string]any{"texts": []string{q}, "query": true})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(e.URL, "/")+"/embed", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	hc := e.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 20 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrEmbedderDown, err)
	}
	defer resp.Body.Close()
	var out struct {
		Vectors [][]float32 `json:"vectors"`
		Error   string      `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK || len(out.Vectors) != 1 {
		return nil, fmt.Errorf("embed: HTTP %d %s", resp.StatusCode, out.Error)
	}
	return out.Vectors[0], nil
}

// Retriever holds the backends.
type Retriever struct {
	Zoekt    *zoekt.Client
	DB       *pgxpool.Pool
	Embedder *Embedder
}

// Options narrow a search.
type Options struct {
	Repo  string // "" = all repos
	Limit int    // files returned (default 10)
}

// Keyword ranks files with Zoekt BM25 using terms pulled from q.
func (r *Retriever) Keyword(ctx context.Context, q string, terms []string, o Options) ([]Hit, error) {
	if len(terms) == 0 {
		return nil, nil
	}
	quoted := make([]string, len(terms))
	for i, t := range terms {
		quoted[i] = regexp.QuoteMeta(t)
	}
	zq := "(" + strings.Join(quoted, " or ") + `) -file:(^|/)vendor/ -file:_test\.go$ -file:\.(test|spec)\.[jt]sx?$ -file:(^|/)(test|tests|testdata|e2e|__tests__)/ file:\.(go|ts|tsx|js|mjs)$`
	if o.Repo != "" {
		zq = "repo:^" + regexp.QuoteMeta(o.Repo) + "$ " + zq
	}
	res, err := r.Zoekt.Search(ctx, zq, &zoekt.Options{MaxDocDisplayCount: max(o.Limit*2, 20), UseBM25Scoring: true, MaxWallTime: 10 * time.Second})
	if err != nil {
		return nil, err
	}
	hits := make([]Hit, 0, len(res.Files))
	for _, f := range res.Files {
		hits = append(hits, Hit{Repo: f.Repository, Path: f.FileName, Score: f.Score})
	}
	return hits, nil
}

// Dense ranks files by their best-matching chunk.
func (r *Retriever) Dense(ctx context.Context, q string, o Options) ([]Hit, error) {
	vec, err := r.Embedder.EmbedQuery(ctx, q)
	if err != nil {
		return nil, err
	}
	lit := vectorLiteral(vec)
	// Pull more chunks than files wanted: several chunks often come from the
	// same file. ef_search trades recall for speed in the HNSW index.
	tx, err := r.DB.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SET LOCAL hnsw.ef_search = 200`); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `
		SELECT repo, path, name, kind, start_line, end_line, 1 - (embedding <=> $1::halfvec) AS sim
		FROM chunks
		WHERE ($2 = '' OR repo = $2)
		ORDER BY embedding <=> $1::halfvec
		LIMIT 150`, lit, o.Repo)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byFile := map[string]*Hit{}
	var order []string
	for rows.Next() {
		var c ChunkHit
		var repo, path string
		if err := rows.Scan(&repo, &path, &c.Name, &c.Kind, &c.Start, &c.End, &c.Similarity); err != nil {
			return nil, err
		}
		k := repo + "/" + path
		h, ok := byFile[k]
		if !ok {
			h = &Hit{Repo: repo, Path: path, Score: c.Similarity}
			byFile[k] = h
			order = append(order, k)
		}
		if len(h.Chunks) < 3 {
			h.Chunks = append(h.Chunks, c)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]Hit, 0, len(order))
	for _, k := range order { // already in best-chunk order
		out = append(out, *byFile[k])
	}
	return out, nil
}

// RRFK is the reciprocal rank fusion constant (60 is the value from the
// original paper and the usual default).
const RRFK = 60

// Hybrid merges keyword and dense rankings with RRF. If one side fails (for
// example the embedding server is down) it returns the other side's ranking
// and the error, so callers can degrade instead of failing.
func (r *Retriever) Hybrid(ctx context.Context, q string, terms []string, o Options) ([]Hit, error) {
	kw, kerr := r.Keyword(ctx, q, terms, o)
	dn, derr := r.Dense(ctx, q, o)
	switch {
	case kerr != nil && derr != nil:
		return nil, fmt.Errorf("keyword: %v; dense: %v", kerr, derr)
	case derr != nil:
		return limit(kw, o.Limit), fmt.Errorf("dense search unavailable, keyword only: %w", derr)
	case kerr != nil:
		return limit(dn, o.Limit), fmt.Errorf("keyword search unavailable, dense only: %w", kerr)
	}
	return limit(Fuse(kw, dn), o.Limit), nil
}

// Fuse combines rankings with reciprocal rank fusion.
func Fuse(lists ...[]Hit) []Hit {
	score := map[string]float64{}
	keep := map[string]Hit{}
	for _, l := range lists {
		for rank, h := range l {
			k := h.Repo + "/" + h.Path
			score[k] += 1 / float64(RRFK+rank+1)
			if prev, ok := keep[k]; !ok || len(h.Chunks) > len(prev.Chunks) {
				keep[k] = h
			}
		}
	}
	out := make([]Hit, 0, len(keep))
	for k, h := range keep {
		h.Score = score[k]
		out = append(out, h)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		return out[i].Repo+out[i].Path < out[j].Repo+out[j].Path
	})
	return out
}

func limit(h []Hit, n int) []Hit {
	if n <= 0 {
		n = 10
	}
	if len(h) > n {
		return h[:n]
	}
	return h
}

func vectorLiteral(v []float32) string {
	var b strings.Builder
	b.WriteByte('[')
	for i, x := range v {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, "%.6f", x)
	}
	b.WriteByte(']')
	return b.String()
}
