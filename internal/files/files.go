// Package files reads source files from the pinned checkouts in data/repos.
// These back the read_file and list_files tools.
package files

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
)

// Limits keep a single tool call from flooding the agent's context.
const (
	DefaultMaxLines = 200
	MaxLinesCap     = 500
	DefaultMaxFiles = 200
)

var (
	ErrNotFound    = errors.New("file not found")
	ErrBadPath     = errors.New("path must be relative and stay inside the repo")
	ErrUnknownRepo = errors.New("unknown repo")
)

// Store reads files under Root/<repo>/.
type Store struct{ Root string }

// Excerpt is a range of lines from one file.
type Excerpt struct {
	Repo       string   `json:"repo"`
	Path       string   `json:"path"`
	StartLine  int      `json:"start_line"` // 1-based, inclusive
	EndLine    int      `json:"end_line"`   // 1-based, inclusive
	TotalLines int      `json:"total_lines"`
	Lines      []string `json:"lines"`
	Truncated  bool     `json:"truncated"` // true if the requested range was cut to the cap
}

// Format renders the excerpt with line numbers, the way the agent sees it.
func (e Excerpt) Format() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s/%s  lines %d-%d of %d\n", e.Repo, e.Path, e.StartLine, e.EndLine, e.TotalLines)
	for i, l := range e.Lines {
		fmt.Fprintf(&b, "%6d  %s\n", e.StartLine+i, l)
	}
	if e.Truncated {
		fmt.Fprintf(&b, "… cut at %d lines; ask for the next range to continue\n", len(e.Lines))
	}
	return b.String()
}

func (s *Store) resolve(repo, p string) (string, error) {
	if repo == "" || strings.ContainsAny(repo, `/\`) || repo == "." || repo == ".." {
		return "", fmt.Errorf("%w: %q", ErrUnknownRepo, repo)
	}
	repoDir := filepath.Join(s.Root, repo)
	if fi, err := os.Stat(repoDir); err != nil || !fi.IsDir() {
		return "", fmt.Errorf("%w: %q", ErrUnknownRepo, repo)
	}
	clean := path.Clean("/" + p)[1:] // strips leading slashes and any ../
	if p == "" || filepath.IsAbs(p) || strings.HasPrefix(path.Clean(p), "..") || clean == "" {
		return "", fmt.Errorf("%w: %q", ErrBadPath, p)
	}
	full := filepath.Join(repoDir, filepath.FromSlash(clean))
	// Refuse symlinks that point outside the repo.
	if real, err := filepath.EvalSymlinks(full); err == nil {
		realRepo, _ := filepath.EvalSymlinks(repoDir)
		if !strings.HasPrefix(real, realRepo+string(filepath.Separator)) {
			return "", fmt.Errorf("%w: %q", ErrBadPath, p)
		}
	}
	return full, nil
}

// Read returns lines start..end (1-based, inclusive). end <= 0 means
// start+DefaultMaxLines-1. Ranges longer than MaxLinesCap are cut.
func (s *Store) Read(repo, p string, start, end int) (Excerpt, error) {
	full, err := s.resolve(repo, p)
	if err != nil {
		return Excerpt{}, err
	}
	data, err := os.ReadFile(full)
	if errors.Is(err, os.ErrNotExist) {
		return Excerpt{}, fmt.Errorf("%w: %s/%s", ErrNotFound, repo, p)
	}
	if err != nil {
		return Excerpt{}, err
	}
	if bytes.IndexByte(data[:min(len(data), 8000)], 0) >= 0 {
		return Excerpt{}, fmt.Errorf("%s/%s is a binary file", repo, p)
	}
	var lines []string
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		lines = append(lines, sc.Text())
	}
	if start < 1 {
		start = 1
	}
	if end <= 0 {
		end = start + DefaultMaxLines - 1
	}
	ex := Excerpt{Repo: repo, Path: p, TotalLines: len(lines)}
	if start > len(lines) {
		return ex, fmt.Errorf("start line %d is past the end of %s/%s (%d lines)", start, repo, p, len(lines))
	}
	if end-start+1 > MaxLinesCap {
		end = start + MaxLinesCap - 1
		ex.Truncated = true
	}
	if end > len(lines) {
		end = len(lines)
	}
	ex.StartLine, ex.EndLine = start, end
	ex.Lines = lines[start-1 : end]
	return ex, nil
}

// List returns tracked files under dir (repo-relative; "" for the root) whose
// path matches glob (path.Match syntax on the file name; "" for all).
// Vendored files are skipped unless includeVendor is set.
func (s *Store) List(ctx context.Context, repo, dir, glob string, includeVendor bool, max int) ([]string, int, error) {
	if max <= 0 {
		max = DefaultMaxFiles
	}
	root, err := s.resolve(repo, ".")
	if err != nil && !errors.Is(err, ErrBadPath) {
		return nil, 0, err
	}
	root = filepath.Join(s.Root, repo)
	args := []string{"ls-files", "-z"}
	if d := strings.Trim(dir, "/"); d != "" {
		if _, err := s.resolve(repo, d); err != nil {
			return nil, 0, err
		}
		args = append(args, "--", d)
	}
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		return nil, 0, fmt.Errorf("git ls-files in %s: %w", repo, err)
	}
	var matched []string
	total := 0
	for _, f := range strings.Split(string(out), "\x00") {
		if f == "" {
			continue
		}
		if !includeVendor && (strings.HasPrefix(f, "vendor/") || strings.Contains(f, "/vendor/")) {
			continue
		}
		if glob != "" {
			if ok, _ := path.Match(glob, path.Base(f)); !ok {
				continue
			}
		}
		total++
		if len(matched) < max {
			matched = append(matched, f)
		}
	}
	return matched, total, nil
}
