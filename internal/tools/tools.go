// Package tools wraps Sleuth's search, navigation and file access as tools
// the agent can call. Names follow Sourcegraph's MCP server so the design
// reads the same way theirs does.
//
// Every tool:
//   - has its own timeout and an output size cap
//   - returns errors as errors (never an empty "success"), so the model and
//     the harness can tell "nothing found" from "broken"
//   - reports which lines of which files it showed the model (Spans). The
//     citation checker uses these: a citation only counts if the agent saw
//     those lines.
package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/rishi-sangare/sleuth/internal/files"
	"github.com/rishi-sangare/sleuth/internal/llm"
	"github.com/rishi-sangare/sleuth/internal/nav"
	"github.com/rishi-sangare/sleuth/internal/retrieve"
	"github.com/rishi-sangare/sleuth/internal/zoekt"
)

// Span is a line range the model was shown.
type Span struct {
	Repo, Path string
	Start, End int // 1-based, inclusive
}

// Result is what one tool call produced.
type Result struct {
	Text  string
	Spans []Span
}

// Tool is one callable tool.
type Tool struct {
	Def     llm.Tool
	Timeout time.Duration
	Run     func(ctx context.Context, input json.RawMessage) (Result, error)
}

// ErrBadInput means the model sent arguments the tool can't use. The message
// goes back to the model so it can correct itself.
var ErrBadInput = errors.New("bad input")

// Deps are the backends the tools use.
type Deps struct {
	Zoekt *zoekt.Client
	Nav   *nav.Nav
	Files *files.Store
	// Retriever enables nls_search (hybrid keyword + embedding search).
	// Optional: without it the agent gets the other five tools.
	Retriever *retrieve.Retriever
}

// MaxOutputChars caps any single tool result sent to the model.
const MaxOutputChars = 12_000

// All returns the tool set.
func All(d Deps) []Tool {
	ts := []Tool{keywordSearch(d), goToDefinition(d), findReferences(d), readFile(d), listFiles(d)}
	if d.Retriever != nil {
		ts = append([]Tool{nlsSearch(d)}, ts...)
	}
	return ts
}

func schema(props map[string]any, required ...string) map[string]any {
	return map[string]any{"type": "object", "properties": props, "required": required}
}

func str(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
func num(desc string) map[string]any { return map[string]any{"type": "integer", "description": desc} }
func boolean(desc string) map[string]any {
	return map[string]any{"type": "boolean", "description": desc}
}

func decode(raw json.RawMessage, v any) error {
	if err := json.Unmarshal(raw, v); err != nil {
		return fmt.Errorf("%w: %v", ErrBadInput, err)
	}
	return nil
}

// Cap trims text to MaxOutputChars and says so.
func Cap(s string) string {
	if len(s) <= MaxOutputChars {
		return s
	}
	cut := strings.LastIndex(s[:MaxOutputChars], "\n")
	if cut < MaxOutputChars/2 {
		cut = MaxOutputChars
	}
	return s[:cut] + fmt.Sprintf("\n… output cut at %d characters (of %d). Narrow the request to see more.", cut, len(s))
}

func keywordSearch(d Deps) Tool {
	return Tool{
		Timeout: 15 * time.Second,
		Def: llm.Tool{
			Name: "keyword_search",
			Description: `Search code across all repos with Zoekt (trigram index, BM25 ranking). Returns ranked files with matching lines.
Syntax: space-separated terms are ANDed. Filters: repo:NAME (regex; use repo:^cobra$ for exact), file:REGEX, lang:go, sym:NAME (symbol definitions only), case:yes, -file:_test\.go$ to exclude.
Quoted strings are regexes and backslashes must be doubled: to match "func (c *Command)" write "func \\(c \\*Command\\)".
Vendored code is excluded unless include_vendor is true.`,
			Schema: schema(map[string]any{
				"query":          str("Zoekt query"),
				"max_files":      num("files to return, default 10, max 30"),
				"context_lines":  num("lines of context around each match, default 0, max 5"),
				"include_vendor": boolean("include vendor/ copies of dependencies"),
			}, "query"),
		},
		Run: func(ctx context.Context, raw json.RawMessage) (Result, error) {
			var in struct {
				Query         string `json:"query"`
				MaxFiles      int    `json:"max_files"`
				ContextLines  int    `json:"context_lines"`
				IncludeVendor bool   `json:"include_vendor"`
			}
			if err := decode(raw, &in); err != nil {
				return Result{}, err
			}
			in.MaxFiles = clamp(in.MaxFiles, 10, 1, 30)
			in.ContextLines = clamp(in.ContextLines, 0, 0, 5)
			q := in.Query
			if !in.IncludeVendor && !strings.Contains(q, "vendor") {
				q += ` -file:(^|/)vendor/`
			}
			res, err := d.Zoekt.Search(ctx, q, &zoekt.Options{
				MaxDocDisplayCount: in.MaxFiles, NumContextLines: in.ContextLines,
				UseBM25Scoring: true, MaxWallTime: 10 * time.Second,
			})
			if errors.Is(err, zoekt.ErrBadQuery) {
				return Result{}, fmt.Errorf("%w: %v", ErrBadInput, err)
			}
			if err != nil {
				return Result{}, err
			}
			var b strings.Builder
			var spans []Span
			fmt.Fprintf(&b, "%d files, %d matches (showing up to %d files)\n", res.FileCount, res.MatchCount, in.MaxFiles)
			if len(res.Files) == 0 {
				b.WriteString("No matches. Try fewer terms, a regex, or a different filter.\n")
			}
			for _, f := range res.Files {
				fmt.Fprintf(&b, "\n%s/%s\n", f.Repository, f.FileName)
				for i, lm := range f.LineMatches {
					if i == 8 {
						fmt.Fprintf(&b, "  … %d more matches in this file\n", len(f.LineMatches)-8)
						break
					}
					before := splitLines(lm.Before)
					for j, l := range before {
						fmt.Fprintf(&b, "  %6d  %s\n", lm.LineNumber-len(before)+j, l)
					}
					fmt.Fprintf(&b, "  %6d> %s\n", lm.LineNumber, strings.TrimRight(string(lm.Line), "\r\n"))
					after := splitLines(lm.After)
					for j, l := range after {
						fmt.Fprintf(&b, "  %6d  %s\n", lm.LineNumber+1+j, l)
					}
					spans = append(spans, Span{f.Repository, f.FileName, lm.LineNumber - len(before), lm.LineNumber + len(after)})
				}
			}
			return Result{Text: Cap(b.String()), Spans: spans}, nil
		},
	}
}

func splitLines(b []byte) []string {
	s := strings.TrimRight(string(b), "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

func goToDefinition(d Deps) Tool {
	return Tool{
		Timeout: 10 * time.Second,
		Def: llm.Tool{
			Name: "go_to_definition",
			Description: `Precise go-to-definition from the SCIP code graph, across repos (a call in caddy to cobra resolves into the cobra repo).
Either give a position (repo, path, line, column: 1-based, pointing at the identifier) or a symbol name (name, optionally repo and kind such as Method, Function, Type).
Returns the definition location, its doc comment, and the first lines of its body.`,
			Schema: schema(map[string]any{
				"repo": str("repo name"), "path": str("file path inside the repo"),
				"line": num("1-based line"), "column": num("1-based column of the identifier"),
				"name": str("symbol name, e.g. ExecuteC (instead of a position)"),
				"kind": str("with name: Method, Function, Type, Field, ..."),
			}),
		},
		Run: func(ctx context.Context, raw json.RawMessage) (Result, error) {
			var in struct {
				Repo, Path, Name, Kind string
				Line, Column           int
			}
			if err := decode(raw, &in); err != nil {
				return Result{}, err
			}
			var defs []nav.Definition
			var err error
			switch {
			case in.Name != "":
				defs, err = d.Nav.DefinitionsByName(ctx, in.Name, in.Repo, in.Kind, 5)
			case in.Repo != "" && in.Path != "" && in.Line > 0 && in.Column > 0:
				var def nav.Definition
				def, err = d.Nav.DefinitionAt(ctx, in.Repo, in.Path, in.Line, in.Column)
				defs = []nav.Definition{def}
			default:
				return Result{}, fmt.Errorf("%w: give either name, or repo+path+line+column", ErrBadInput)
			}
			if errors.Is(err, nav.ErrNoSymbol) {
				return Result{Text: err.Error() + ". Check the column points at the identifier, or search by name."}, nil
			}
			if err != nil {
				return Result{}, err
			}
			var b strings.Builder
			var spans []Span
			for _, def := range defs {
				fmt.Fprintf(&b, "%s  [%s]\n", nav.ShortSymbol(def.Symbol.Symbol), def.Symbol.Kind)
				if doc := strings.TrimSpace(def.Symbol.Documentation); doc != "" {
					fmt.Fprintf(&b, "doc: %s\n", firstLines(doc, 6))
				}
				if len(def.Locations) == 0 {
					b.WriteString("defined outside the indexed repos (a dependency)\n\n")
					continue
				}
				for i, l := range def.Locations {
					fmt.Fprintf(&b, "defined at %s/%s:%d\n", l.Repo, l.Path, l.Line)
					if i > 0 {
						continue // show the body of the first location only
					}
					start, end := l.Line, l.Line+20
					if l.BodyStart > 0 {
						start, end = l.BodyStart, min(l.BodyEnd, l.BodyStart+40)
					}
					if ex, err := d.Files.Read(l.Repo, l.Path, start, end); err == nil {
						b.WriteString(ex.Format())
						spans = append(spans, Span{l.Repo, l.Path, ex.StartLine, ex.EndLine})
					}
				}
				b.WriteString("\n")
			}
			return Result{Text: Cap(b.String()), Spans: spans}, nil
		},
	}
}

func findReferences(d Deps) Tool {
	return Tool{
		Timeout: 20 * time.Second,
		Def: llm.Tool{
			Name: "find_references",
			Description: `Every use of the symbol at a position, across all repos (from the SCIP code graph). Point at the identifier with repo, path, line, column (1-based).
Returns locations with the line of code at each. Vendored copies are skipped. Use in_repo to restrict to one repo.`,
			Schema: schema(map[string]any{
				"repo": str("repo name"), "path": str("file path"),
				"line": num("1-based line"), "column": num("1-based column of the identifier"),
				"in_repo": str("only references in this repo"),
				"limit":   num("max locations, default 30, max 100"),
			}, "repo", "path", "line", "column"),
		},
		Run: func(ctx context.Context, raw json.RawMessage) (Result, error) {
			var in struct {
				Repo, Path   string
				Line, Column int
				InRepo       string `json:"in_repo"`
				Limit        int
			}
			if err := decode(raw, &in); err != nil {
				return Result{}, err
			}
			refs, err := d.Nav.ReferencesAt(ctx, in.Repo, in.Path, in.Line, in.Column,
				nav.RefOptions{Limit: clamp(in.Limit, 30, 1, 100), Repo: in.InRepo})
			if errors.Is(err, nav.ErrNoSymbol) {
				return Result{Text: err.Error() + ". Check the column points at the identifier."}, nil
			}
			if err != nil {
				return Result{}, err
			}
			var b strings.Builder
			var spans []Span
			fmt.Fprintf(&b, "%s  [%s]: %d references", nav.ShortSymbol(refs.Symbol.Symbol), refs.Symbol.Kind, refs.Total)
			if refs.Truncated {
				fmt.Fprintf(&b, " (showing %d)", len(refs.Locations))
			}
			b.WriteString("\n")
			for _, l := range refs.Locations {
				line := ""
				if ex, err := d.Files.Read(l.Repo, l.Path, l.Line, l.Line); err == nil && len(ex.Lines) == 1 {
					line = strings.TrimSpace(ex.Lines[0])
					spans = append(spans, Span{l.Repo, l.Path, l.Line, l.Line})
				}
				fmt.Fprintf(&b, "%s/%s:%d  %s\n", l.Repo, l.Path, l.Line, line)
			}
			return Result{Text: Cap(b.String()), Spans: spans}, nil
		},
	}
}

func readFile(d Deps) Tool {
	return Tool{
		Timeout: 5 * time.Second,
		Def: llm.Tool{
			Name:        "read_file",
			Description: "Read a range of lines from a file (1-based, inclusive). Default 200 lines from start_line, max 500 per call. Read only what you need.",
			Schema: schema(map[string]any{
				"repo": str("repo name"), "path": str("file path inside the repo"),
				"start_line": num("first line, default 1"), "end_line": num("last line"),
			}, "repo", "path"),
		},
		Run: func(ctx context.Context, raw json.RawMessage) (Result, error) {
			var in struct {
				Repo, Path string
				Start      int `json:"start_line"`
				End        int `json:"end_line"`
			}
			if err := decode(raw, &in); err != nil {
				return Result{}, err
			}
			ex, err := d.Files.Read(in.Repo, in.Path, in.Start, in.End)
			if err != nil {
				if errors.Is(err, files.ErrNotFound) || errors.Is(err, files.ErrBadPath) || errors.Is(err, files.ErrUnknownRepo) {
					return Result{}, fmt.Errorf("%w: %v", ErrBadInput, err)
				}
				return Result{}, err
			}
			return Result{Text: Cap(ex.Format()), Spans: []Span{{in.Repo, in.Path, ex.StartLine, ex.EndLine}}}, nil
		},
	}
}

func listFiles(d Deps) Tool {
	return Tool{
		Timeout: 10 * time.Second,
		Def: llm.Tool{
			Name:        "list_files",
			Description: "List tracked files in a repo, optionally under a directory and filtered by a file-name glob such as *_test.go. Vendored files are skipped.",
			Schema: schema(map[string]any{
				"repo": str("repo name"), "dir": str("directory inside the repo, default the root"),
				"glob": str("file name pattern, e.g. *.go"), "limit": num("max files, default 100, max 300"),
			}, "repo"),
		},
		Run: func(ctx context.Context, raw json.RawMessage) (Result, error) {
			var in struct {
				Repo, Dir, Glob string
				Limit           int
			}
			if err := decode(raw, &in); err != nil {
				return Result{}, err
			}
			list, total, err := d.Files.List(ctx, in.Repo, in.Dir, in.Glob, false, clamp(in.Limit, 100, 1, 300))
			if err != nil {
				if errors.Is(err, files.ErrBadPath) || errors.Is(err, files.ErrUnknownRepo) {
					return Result{}, fmt.Errorf("%w: %v", ErrBadInput, err)
				}
				return Result{}, err
			}
			text := strings.Join(list, "\n")
			if total > len(list) {
				text += fmt.Sprintf("\n… %d more (of %d). Narrow with dir or glob.", total-len(list), total)
			}
			if total == 0 {
				text = "No files match."
			}
			return Result{Text: Cap(text)}, nil
		},
	}
}

func clamp(v, def, lo, hi int) int {
	if v == 0 {
		v = def
	}
	return max(lo, min(v, hi))
}

func firstLines(s string, n int) string {
	lines := strings.SplitN(s, "\n", n+1)
	if len(lines) > n {
		lines = append(lines[:n], "…")
	}
	return strings.Join(lines, "\n")
}

func nlsSearch(d Deps) Tool {
	return Tool{
		Timeout: 25 * time.Second,
		Def: llm.Tool{
			Name: "nls_search",
			Description: `Natural-language code search: describe what the code does ("where pod eviction thresholds are checked", "retry with backoff on stream reset") and get the most relevant files with the functions that matched.
Combines BM25 keyword search with embedding similarity over every function and type body (reciprocal rank fusion). Use it first when you don't know the identifiers yet; use keyword_search when you do.
Shows file and function locations only, not code: read the functions you need.`,
			Schema: schema(map[string]any{
				"query": str("what you are looking for, in plain words"),
				"repo":  str("restrict to one repo (recommended when the question is about one repo)"),
				"limit": num("files to return, default 8, max 20"),
			}, "query"),
		},
		Run: func(ctx context.Context, raw json.RawMessage) (Result, error) {
			var in struct {
				Query, Repo string
				Limit       int
			}
			if err := decode(raw, &in); err != nil {
				return Result{}, err
			}
			if strings.TrimSpace(in.Query) == "" {
				return Result{}, fmt.Errorf("%w: empty query", ErrBadInput)
			}
			hits, err := d.Retriever.Hybrid(ctx, in.Query, retrieve.Keywords(in.Query, 10),
				retrieve.Options{Repo: in.Repo, Limit: clamp(in.Limit, 8, 1, 20)})
			if err != nil && len(hits) == 0 {
				return Result{}, err
			}
			var b strings.Builder
			if err != nil {
				fmt.Fprintf(&b, "note: %v\n", err) // degraded: one side of the search failed
			}
			if len(hits) == 0 {
				b.WriteString("No results. Try different words or drop the repo filter.\n")
			}
			for i, h := range hits {
				fmt.Fprintf(&b, "%d. %s/%s\n", i+1, h.Repo, h.Path)
				for _, c := range h.Chunks {
					fmt.Fprintf(&b, "     %s %s  lines %d-%d  (similarity %.2f)\n", strings.ToLower(c.Kind), c.Name, c.Start, c.End, c.Similarity)
				}
			}
			return Result{Text: Cap(b.String())}, nil
		},
	}
}
