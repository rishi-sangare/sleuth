package retrieve

import (
	"regexp"
	"sort"
	"strings"
)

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
