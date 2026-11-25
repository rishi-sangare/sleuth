// Package evalset builds Sleuth's localization eval set from real GitHub
// history: an issue is the question, and the source files changed by the
// pull request that closed it are the answer.
//
// Design choices, each from published work (see notes/week-04.md):
//   - Only issues created on or after a cutoff (default 2025-07-01) and fixed
//     by PRs merged before the repo's pinned commit, so the fix is in our
//     snapshot and the issue is less likely to be in a model's training data.
//   - Gold files are source files only: tests, docs, generated code, module
//     files and vendored code are removed (Loc-Bench's exclusion rules).
//   - PRs touching more than 5 gold files are dropped; they're refactors,
//     not localization questions.
//   - Issues that already name a gold file are kept but tagged "leaky", so
//     results can be reported with and without them.
package evalset

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Item is one eval question.
type Item struct {
	ID       string    `json:"id"` // repo#issue
	Repo     string    `json:"repo"`
	Issue    int       `json:"issue"`
	Title    string    `json:"title"`
	Body     string    `json:"body"`
	Created  time.Time `json:"created"`
	PR       int       `json:"pr"`
	Merged   time.Time `json:"merged"`
	Gold     []string  `json:"gold"`              // repo-relative source files changed by the fix
	Dropped  []string  `json:"dropped,omitempty"` // other changed files, with the rule that dropped them
	Leaky    bool      `json:"leaky,omitempty"`   // issue text names a gold file
	Language string    `json:"language"`
}

// Question is the text the system under test sees.
func (it Item) Question() string {
	return fmt.Sprintf("GitHub issue in %s: %s\n\n%s\n\nWhich source files in %s would need to change to fix this?",
		it.Repo, it.Title, it.Body, it.Repo)
}

// Rejected records why a candidate was not used (kept for the notes).
type Rejected struct {
	ID     string `json:"id"`
	Reason string `json:"reason"`
}

// MineOptions controls one repo's mining.
type MineOptions struct {
	Owner, Name string // GitHub owner/name, e.g. spf13/cobra
	Repo        string // our repo name, e.g. cobra
	RepoDir     string // data/repos/<repo>
	Since       time.Time
	Until       time.Time // the pinned commit's date
	MaxPRs      int       // how many merged PRs to look at
	Language    string
}

type ghPR struct {
	Number   int       `json:"number"`
	MergedAt time.Time `json:"mergedAt"`
	Issues   struct {
		Nodes []struct {
			Number    int       `json:"number"`
			Title     string    `json:"title"`
			Body      string    `json:"body"`
			CreatedAt time.Time `json:"createdAt"`
			Repo      struct {
				NameWithOwner string `json:"nameWithOwner"`
			} `json:"repository"`
		} `json:"nodes"`
	} `json:"closingIssuesReferences"`
	Files struct {
		TotalCount int `json:"totalCount"`
		Nodes      []struct {
			Path       string `json:"path"`
			ChangeType string `json:"changeType"`
		} `json:"nodes"`
	} `json:"files"`
}

const searchQuery = `query($q: String!, $cursor: String) {
  search(query: $q, type: ISSUE, first: 50, after: $cursor) {
    issueCount
    pageInfo { hasNextPage endCursor }
    nodes { ... on PullRequest {
      number mergedAt
      closingIssuesReferences(first: 3) { nodes { number title body createdAt repository { nameWithOwner } } }
      files(first: 60) { totalCount nodes { path changeType } }
    } }
  }
}`

// Mine fetches candidate PRs for one repo with the gh CLI and turns them into
// items. It returns the kept items and the rejected candidates with reasons.
func Mine(ctx context.Context, o MineOptions) ([]Item, []Rejected, error) {
	q := fmt.Sprintf("repo:%s/%s is:pr is:merged linked:issue merged:%s..%s sort:created-desc",
		o.Owner, o.Name, o.Since.Format("2006-01-02"), o.Until.Format("2006-01-02"))
	var prs []ghPR
	cursor := ""
	for len(prs) < o.MaxPRs {
		args := []string{"api", "graphql", "-f", "query=" + searchQuery, "-f", "q=" + q}
		if cursor != "" {
			args = append(args, "-f", "cursor="+cursor)
		}
		out, err := exec.CommandContext(ctx, "gh", args...).Output()
		if err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				return nil, nil, fmt.Errorf("gh api graphql (%s): %w: %s", o.Repo, err, ee.Stderr)
			}
			return nil, nil, err
		}
		var page struct {
			Data struct {
				Search struct {
					PageInfo struct {
						HasNextPage bool   `json:"hasNextPage"`
						EndCursor   string `json:"endCursor"`
					} `json:"pageInfo"`
					Nodes []ghPR `json:"nodes"`
				} `json:"search"`
			} `json:"data"`
		}
		if err := json.Unmarshal(out, &page); err != nil {
			return nil, nil, err
		}
		prs = append(prs, page.Data.Search.Nodes...)
		if !page.Data.Search.PageInfo.HasNextPage {
			break
		}
		cursor = page.Data.Search.PageInfo.EndCursor
	}

	var items []Item
	var rejected []Rejected
	seen := map[int]bool{}
	for _, pr := range prs {
		for _, is := range pr.Issues.Nodes {
			id := fmt.Sprintf("%s#%d", o.Repo, is.Number)
			reject := func(reason string) { rejected = append(rejected, Rejected{id, reason}) }
			switch {
			case seen[is.Number]:
				continue
			case !strings.EqualFold(is.Repo.NameWithOwner, o.Owner+"/"+o.Name):
				reject("issue is in another repo")
				continue
			case is.CreatedAt.Before(o.Since):
				reject("issue created before cutoff " + o.Since.Format("2006-01-02"))
				continue
			case pr.MergedAt.After(o.Until):
				reject("fix merged after the pinned commit")
				continue
			case pr.Files.TotalCount > len(pr.Files.Nodes):
				reject(fmt.Sprintf("PR changes %d files (too many to list)", pr.Files.TotalCount))
				continue
			}
			seen[is.Number] = true
			it := Item{ID: id, Repo: o.Repo, Issue: is.Number, Title: is.Title, Body: cleanBody(is.Body),
				Created: is.CreatedAt, PR: pr.Number, Merged: pr.MergedAt, Language: o.Language}
			for _, f := range pr.Files.Nodes {
				if why := excluded(f.Path, f.ChangeType); why != "" {
					it.Dropped = append(it.Dropped, f.Path+" ("+why+")")
					continue
				}
				if _, err := os.Stat(filepath.Join(o.RepoDir, filepath.FromSlash(f.Path))); err != nil {
					it.Dropped = append(it.Dropped, f.Path+" (not in pinned snapshot)")
					continue
				}
				it.Gold = append(it.Gold, f.Path)
			}
			sort.Strings(it.Gold)
			switch {
			case len(it.Gold) == 0:
				reject("no source files left after cleaning")
				continue
			case len(it.Gold) > 5:
				reject(fmt.Sprintf("%d source files changed (cap is 5)", len(it.Gold)))
				continue
			case len(strings.TrimSpace(it.Title+it.Body)) < 40:
				reject("issue text too short to be a question")
				continue
			}
			it.Leaky = mentionsGold(it.Title+"\n"+it.Body, it.Gold)
			items = append(items, it)
		}
	}
	return items, rejected, nil
}

var (
	testRe = regexp.MustCompile(`(_test\.go$|\.test\.[jt]sx?$|\.spec\.[jt]sx?$|(^|/)(test|tests|testdata|testing|e2e|__tests__|test-utils|fixtures?)/)`)
	genRe  = regexp.MustCompile(`(\.pb\.go$|\.pb\.gw\.go$|zz_generated|_generated\.go$|generated\.[a-z]+$|(^|/)generated/|\.gen\.go$|_string\.go$)`)
	srcRe  = regexp.MustCompile(`\.(go|ts|tsx|js|mjs|cjs)$`)
)

// excluded returns why a changed file is not a gold file, or "".
func excluded(p, changeType string) string {
	switch {
	case changeType == "DELETED":
		return "deleted"
	case strings.HasPrefix(p, "vendor/") || strings.Contains(p, "/vendor/") || strings.Contains(p, "node_modules/"):
		return "vendored"
	case testRe.MatchString(p):
		return "test"
	case genRe.MatchString(p):
		return "generated"
	case !srcRe.MatchString(p):
		return "not source (" + path.Ext(p) + ")"
	case strings.HasSuffix(p, ".d.ts"):
		return "type declarations"
	}
	return ""
}

var htmlComment = regexp.MustCompile(`(?s)<!--.*?-->`)

// cleanBody strips issue-template comments and caps the length.
func cleanBody(s string) string {
	s = htmlComment.ReplaceAllString(s, "")
	s = strings.TrimSpace(s)
	if len(s) > 4000 {
		s = s[:4000] + "\n[…truncated]"
	}
	return s
}

// mentionsGold reports whether the issue names a gold file by path or by file
// name (e.g. "command.go").
func mentionsGold(text string, gold []string) bool {
	low := strings.ToLower(text)
	for _, g := range gold {
		if strings.Contains(low, strings.ToLower(g)) || strings.Contains(low, strings.ToLower(path.Base(g))) {
			return true
		}
	}
	return false
}
