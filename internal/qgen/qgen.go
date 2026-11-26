// Package qgen builds training data for the query model, query first:
// sample a real thing from the corpus (a symbol, a directory, an error
// message), fill a query shape with it, run it on Zoekt, and keep it only if
// it parses and returns a sensible number of files. The plain-English
// request is written afterwards (embed/describe.py), from the same facts.
//
// Generating the query first (as OmniSQL does for SQL) means every training
// target is valid and executable by construction; the language model only
// writes the easy direction, query -> English.
package qgen

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/rishi-sangare/sleuth/internal/qlang"
	"github.com/rishi-sangare/sleuth/internal/zoekt"
)

// Example is one (intent, query) pair. NL is filled in later.
type Example struct {
	ID     string            `json:"id"`
	Shape  string            `json:"shape"`
	Tier   int               `json:"tier"` // 1 simple, 2 two filters, 3 regex/boolean
	Repo   string            `json:"repo"` // "" for cross-repo queries
	Facts  map[string]string `json:"facts"`
	Query  string            `json:"query"`
	Files  []string          `json:"files"` // top result files (repo/path), the execution gold
	NFiles int               `json:"n_files"`
	NL     []string          `json:"nl,omitempty"`
	Split  string            `json:"split,omitempty"`
}

// chunk is the subset of data/chunks.jsonl we need.
type chunk struct {
	Repo, Path, Name, Kind, Text string
}

// Source is the corpus material queries are built from.
type Source struct {
	chunks []chunk
	errs   []errLit
	dirs   map[string][]string // repo -> directories with source files
	lang   map[string]string   // repo -> go | typescript
}

type errLit struct{ Repo, Path, Text string }

var errRe = regexp.MustCompile(`(?:errors\.New|fmt\.Errorf|new Error|throw new \w*Error)\(\s*["'` + "`" + `]([^"'` + "`" + `%\\]{12,70})["'` + "`" + `]`)

// Load reads data/chunks.jsonl and extracts error-message literals.
func Load(chunksPath string, langs map[string]string) (*Source, error) {
	f, err := os.Open(chunksPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	s := &Source{dirs: map[string][]string{}, lang: langs}
	dirSeen := map[string]bool{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 8<<20)
	for sc.Scan() {
		var c chunk
		if err := json.Unmarshal(sc.Bytes(), &c); err != nil {
			return nil, err
		}
		s.chunks = append(s.chunks, c)
		if d := path.Dir(c.Path); d != "." && !dirSeen[c.Repo+"/"+d] {
			dirSeen[c.Repo+"/"+d] = true
			s.dirs[c.Repo] = append(s.dirs[c.Repo], d)
		}
		for _, m := range errRe.FindAllStringSubmatch(c.Text, -1) {
			if len(strings.Fields(m[1])) >= 3 {
				s.errs = append(s.errs, errLit{c.Repo, c.Path, m[1]})
			}
		}
	}
	for r := range s.dirs {
		sort.Strings(s.dirs[r])
	}
	return s, sc.Err()
}

// quoteLiteral makes a Zoekt quoted string that matches text literally:
// regex-escape it, then double every backslash and escape quotes, because
// Zoekt unescapes quoted strings once before reading them as regexes.
func quoteLiteral(text string) string {
	r := regexp.QuoteMeta(text)
	r = strings.ReplaceAll(r, `\`, `\\`)
	r = strings.ReplaceAll(r, `"`, `\"`)
	return `"` + r + `"`
}

func repoRe(r string) string { return "repo:^" + regexp.QuoteMeta(r) + "$" }

var goMethodRe = regexp.MustCompile(`^func \(\w+ \*?(\w+)(?:\[[^\]]*\])?\) (\w+)\(`)

// shape builds one example from random corpus material, or returns false
// if the material doesn't fit the shape.
type shape struct {
	name string
	tier int
	make func(s *Source, rng *rand.Rand) (Example, bool)
}

func identOK(n string) bool {
	return len(n) >= 4 && len(n) <= 40 && regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`).MatchString(n)
}

func (s *Source) randChunk(rng *rand.Rand, kinds ...string) chunk {
	for {
		c := s.chunks[rng.Intn(len(s.chunks))]
		if len(kinds) == 0 {
			return c
		}
		for _, k := range kinds {
			if c.Kind == k {
				return c
			}
		}
	}
}

func topDir(p string, depth int) string {
	parts := strings.Split(path.Dir(p), "/")
	if len(parts) > depth {
		parts = parts[:depth]
	}
	return strings.Join(parts, "/")
}

// Shapes is the list of query shapes. "or_terms" is held out entirely for
// the test split, to check the model composes syntax it saw in parts rather
// than memorising whole templates.
var Shapes = []shape{
	{"sym_in_repo", 1, func(s *Source, rng *rand.Rand) (Example, bool) {
		c := s.randChunk(rng, "Function", "Method", "Type", "Struct", "Interface")
		if !identOK(c.Name) {
			return Example{}, false
		}
		return Example{Repo: c.Repo, Facts: map[string]string{"symbol": c.Name, "kind": strings.ToLower(c.Kind), "repo": c.Repo},
			Query: "sym:" + c.Name + " " + repoRe(c.Repo)}, true
	}},
	{"sym_any_repo", 1, func(s *Source, rng *rand.Rand) (Example, bool) {
		c := s.randChunk(rng, "Function", "Type", "Struct", "Interface")
		if !identOK(c.Name) {
			return Example{}, false
		}
		return Example{Facts: map[string]string{"symbol": c.Name, "kind": strings.ToLower(c.Kind), "lang": s.lang[c.Repo]},
			Query: "lang:" + s.lang[c.Repo] + " sym:" + c.Name}, true
	}},
	{"error_string", 1, func(s *Source, rng *rand.Rand) (Example, bool) {
		if len(s.errs) == 0 {
			return Example{}, false
		}
		e := s.errs[rng.Intn(len(s.errs))]
		return Example{Repo: e.Repo, Facts: map[string]string{"error_message": e.Text, "repo": e.Repo},
			Query: quoteLiteral(e.Text) + " " + repoRe(e.Repo)}, true
	}},
	{"file_named", 1, func(s *Source, rng *rand.Rand) (Example, bool) {
		c := s.randChunk(rng)
		base := path.Base(c.Path)
		stem := strings.TrimSuffix(base, path.Ext(base))
		if len(stem) < 5 {
			return Example{}, false
		}
		return Example{Repo: c.Repo, Facts: map[string]string{"file_name": base, "repo": c.Repo},
			Query: "type:file file:" + regexp.QuoteMeta(base) + "$ " + repoRe(c.Repo)}, true
	}},
	{"error_not_tests", 2, func(s *Source, rng *rand.Rand) (Example, bool) {
		if len(s.errs) == 0 {
			return Example{}, false
		}
		e := s.errs[rng.Intn(len(s.errs))]
		if s.lang[e.Repo] != "go" {
			return Example{}, false
		}
		return Example{Facts: map[string]string{"error_message": e.Text, "exclude": "test files"},
			Query: quoteLiteral(e.Text) + ` -file:_test\.go$`}, true
	}},
	{"term_in_dir", 2, func(s *Source, rng *rand.Rand) (Example, bool) {
		c := s.randChunk(rng, "Function", "Method", "Type", "Struct")
		d := topDir(c.Path, 2)
		if !identOK(c.Name) || d == "." {
			return Example{}, false
		}
		return Example{Repo: c.Repo, Facts: map[string]string{"identifier": c.Name, "directory": d + "/", "repo": c.Repo},
			Query: c.Name + " file:^" + regexp.QuoteMeta(d) + "/ " + repoRe(c.Repo)}, true
	}},
	{"case_exact_no_tests", 2, func(s *Source, rng *rand.Rand) (Example, bool) {
		c := s.randChunk(rng, "Type", "Struct", "Interface")
		if !identOK(c.Name) || s.lang[c.Repo] != "go" {
			return Example{}, false
		}
		return Example{Repo: c.Repo, Facts: map[string]string{"identifier": c.Name, "case": "exact", "exclude": "test files", "repo": c.Repo},
			Query: "case:yes " + c.Name + " " + repoRe(c.Repo) + ` -file:_test\.go$`}, true
	}},
	{"sym_in_dir", 2, func(s *Source, rng *rand.Rand) (Example, bool) {
		c := s.randChunk(rng, "Function", "Method")
		d := topDir(c.Path, 3)
		if !identOK(c.Name) || d == "." {
			return Example{}, false
		}
		return Example{Repo: c.Repo, Facts: map[string]string{"symbol": c.Name, "kind": strings.ToLower(c.Kind), "directory": d + "/", "repo": c.Repo},
			Query: "sym:" + c.Name + " file:^" + regexp.QuoteMeta(d) + "/ " + repoRe(c.Repo)}, true
	}},
	{"go_method_on_type", 3, func(s *Source, rng *rand.Rand) (Example, bool) {
		c := s.randChunk(rng, "Method")
		lines := strings.SplitN(c.Text, "\n", 4)
		if len(lines) < 3 {
			return Example{}, false
		}
		m := goMethodRe.FindStringSubmatch(lines[2]) // line 0-1 are the chunk header
		if m == nil {
			return Example{}, false
		}
		recv, name := m[1], m[2]
		q := `"func \\(\\w+ \\*?` + recv + `\\) ` + name + `\\(" ` + repoRe(c.Repo)
		return Example{Repo: c.Repo, Facts: map[string]string{"method": name, "receiver_type": recv, "repo": c.Repo},
			Query: q}, true
	}},
	{"or_terms", 3, func(s *Source, rng *rand.Rand) (Example, bool) {
		a := s.randChunk(rng, "Function", "Method", "Type")
		d := topDir(a.Path, 2)
		if !identOK(a.Name) || d == "." {
			return Example{}, false
		}
		// a second identifier from the same directory
		var b chunk
		for i := 0; i < 50; i++ {
			x := s.randChunk(rng, "Function", "Method", "Type")
			if x.Repo == a.Repo && topDir(x.Path, 2) == d && x.Name != a.Name && identOK(x.Name) {
				b = x
				break
			}
		}
		if b.Name == "" {
			return Example{}, false
		}
		return Example{Repo: a.Repo, Facts: map[string]string{"identifier_a": a.Name, "identifier_b": b.Name, "directory": d + "/", "repo": a.Repo},
			Query: "(" + a.Name + " or " + b.Name + ") file:^" + regexp.QuoteMeta(d) + "/ " + repoRe(a.Repo)}, true
	}},
}

// Generate makes up to perShape validated examples per shape.
func Generate(ctx context.Context, s *Source, zc *zoekt.Client, perShape int, seed int64, log func(string)) ([]Example, error) {
	rng := rand.New(rand.NewSource(seed))
	var out []Example
	seen := map[string]bool{}
	for _, sh := range Shapes {
		kept, tried, rejected := 0, 0, map[string]int{}
		for kept < perShape && tried < perShape*20 {
			tried++
			ex, ok := sh.make(s, rng)
			if !ok {
				rejected["material didn't fit"]++
				continue
			}
			norm := qlang.Normalize(ex.Query)
			if seen[norm] {
				rejected["duplicate"]++
				continue
			}
			if err := qlang.Valid(ex.Query); err != nil {
				rejected["zoekt parse error"]++
				continue
			}
			res, err := zc.Search(ctx, ex.Query, &zoekt.Options{MaxDocDisplayCount: 20, MaxWallTime: 5 * time.Second})
			if err != nil {
				rejected["zoekt error"]++
				continue
			}
			if res.FileCount == 0 {
				rejected["no results"]++
				continue
			}
			if res.FileCount > 200 {
				rejected["too broad (>200 files)"]++
				continue
			}
			seen[norm] = true
			ex.Shape, ex.Tier, ex.NFiles = sh.name, sh.tier, res.FileCount
			for _, f := range res.Files {
				ex.Files = append(ex.Files, f.Repository+"/"+f.FileName)
			}
			ex.ID = fmt.Sprintf("%s-%04d", sh.name, kept)
			out = append(out, ex)
			kept++
		}
		log(fmt.Sprintf("%-20s tier %d  kept %4d of %5d tried  rejected %v", sh.name, sh.tier, kept, tried, rejected))
	}
	return out, nil
}
