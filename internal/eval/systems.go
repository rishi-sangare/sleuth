package eval

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/rishi-sangare/sleuth/internal/agent"
	"github.com/rishi-sangare/sleuth/internal/evalset"
	"github.com/rishi-sangare/sleuth/internal/llm"
	"github.com/rishi-sangare/sleuth/internal/zoekt"
)

// System answers one eval item with a ranked list of files.
type System interface {
	Name() string
	Predict(ctx context.Context, it evalset.Item) Prediction
}

// ---- BM25 baseline: no LLM, just Zoekt -------------------------------------

// BM25 turns the issue text into a keyword query and returns Zoekt's
// BM25-ranked files. It's the floor every smarter system has to beat.
type BM25 struct{ Zoekt *zoekt.Client }

func (BM25) Name() string { return "bm25" }

func (s BM25) Predict(ctx context.Context, it evalset.Item) Prediction {
	start := time.Now()
	p := Prediction{ID: it.ID, Repo: it.Repo}
	terms := Keywords(it.Title+"\n"+it.Body, 12)
	if len(terms) == 0 {
		p.Error = "no keywords"
		return p
	}
	quoted := make([]string, len(terms))
	for i, t := range terms {
		quoted[i] = regexp.QuoteMeta(t)
	}
	// Keep the baseline honest: only source files can be gold, so only
	// rank source files.
	q := fmt.Sprintf(`repo:^%s$ (%s) -file:(^|/)vendor/ -file:_test\.go$ -file:\.(test|spec)\.[jt]sx?$ -file:(^|/)(test|tests|testdata|e2e|__tests__)/ file:\.(go|ts|tsx|js|mjs)$`,
		regexp.QuoteMeta(it.Repo), strings.Join(quoted, " or "))
	res, err := s.Zoekt.Search(ctx, q, &zoekt.Options{MaxDocDisplayCount: 20, UseBM25Scoring: true, MaxWallTime: 10 * time.Second})
	p.Millis = time.Since(start).Milliseconds()
	if err != nil {
		p.Error = err.Error()
		return p
	}
	for _, f := range res.Files {
		p.Ranked = append(p.Ranked, f.FileName)
	}
	return p
}

var (
	identRe = regexp.MustCompile("`([^`\n]{3,60})`|\\b([A-Za-z_][A-Za-z0-9_]*(?:[._][A-Za-z0-9_]+)+|[a-z]+[A-Z][A-Za-z0-9]*|[A-Z][a-z0-9]+[A-Z][A-Za-z0-9]*)\\b")
	wordRe  = regexp.MustCompile(`\b[a-zA-Z]{4,}\b`)
	urlRe   = regexp.MustCompile(`https?://\S+`)
	codeRe  = regexp.MustCompile("(?s)```.*?```")
	stop    = map[string]bool{}
)

func init() {
	for _, w := range strings.Fields(`this that with from have when what which there their they them then than
	would could should about after before into only also just some more most other such like does doing done
	been being were will shall your yours issue issues expected actual behavior behaviour version versions
	using used uses error errors please thanks thank work works working file files code example steps
	reproduce output input description problem following because while where here need needs make makes
	want wants seems seem still even each very much many these those since until able unable case cases
	same different again already instead without within between value values return returns returned
	type types function functions method methods default currently current support supported`) {
		stop[w] = true
	}
}

// Keywords pulls search terms out of issue text: identifiers first (CamelCase,
// snake_case, dotted names, `backticked` code), then the most frequent
// ordinary words. Code blocks are skipped for ordinary words, since stack
// traces and logs drown the signal.
func Keywords(text string, max int) []string {
	text = urlRe.ReplaceAllString(text, " ")
	var out []string
	seen := map[string]bool{}
	add := func(t string) {
		// Keep only characters that are plain text in Zoekt queries; quotes,
		// a leading "-" (negation) and parentheses break the query.
		t = strings.Map(func(r rune) rune {
			if r == '_' || r == '.' || r == '/' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' {
				return r
			}
			return -1
		}, t)
		t = strings.Trim(t, "./")
		if len(t) < 3 || seen[strings.ToLower(t)] || len(out) >= max {
			return
		}
		seen[strings.ToLower(t)] = true
		out = append(out, t)
	}
	for _, m := range identRe.FindAllStringSubmatch(text, -1) {
		t := m[1] + m[2]
		if strings.ContainsAny(t, " (){}") { // backticked expressions: take the longest identifier
			parts := strings.FieldsFunc(t, func(r rune) bool {
				return !(r == '_' || r == '.' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z')
			})
			sort.Slice(parts, func(i, j int) bool { return len(parts[i]) > len(parts[j]) })
			if len(parts) == 0 {
				continue
			}
			t = parts[0]
		}
		add(t)
	}
	counts := map[string]int{}
	for _, w := range wordRe.FindAllString(codeRe.ReplaceAllString(text, " "), -1) {
		w = strings.ToLower(w)
		if !stop[w] {
			counts[w]++
		}
	}
	words := make([]string, 0, len(counts))
	for w := range counts {
		words = append(words, w)
	}
	sort.Slice(words, func(i, j int) bool {
		if counts[words[i]] != counts[words[j]] {
			return counts[words[i]] > counts[words[j]]
		}
		return words[i] < words[j]
	})
	for _, w := range words {
		add(w)
	}
	return out
}

// ---- The agent --------------------------------------------------------------

// AgentSystem runs the full Sleuth agent. Its ranking is the order in which
// files are first cited in the answer: verified citations first, then the
// rest, so a system that cites what it never read doesn't get full credit
// ahead of one that checked.
type AgentSystem struct {
	New      func() *agent.Agent // fresh agent per item (events, budget)
	Label    string
	OnResult func(it evalset.Item, r *agent.Result) int64 // optional: store the run, return its id
}

func (s AgentSystem) Name() string { return s.Label }

func (s AgentSystem) Predict(ctx context.Context, it evalset.Item) Prediction {
	start := time.Now()
	r := s.New().Run(ctx, it.Question())
	p := Prediction{ID: it.ID, Repo: it.Repo, CostUSD: r.CostUSD, Steps: r.Steps,
		Millis: time.Since(start).Milliseconds(), Outcome: string(r.Outcome), Error: r.Error}
	if s.OnResult != nil {
		p.RunID = s.OnResult(it, r)
	}
	p.Ranked = RankFromCitations(r.Citations, it.Repo)
	return p
}

// RankFromCitations orders the distinct files cited for repo: verified first.
func RankFromCitations(cs []agent.Citation, repo string) []string {
	var out []string
	seen := map[string]bool{}
	for _, pass := range []bool{true, false} {
		for _, c := range cs {
			if c.Repo != repo || seen[c.Path] || (c.Status == agent.Verified) != pass {
				continue
			}
			seen[c.Path] = true
			out = append(out, c.Path)
		}
	}
	return out
}

// ---- Memorisation probe: the model with no tools ----------------------------

// Memorize asks the model to name the files from the issue text alone, with
// no access to the code. A high score means the model has seen this repo (or
// this fix) in training, and the agent's score is inflated by memory. This is
// the check from "The SWE-Bench Illusion" (arXiv 2506.12286).
type Memorize struct{ Provider llm.Provider }

func (m Memorize) Name() string { return "memorize:" + m.Provider.Name() }

var pathLineRe = regexp.MustCompile(`(?m)^[\s\-*\d.)]*` + "`?" + `([A-Za-z0-9_./@+-]+\.(?:go|ts|tsx|js|mjs))` + "`?")

func (m Memorize) Predict(ctx context.Context, it evalset.Item) Prediction {
	start := time.Now()
	s := m.Provider.Start("You are a software engineer who knows open-source codebases well. "+
		"You cannot look at any code. Answer from memory only.", nil)
	t, err := s.SendUser(ctx, it.Question()+
		"\n\nList up to 5 file paths, relative to the repository root, most likely first. One path per line, nothing else.")
	p := Prediction{ID: it.ID, Repo: it.Repo, Millis: time.Since(start).Milliseconds(), Steps: 1}
	if err != nil {
		p.Error = err.Error()
		return p
	}
	p.CostUSD = m.Provider.Price(t.Model, t.Usage)
	for _, mm := range pathLineRe.FindAllStringSubmatch(t.Text, -1) {
		p.Ranked = append(p.Ranked, strings.TrimPrefix(mm[1], it.Repo+"/"))
	}
	return p
}
