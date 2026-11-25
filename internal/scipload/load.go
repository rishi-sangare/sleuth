// Package scipload copies SCIP indexes into Postgres.
//
// A SCIP file is a stream of documents; each document lists every symbol
// occurrence in one source file. We stream it (kubernetes produces hundreds
// of MB), buffer rows in memory, and flush them in batches with COPY into
// temporary staging tables. Each flush then moves the batch into the real
// tables with three set-based INSERTs. That is much faster than inserting
// row by row, and the staging step is where duplicates are resolved.
package scipload

import (
	"context"
	"fmt"
	"io"
	"os"
	"path"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/scip-code/scip/bindings/go/scip"
)

// File is one SCIP index plus where its module lives inside the repo.
// scip-go writes paths relative to the module, so Prefix ("server" for
// etcd/server) is added back to make them relative to the repo root.
type File struct {
	Path   string
	Prefix string // "" for the repo root
}

// Repo identifies the repo being loaded.
type Repo struct {
	Name, Tag, Commit string
}

// Stats reports what one load did. Skipped counts occurrences with no usable
// range; a non-zero value means the indexer output changed shape.
type Stats struct {
	Documents, Occurrences, Definitions, Skipped int
}

const batchOccurrences = 200_000

// LoadRepo replaces everything stored for repo with the given SCIP files, in
// one transaction: a failed load leaves the previous data untouched.
func LoadRepo(ctx context.Context, pool *pgxpool.Pool, repo Repo, files []File) (Stats, error) {
	var st Stats
	tx, err := pool.Begin(ctx)
	if err != nil {
		return st, err
	}
	defer tx.Rollback(ctx) // no-op after Commit

	var repoID int
	err = tx.QueryRow(ctx, `
		INSERT INTO repos (name, tag, commit) VALUES ($1, $2, $3)
		ON CONFLICT (name) DO UPDATE SET tag = EXCLUDED.tag, commit = EXCLUDED.commit
		RETURNING id`, repo.Name, repo.Tag, repo.Commit).Scan(&repoID)
	if err != nil {
		return st, err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM documents WHERE repo_id = $1`, repoID); err != nil {
		return st, err
	}
	if _, err := tx.Exec(ctx, `
		CREATE TEMP TABLE stage_doc (path text, language text) ON COMMIT DROP;
		CREATE TEMP TABLE stage_sym (symbol text, symbol_key text, display_name text, kind text, documentation text) ON COMMIT DROP;
		CREATE TEMP TABLE stage_occ (path text, symbol text, sl int, sc int, el int, ec int, is_def bool, es int, ee int) ON COMMIT DROP;
	`); err != nil {
		return st, err
	}

	b := &batch{repoID: repoID, repoName: repo.Name, syms: map[string]symRow{}}
	for _, f := range files {
		r, err := os.Open(f.Path)
		if err != nil {
			return st, err
		}
		visitor := scip.IndexVisitor{
			VisitDocument: func(ctx context.Context, d *scip.Document) error {
				b.addDocument(f.Prefix, d)
				if len(b.occs) >= batchOccurrences {
					return b.flush(ctx, tx, &st)
				}
				return nil
			},
			VisitExternalSymbol: func(_ context.Context, si *scip.SymbolInformation) error {
				b.addSymbolInfo(si, "")
				return nil
			},
		}
		err = visitor.ParseStreaming(ctx, r)
		r.Close()
		if err != nil {
			return st, fmt.Errorf("parse %s: %w", f.Path, err)
		}
	}
	if err := b.flush(ctx, tx, &st); err != nil {
		return st, err
	}
	st.Skipped = b.skipped
	if st.Documents > 0 && st.Occurrences == 0 {
		return st, fmt.Errorf("%s: %d documents but 0 occurrences; refusing to store an empty code graph", repo.Name, st.Documents)
	}
	return st, tx.Commit(ctx)
}

// Load is LoadRepo for a single reader; used by tests.
func Load(ctx context.Context, pool *pgxpool.Pool, repo Repo, r io.Reader) (Stats, error) {
	tmp, err := os.CreateTemp("", "sleuth-*.scip")
	if err != nil {
		return Stats{}, err
	}
	defer os.Remove(tmp.Name())
	if _, err := io.Copy(tmp, r); err != nil {
		return Stats{}, err
	}
	tmp.Close()
	return LoadRepo(ctx, pool, repo, []File{{Path: tmp.Name()}})
}

type symRow struct {
	key, name, kind, doc string
}

type batch struct {
	repoID   int
	repoName string
	docs     [][]any
	syms     map[string]symRow
	occs     [][]any
	skipped  int
}

func (b *batch) addDocument(prefix string, d *scip.Document) {
	p := d.RelativePath
	if prefix != "" {
		p = path.Join(prefix, p)
	}
	b.docs = append(b.docs, []any{p, d.Language})
	for _, si := range d.Symbols {
		b.addSymbolInfo(si, p)
	}
	for _, o := range d.Occurrences {
		if o.Symbol == "" {
			continue
		}
		// SourceRange reads both the newer typed_range field and the older
		// flat range field. (Reading o.Range directly returned nothing for
		// scip-go output, which uses typed_range.)
		rng, ok := o.SourceRange()
		if !ok {
			b.skipped++ // counted and reported, never silently dropped
			continue
		}
		sym := b.qualify(o.Symbol, p)
		b.ensureSymbol(sym, o.Symbol)
		isDef := o.SymbolRoles&int32(scip.SymbolRole_Definition) != 0
		var es, ee any // NULL unless the indexer gave an enclosing range
		if er, ok := o.EnclosingSourceRange(); ok {
			es, ee = int(er.Start.Line), int(er.End.Line)
		}
		b.occs = append(b.occs, []any{p, sym,
			int(rng.Start.Line), int(rng.Start.Character), int(rng.End.Line), int(rng.End.Character),
			isDef, es, ee})
	}
}

// qualify makes local symbols ("local 12") unique per file, since the same
// local number means different things in different files.
func (b *batch) qualify(sym, docPath string) string {
	if scip.IsLocalSymbol(sym) {
		return sym + " " + b.repoName + "/" + docPath
	}
	return sym
}

func (b *batch) addSymbolInfo(si *scip.SymbolInformation, docPath string) {
	if si.Symbol == "" {
		return
	}
	sym := b.qualify(si.Symbol, docPath)
	row := b.ensureSymbol(sym, si.Symbol)
	if si.DisplayName != "" {
		row.name = si.DisplayName
	}
	if si.Kind != scip.SymbolInformation_UnspecifiedKind {
		row.kind = si.Kind.String()
	}
	if len(si.Documentation) > 0 {
		doc := strings.Join(si.Documentation, "\n")
		if len(doc) > 2000 {
			doc = doc[:2000]
		}
		row.doc = doc
	}
	b.syms[sym] = row
}

// ensureSymbol records a symbol with a name, kind and cross-repo key derived
// from the symbol string itself, so symbols without SymbolInformation still
// get sensible values.
func (b *batch) ensureSymbol(sym, raw string) symRow {
	if row, ok := b.syms[sym]; ok {
		return row
	}
	row := symRow{}
	if !scip.IsLocalSymbol(raw) {
		if parsed, err := scip.ParseSymbol(raw); err == nil {
			row.key = Key(parsed)
			if n := len(parsed.Descriptors); n > 0 {
				last := parsed.Descriptors[n-1]
				row.name = last.Name
				row.kind = strings.TrimPrefix(last.Suffix.String(), "Descriptor_")
			}
		}
	} else {
		row.kind = "Local"
	}
	b.syms[sym] = row
	return row
}

// Key is the symbol with its package version removed (see schema.sql).
func Key(s *scip.Symbol) string {
	f := scip.VerboseSymbolFormatter
	f.IncludePackageVersion = func(string) bool { return false }
	return f.FormatSymbol(s)
}

func (b *batch) flush(ctx context.Context, tx pgx.Tx, st *Stats) error {
	if len(b.docs) == 0 && len(b.occs) == 0 && len(b.syms) == 0 {
		return nil
	}
	symRows := make([][]any, 0, len(b.syms))
	for sym, r := range b.syms {
		var key any
		if r.key != "" {
			key = r.key
		}
		symRows = append(symRows, []any{sym, key, r.name, r.kind, r.doc})
	}
	copies := []struct {
		table string
		cols  []string
		rows  [][]any
	}{
		{"stage_doc", []string{"path", "language"}, b.docs},
		{"stage_sym", []string{"symbol", "symbol_key", "display_name", "kind", "documentation"}, symRows},
		{"stage_occ", []string{"path", "symbol", "sl", "sc", "el", "ec", "is_def", "es", "ee"}, b.occs},
	}
	for _, c := range copies {
		if _, err := tx.CopyFrom(ctx, pgx.Identifier{c.table}, c.cols, pgx.CopyFromRows(c.rows)); err != nil {
			return fmt.Errorf("copy %s: %w", c.table, err)
		}
	}
	steps := []string{
		`INSERT INTO documents (repo_id, path, language)
		   SELECT DISTINCT ON (path) $1::int, path, language FROM stage_doc
		   ON CONFLICT (repo_id, path) DO NOTHING`,
		// Keep the richest information we have seen for each symbol.
		`INSERT INTO symbols (symbol, symbol_key, display_name, kind, documentation)
		   SELECT symbol, symbol_key, display_name, kind, documentation FROM stage_sym
		   ON CONFLICT (symbol) DO UPDATE SET
		     display_name  = CASE WHEN EXCLUDED.display_name  <> '' THEN EXCLUDED.display_name  ELSE symbols.display_name  END,
		     kind          = CASE WHEN EXCLUDED.kind          <> '' THEN EXCLUDED.kind          ELSE symbols.kind          END,
		     documentation = CASE WHEN EXCLUDED.documentation <> '' THEN EXCLUDED.documentation ELSE symbols.documentation END`,
		`INSERT INTO occurrences (document_id, symbol_id, start_line, start_col, end_line, end_col, is_definition, enclosing_start, enclosing_end)
		   SELECT d.id, s.id, o.sl, o.sc, o.el, o.ec, o.is_def, o.es, o.ee
		   FROM stage_occ o
		   JOIN documents d ON d.repo_id = $1::int AND d.path = o.path
		   JOIN symbols   s ON s.symbol = o.symbol`,
	}
	for i, q := range steps {
		var err error
		if strings.Contains(q, "$1") {
			_, err = tx.Exec(ctx, q, b.repoID)
		} else {
			_, err = tx.Exec(ctx, q)
		}
		if err != nil {
			return fmt.Errorf("flush step %d: %w", i+1, err)
		}
	}
	if _, err := tx.Exec(ctx, `TRUNCATE stage_doc, stage_sym, stage_occ`); err != nil {
		return err
	}
	st.Documents += len(b.docs)
	st.Occurrences += len(b.occs)
	for _, o := range b.occs {
		if o[6].(bool) {
			st.Definitions++
		}
	}
	b.docs, b.occs = b.docs[:0], b.occs[:0]
	b.syms = map[string]symRow{}
	return nil
}
