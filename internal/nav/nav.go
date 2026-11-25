// Package nav answers precise code-navigation questions from the SCIP data in
// Postgres: go to definition and find references, across all repos.
//
// Line numbers in this package's API are 1-based (what editors, people and
// the agent use). The database stores SCIP's 0-based lines; conversion
// happens only here.
package nav

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Location is one place in the corpus.
type Location struct {
	Repo    string `json:"repo"`
	Path    string `json:"path"`
	Line    int    `json:"line"`   // 1-based
	Column  int    `json:"column"` // 1-based
	EndLine int    `json:"end_line"`
	// For definitions: the full body range when the indexer recorded it.
	BodyStart int `json:"body_start,omitempty"`
	BodyEnd   int `json:"body_end,omitempty"`
}

func (l Location) String() string {
	return fmt.Sprintf("%s/%s:%d:%d", l.Repo, l.Path, l.Line, l.Column)
}

// Symbol describes what a definition or reference points at.
type Symbol struct {
	ID            int64  `json:"-"`
	Symbol        string `json:"symbol"`
	Key           string `json:"key,omitempty"`
	Name          string `json:"name"`
	Kind          string `json:"kind"`
	Documentation string `json:"documentation,omitempty"`
}

// Definition is a symbol and where it is defined.
type Definition struct {
	Symbol    Symbol     `json:"symbol"`
	Locations []Location `json:"locations"`
}

// RefOptions limits a reference search.
type RefOptions struct {
	Limit         int  // max locations returned (default 100)
	IncludeVendor bool // vendored copies are skipped unless asked for
	Repo          string
}

// References is the result of a reference search.
type References struct {
	Symbol    Symbol     `json:"symbol"`
	Total     int        `json:"total"` // before Limit
	Locations []Location `json:"locations"`
	Truncated bool       `json:"truncated"`
}

// ErrNoSymbol means there is no indexed symbol at the given position or name.
var ErrNoSymbol = errors.New("no indexed symbol found")

// Nav runs navigation queries.
type Nav struct{ DB *pgxpool.Pool }

// SymbolAt returns the symbol whose occurrence covers repo/path at line:col
// (1-based). When several overlap, the narrowest one wins.
func (n *Nav) SymbolAt(ctx context.Context, repo, path string, line, col int) (Symbol, error) {
	var s Symbol
	var key *string
	err := n.DB.QueryRow(ctx, `
		SELECT s.id, s.symbol, s.symbol_key, s.display_name, s.kind, s.documentation
		FROM occurrences o
		JOIN documents d ON d.id = o.document_id
		JOIN repos r     ON r.id = d.repo_id
		JOIN symbols s   ON s.id = o.symbol_id
		WHERE r.name = $1 AND d.path = $2
		  AND o.start_line <= $3 AND o.end_line >= $3
		  AND (o.start_line < $3 OR o.start_col <= $4)
		  AND (o.end_line > $3 OR o.end_col >= $4)
		ORDER BY (o.end_line - o.start_line), (o.end_col - o.start_col)
		LIMIT 1`, repo, path, line-1, col-1).Scan(&s.ID, &s.Symbol, &key, &s.Name, &s.Kind, &s.Documentation)
	if errors.Is(err, pgx.ErrNoRows) {
		return s, fmt.Errorf("%w at %s/%s:%d:%d", ErrNoSymbol, repo, path, line, col)
	}
	if key != nil {
		s.Key = *key
	}
	return s, err
}

// DefinitionAt finds the symbol at a position and where it is defined.
func (n *Nav) DefinitionAt(ctx context.Context, repo, path string, line, col int) (Definition, error) {
	s, err := n.SymbolAt(ctx, repo, path, line, col)
	if err != nil {
		return Definition{}, err
	}
	locs, err := n.definitions(ctx, s)
	return Definition{Symbol: s, Locations: locs}, err
}

// DefinitionsByName finds symbols with this exact name (e.g. "ExecuteC" or
// "Command") and their definitions. Optional repo narrows the search; kind
// (e.g. "Method", "Type", "Function") narrows by kind.
func (n *Nav) DefinitionsByName(ctx context.Context, name, repo, kind string, limit int) ([]Definition, error) {
	if limit <= 0 {
		limit = 10
	}
	rows, err := n.DB.Query(ctx, `
		SELECT DISTINCT s.id, s.symbol, s.symbol_key, s.display_name, s.kind, s.documentation
		FROM symbols s
		JOIN occurrences o ON o.symbol_id = s.id AND o.is_definition
		JOIN documents d   ON d.id = o.document_id
		JOIN repos r       ON r.id = d.repo_id
		WHERE s.display_name = $1
		  AND ($2 = '' OR r.name = $2)
		  AND ($3 = '' OR lower(s.kind) = lower($3))
		  AND s.kind <> 'Local'
		ORDER BY s.symbol
		LIMIT $4`, name, repo, kind, limit)
	if err != nil {
		return nil, err
	}
	syms, err := scanSymbols(rows)
	if err != nil {
		return nil, err
	}
	if len(syms) == 0 {
		return nil, fmt.Errorf("%w named %q", ErrNoSymbol, name)
	}
	out := make([]Definition, 0, len(syms))
	for _, s := range syms {
		locs, err := n.definitions(ctx, s)
		if err != nil {
			return nil, err
		}
		out = append(out, Definition{Symbol: s, Locations: locs})
	}
	return out, nil
}

// definitions returns where s is defined. If s itself has no definition in
// the corpus (e.g. cli's reference to cobra), fall back to any symbol with the
// same version-free key: that is how a use in one repo finds the definition
// in another.
func (n *Nav) definitions(ctx context.Context, s Symbol) ([]Location, error) {
	locs, err := n.locations(ctx, `s.id = $1 AND o.is_definition`, []any{s.ID}, 50)
	if err != nil || len(locs) > 0 || s.Key == "" {
		return locs, err
	}
	return n.locations(ctx, `s.symbol_key = $1 AND o.is_definition`, []any{s.Key}, 50)
}

// ReferencesAt finds every use of the symbol at a position.
func (n *Nav) ReferencesAt(ctx context.Context, repo, path string, line, col int, opt RefOptions) (References, error) {
	s, err := n.SymbolAt(ctx, repo, path, line, col)
	if err != nil {
		return References{}, err
	}
	return n.References(ctx, s, opt)
}

// References finds uses of s in every repo, matching on the version-free key
// so a symbol defined in cobra also finds its uses in cli, hugo and so on.
func (n *Nav) References(ctx context.Context, s Symbol, opt RefOptions) (References, error) {
	if opt.Limit <= 0 {
		opt.Limit = 100
	}
	where, args := `s.id = $1`, []any{s.ID}
	if s.Key != "" {
		where, args = `s.symbol_key = $1`, []any{s.Key}
	}
	where += ` AND NOT o.is_definition`
	if !opt.IncludeVendor {
		where += ` AND d.path NOT LIKE 'vendor/%' AND d.path NOT LIKE '%/vendor/%'`
	}
	if opt.Repo != "" {
		args = append(args, opt.Repo)
		where += fmt.Sprintf(` AND r.name = $%d`, len(args))
	}

	var total int
	if err := n.DB.QueryRow(ctx, `
		SELECT count(*) FROM occurrences o
		JOIN symbols s ON s.id = o.symbol_id
		JOIN documents d ON d.id = o.document_id
		JOIN repos r ON r.id = d.repo_id
		WHERE `+where, args...).Scan(&total); err != nil {
		return References{}, err
	}
	locs, err := n.locations(ctx, where, args, opt.Limit)
	return References{Symbol: s, Total: total, Locations: locs, Truncated: total > len(locs)}, err
}

func (n *Nav) locations(ctx context.Context, where string, args []any, limit int) ([]Location, error) {
	args = append(args, limit)
	rows, err := n.DB.Query(ctx, `
		SELECT r.name, d.path, o.start_line, o.start_col, o.end_line,
		       coalesce(o.enclosing_start, -1), coalesce(o.enclosing_end, -1)
		FROM occurrences o
		JOIN symbols s   ON s.id = o.symbol_id
		JOIN documents d ON d.id = o.document_id
		JOIN repos r     ON r.id = d.repo_id
		WHERE `+where+fmt.Sprintf(`
		ORDER BY r.name, d.path, o.start_line, o.start_col
		LIMIT $%d`, len(args)), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Location
	for rows.Next() {
		var l Location
		var es, ee int
		if err := rows.Scan(&l.Repo, &l.Path, &l.Line, &l.Column, &l.EndLine, &es, &ee); err != nil {
			return nil, err
		}
		l.Line++
		l.Column++
		l.EndLine++
		if es >= 0 {
			l.BodyStart, l.BodyEnd = es+1, ee+1
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

func scanSymbols(rows pgx.Rows) ([]Symbol, error) {
	defer rows.Close()
	var out []Symbol
	for rows.Next() {
		var s Symbol
		var key *string
		if err := rows.Scan(&s.ID, &s.Symbol, &key, &s.Name, &s.Kind, &s.Documentation); err != nil {
			return nil, err
		}
		if key != nil {
			s.Key = *key
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// ShortSymbol trims the package prefix for display:
// "scip-go gomod github.com/spf13/cobra v1.10.2 `github.com/spf13/cobra`/Command#ExecuteC()."
// becomes "`github.com/spf13/cobra`/Command#ExecuteC()."
func ShortSymbol(sym string) string {
	parts := strings.SplitN(sym, " ", 5)
	if len(parts) == 5 {
		return parts[4]
	}
	return sym
}
