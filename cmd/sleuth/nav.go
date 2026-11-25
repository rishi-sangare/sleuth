package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rishi-sangare/sleuth/internal/corpus"
	"github.com/rishi-sangare/sleuth/internal/files"
	"github.com/rishi-sangare/sleuth/internal/nav"
	"github.com/rishi-sangare/sleuth/internal/scipload"
	"github.com/rishi-sangare/sleuth/internal/store"
)

func openDB(ctx context.Context) (*pgxpool.Pool, error) { return store.Open(ctx, store.URL()) }

// cmdScipLoad loads data/scip/<repo>/*.scip for the given repos (all by default).
func cmdScipLoad(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("scip load", flag.ExitOnError)
	scipDir := fs.String("scip", "data/scip", "SCIP index directory")
	lockPath := fs.String("lock", "corpus/lock.json", "pinned commits")
	fs.Parse(args)

	var locked []corpus.Locked
	b, err := os.ReadFile(*lockPath)
	if err != nil {
		return fmt.Errorf("read %s (run `sleuth corpus sync` first): %w", *lockPath, err)
	}
	if err := json.Unmarshal(b, &locked); err != nil {
		return err
	}
	want := map[string]bool{}
	for _, r := range fs.Args() {
		want[r] = true
	}
	db, err := openDB(ctx)
	if err != nil {
		return err
	}
	defer db.Close()

	for _, l := range locked {
		if len(want) > 0 && !want[l.Name] {
			continue
		}
		paths, _ := filepath.Glob(filepath.Join(*scipDir, l.Name, "*.scip"))
		if len(paths) == 0 {
			fmt.Printf("%-12s no SCIP files (run scripts/scip-index.sh %s)\n", l.Name, l.Name)
			continue
		}
		sort.Strings(paths)
		var fl []scipload.File
		for _, p := range paths {
			// File name encodes the module dir: "server.scip" -> server,
			// "staging__src__k8s.io__api.scip" -> staging/src/k8s.io/api, "..scip" -> root.
			mod := strings.TrimSuffix(filepath.Base(p), ".scip")
			prefix := ""
			if mod != "." {
				prefix = strings.ReplaceAll(mod, "__", "/")
			}
			fl = append(fl, scipload.File{Path: p, Prefix: prefix})
		}
		start := time.Now()
		fmt.Printf("%-12s %2d files  ", l.Name, len(fl))
		st, err := scipload.LoadRepo(ctx, db, scipload.Repo{Name: l.Name, Tag: l.Tag, Commit: l.Commit}, fl)
		if err != nil {
			fmt.Println("FAILED")
			return fmt.Errorf("%s: %w", l.Name, err)
		}
		fmt.Printf("%6d docs %9d occurrences %8d definitions  (%s)",
			st.Documents, st.Occurrences, st.Definitions, time.Since(start).Round(time.Second))
		if st.Skipped > 0 {
			fmt.Printf("  WARNING: %d occurrences skipped (no range)", st.Skipped)
		}
		fmt.Println()
	}
	return nil
}

// parsePos parses "path/to/file.go:12:5".
func parsePos(s string) (path string, line, col int, err error) {
	i := strings.LastIndex(s, ":")
	j := strings.LastIndex(s[:max(i, 0)], ":")
	if i < 0 || j < 0 {
		return "", 0, 0, fmt.Errorf("want PATH:LINE:COL, got %q", s)
	}
	line, err1 := strconv.Atoi(s[j+1 : i])
	col, err2 := strconv.Atoi(s[i+1:])
	if err1 != nil || err2 != nil || line < 1 || col < 1 {
		return "", 0, 0, fmt.Errorf("want PATH:LINE:COL with 1-based numbers, got %q", s)
	}
	return s[:j], line, col, nil
}

func cmdDef(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("def", flag.ExitOnError)
	name := fs.String("name", "", "look up by symbol name instead of position")
	repo := fs.String("repo", "", "with -name: only this repo")
	kind := fs.String("kind", "", "with -name: Method, Function, Type, ...")
	fs.Parse(reorder(args))

	db, err := openDB(ctx)
	if err != nil {
		return err
	}
	defer db.Close()
	n := &nav.Nav{DB: db}

	var defs []nav.Definition
	if *name != "" {
		defs, err = n.DefinitionsByName(ctx, *name, *repo, *kind, 10)
	} else {
		if fs.NArg() != 2 {
			return fmt.Errorf("usage: sleuth def REPO PATH:LINE:COL  or  sleuth def -name NAME")
		}
		p, line, col, perr := parsePos(fs.Arg(1))
		if perr != nil {
			return perr
		}
		var d nav.Definition
		d, err = n.DefinitionAt(ctx, fs.Arg(0), p, line, col)
		defs = []nav.Definition{d}
	}
	if err != nil {
		return err
	}
	for _, d := range defs {
		fmt.Printf("%s  [%s]\n", nav.ShortSymbol(d.Symbol.Symbol), d.Symbol.Kind)
		if doc := strings.TrimSpace(d.Symbol.Documentation); doc != "" {
			fmt.Printf("  %s\n", strings.ReplaceAll(firstLines(doc, 3), "\n", "\n  "))
		}
		if len(d.Locations) == 0 {
			fmt.Println("  defined outside the corpus (a dependency we did not index)")
		}
		for _, l := range d.Locations {
			body := ""
			if l.BodyStart > 0 {
				body = fmt.Sprintf("  body %d-%d", l.BodyStart, l.BodyEnd)
			}
			fmt.Printf("  defined at %s%s\n", l, body)
		}
	}
	return nil
}

func cmdRefs(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("refs", flag.ExitOnError)
	limit := fs.Int("n", 50, "max locations")
	vendor := fs.Bool("vendor", false, "include vendored copies")
	in := fs.String("in", "", "only references in this repo")
	fs.Parse(reorder(args))
	if fs.NArg() != 2 {
		return fmt.Errorf("usage: sleuth refs REPO PATH:LINE:COL")
	}
	p, line, col, err := parsePos(fs.Arg(1))
	if err != nil {
		return err
	}
	db, err := openDB(ctx)
	if err != nil {
		return err
	}
	defer db.Close()
	refs, err := (&nav.Nav{DB: db}).ReferencesAt(ctx, fs.Arg(0), p, line, col,
		nav.RefOptions{Limit: *limit, IncludeVendor: *vendor, Repo: *in})
	if err != nil {
		return err
	}
	byRepo := map[string]int{}
	for _, l := range refs.Locations {
		byRepo[l.Repo]++
	}
	fmt.Printf("%s  [%s]: %d references", nav.ShortSymbol(refs.Symbol.Symbol), refs.Symbol.Kind, refs.Total)
	if refs.Truncated {
		fmt.Printf(" (showing %d)", len(refs.Locations))
	}
	fmt.Println()
	for _, l := range refs.Locations {
		fmt.Printf("  %s\n", l)
	}
	return nil
}

func cmdRead(args []string) error {
	if len(args) != 2 {
		return fmt.Errorf("usage: sleuth read REPO PATH[:START[-END]]")
	}
	p, start, end := args[1], 1, 0
	if i := strings.LastIndex(p, ":"); i > 0 {
		rng := p[i+1:]
		p = p[:i]
		a, b, _ := strings.Cut(rng, "-")
		var err error
		if start, err = strconv.Atoi(a); err != nil {
			return fmt.Errorf("bad line range %q", rng)
		}
		if b != "" {
			if end, err = strconv.Atoi(b); err != nil {
				return fmt.Errorf("bad line range %q", rng)
			}
		}
	}
	ex, err := (&files.Store{Root: "data/repos"}).Read(args[0], p, start, end)
	if err != nil {
		return err
	}
	fmt.Print(ex.Format())
	return nil
}

func cmdLs(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("ls", flag.ExitOnError)
	glob := fs.String("glob", "", "file name pattern, e.g. '*_test.go'")
	vendor := fs.Bool("vendor", false, "include vendored files")
	limit := fs.Int("n", 200, "max files")
	fs.Parse(reorder(args))
	if fs.NArg() < 1 {
		return fmt.Errorf("usage: sleuth ls REPO [DIR]")
	}
	files, total, err := (&files.Store{Root: "data/repos"}).List(ctx, fs.Arg(0), fs.Arg(1), *glob, *vendor, *limit)
	if err != nil {
		return err
	}
	for _, f := range files {
		fmt.Println(f)
	}
	if total > len(files) {
		fmt.Printf("… %d more (of %d)\n", total-len(files), total)
	}
	return nil
}

// reorder moves flags before positional args, so `sleuth refs cobra x.go:1:1 -n 5`
// works (Go's flag package stops at the first positional argument).
func reorder(args []string) []string {
	var flags, pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if strings.HasPrefix(a, "-") && len(a) > 1 {
			flags = append(flags, a)
			// flags that take a value
			if !strings.Contains(a, "=") && i+1 < len(args) && !isBoolFlag(a) {
				flags = append(flags, args[i+1])
				i++
			}
			continue
		}
		pos = append(pos, a)
	}
	return append(flags, pos...)
}

func isBoolFlag(f string) bool {
	switch strings.TrimLeft(f, "-") {
	case "vendor", "bm25", "json":
		return true
	}
	return false
}

func firstLines(s string, n int) string {
	lines := strings.SplitN(s, "\n", n+1)
	if len(lines) > n {
		lines = lines[:n]
	}
	return strings.Join(lines, "\n")
}
