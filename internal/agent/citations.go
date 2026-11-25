package agent

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"

	"github.com/rishi-sangare/sleuth/internal/files"
	"github.com/rishi-sangare/sleuth/internal/tools"
)

// Citation is one repo/path:line or repo/path:start-end reference in an answer.
type Citation struct {
	Raw    string `json:"raw"`
	Repo   string `json:"repo"`
	Path   string `json:"path"`
	Start  int    `json:"start"`
	End    int    `json:"end"`
	Status Status `json:"status"`
	Reason string `json:"reason,omitempty"`
}

// Status is the checker's verdict on one citation.
type Status string

const (
	// Verified: the lines exist and the agent was shown them during the run.
	Verified Status = "verified"
	// NotSeen: the lines exist but the agent never looked at them, so the
	// claim is unsupported by this run's evidence (it may be from memory).
	NotSeen Status = "not_seen"
	// Invalid: unknown repo, missing file, or lines past the end of the file.
	Invalid Status = "invalid"
)

// citeRe matches repo/path:12 or repo/path:12-30. The path must contain a dot
// somewhere (a file extension) so prose like "lines 3:4" doesn't match.
var citeRe = regexp.MustCompile("([A-Za-z0-9_.-]+)/([A-Za-z0-9_./@+-]*\\.[A-Za-z0-9]+):(\\d+)(?:-(\\d+))?")

// Ledger records every line range the agent was shown, per file.
type Ledger struct {
	seen map[string][][2]int // "repo/path" -> ranges
}

func NewLedger() *Ledger { return &Ledger{seen: map[string][][2]int{}} }

// Add records spans from one tool result.
func (l *Ledger) Add(spans []tools.Span) {
	for _, s := range spans {
		k := s.Repo + "/" + s.Path
		l.seen[k] = append(l.seen[k], [2]int{s.Start, s.End})
	}
}

// Covered reports whether repo/path lines start..end overlap anything seen.
// Overlap, not full containment: citing a function's range after reading
// its first 40 lines is fine; citing a file the agent never opened is not.
func (l *Ledger) Covered(repo, path string, start, end int) bool {
	for _, r := range l.seen[repo+"/"+path] {
		if start <= r[1] && end >= r[0] {
			return true
		}
	}
	return false
}

// Files returns how many distinct files the agent saw.
func (l *Ledger) Files() int { return len(l.seen) }

// CheckCitations extracts and checks every citation in an answer.
// repos is the set of known repo names; fs reads files to check ranges exist.
func CheckCitations(answer string, repos map[string]bool, fs *files.Store, led *Ledger) []Citation {
	var out []Citation
	dup := map[string]bool{}
	for _, m := range citeRe.FindAllStringSubmatch(answer, -1) {
		c := Citation{Raw: m[0], Repo: m[1], Path: m[2]}
		if dup[c.Raw] {
			continue
		}
		dup[c.Raw] = true
		c.Start, _ = strconv.Atoi(m[3])
		c.End = c.Start
		if m[4] != "" {
			c.End, _ = strconv.Atoi(m[4])
		}
		switch {
		case !repos[c.Repo]:
			c.Status, c.Reason = Invalid, fmt.Sprintf("unknown repo %q", c.Repo)
		case c.End < c.Start:
			c.Status, c.Reason = Invalid, "end line before start line"
		default:
			ex, err := fs.Read(c.Repo, c.Path, 1, 1)
			switch {
			case err != nil:
				c.Status, c.Reason = Invalid, "file does not exist"
			case c.End > ex.TotalLines:
				c.Status, c.Reason = Invalid, fmt.Sprintf("file has only %d lines", ex.TotalLines)
			case !led.Covered(c.Repo, c.Path, c.Start, c.End):
				c.Status, c.Reason = NotSeen, "the agent never viewed these lines in this run"
			default:
				c.Status = Verified
			}
		}
		out = append(out, c)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Status < out[j].Status })
	return out
}

// Bad returns the citations that are not verified.
func Bad(cs []Citation) []Citation {
	var out []Citation
	for _, c := range cs {
		if c.Status != Verified {
			out = append(out, c)
		}
	}
	return out
}
