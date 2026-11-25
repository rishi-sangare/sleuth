// Package chunks cuts the corpus into function-sized pieces for embedding.
//
// Chunk boundaries come from the SCIP code graph we already have: every
// definition of a function, method or type that has an enclosing range (its
// whole body). That gives the same chunks for Go and TypeScript without a
// separate parser, and every chunk maps back to a real symbol.
package chunks

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rishi-sangare/sleuth/internal/files"
)

// Chunk is one embeddable piece of code.
type Chunk struct {
	ID    int64  `json:"id"`
	Repo  string `json:"repo"`
	Path  string `json:"path"`
	Start int    `json:"start"` // 1-based, inclusive
	End   int    `json:"end"`
	Name  string `json:"name"`
	Kind  string `json:"kind"`
	Text  string `json:"text"` // what gets embedded
}

// Limits keep chunks inside the embedding model's window (512 tokens is
// about 60 lines of Go). Long bodies keep their head: the signature, doc
// comment and first lines carry most of the meaning.
const (
	MaxLines = 60
	MaxChars = 2400
	MinLines = 3 // one-liners are mostly getters; noise for search
)

// skipPath matches files we never chunk: tests, fixtures, vendored and
// generated code (same spirit as the eval's gold-file rules).
const skipPath = `(_test\.go$|\.test\.[jt]sx?$|\.spec\.[jt]sx?$|(^|/)(testdata|test|tests|e2e|__tests__|fixtures?)/|(^|/)vendor/|node_modules/|zz_generated|\.pb\.go$|_generated\.go$|\.d\.ts$)`

// Export streams every chunk to emit, in a stable order (so IDs are stable
// across runs on the same data).
func Export(ctx context.Context, db *pgxpool.Pool, fs *files.Store, emit func(Chunk) error) (int, error) {
	rows, err := db.Query(ctx, `
		SELECT r.name, d.path, o.enclosing_start + 1, o.enclosing_end + 1, s.display_name, s.kind
		FROM occurrences o
		JOIN symbols s   ON s.id = o.symbol_id
		JOIN documents d ON d.id = o.document_id
		JOIN repos r     ON r.id = d.repo_id
		WHERE o.is_definition
		  AND o.enclosing_start IS NOT NULL
		  AND o.enclosing_end - o.enclosing_start + 1 >= $1
		  AND (s.kind IN ('Method','Function','Type','Struct','Interface','Class','TypeAlias','Constructor')
		       OR (d.language ILIKE 'typescript%' AND s.kind IN ('Term','Variable')))
		  AND d.path !~ $2
		ORDER BY r.name, d.path, o.enclosing_start`, MinLines, skipPath)
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	type def struct {
		repo, path, name, kind string
		start, end             int
	}
	var defs []def
	for rows.Next() {
		var d def
		if err := rows.Scan(&d.repo, &d.path, &d.start, &d.end, &d.name, &d.kind); err != nil {
			return 0, err
		}
		defs = append(defs, d)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}

	var id int64
	lastKey := ""
	for _, d := range defs {
		// Several symbols can share one body range (e.g. a type and its
		// constructor alias); keep one chunk per range.
		key := fmt.Sprintf("%s/%s:%d-%d", d.repo, d.path, d.start, d.end)
		if key == lastKey {
			continue
		}
		lastKey = key
		end := min(d.end, d.start+MaxLines-1)
		ex, err := fs.Read(d.repo, d.path, d.start, end)
		if err != nil {
			continue // file missing from the checkout; skip rather than fail the export
		}
		var b strings.Builder
		// The header gives the model the file path and symbol, which carry a
		// lot of meaning ("pkg/kubelet/eviction/...") the body alone lacks.
		fmt.Fprintf(&b, "%s/%s\n%s %s\n", d.repo, d.path, strings.ToLower(d.kind), d.name)
		for _, l := range ex.Lines {
			if b.Len() > MaxChars {
				break
			}
			b.WriteString(l)
			b.WriteByte('\n')
		}
		id++
		c := Chunk{ID: id, Repo: d.repo, Path: d.path, Start: d.start, End: d.end, Name: d.name, Kind: d.kind, Text: b.String()}
		if err := emit(c); err != nil {
			return int(id), err
		}
	}
	return int(id), nil
}
