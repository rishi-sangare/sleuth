// Package corpus loads the list of repos Sleuth works on, clones each one at
// its pinned tag, and records the exact commit in a lock file.
package corpus

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Repo is one entry in corpus/repos.yaml.
type Repo struct {
	Name string `yaml:"name"`
	URL  string `yaml:"url"`
	Tag  string `yaml:"tag"`
	Lang string `yaml:"lang"`
	Note string `yaml:"note"`
}

// Config is the whole repos.yaml file.
type Config struct {
	Repos []Repo `yaml:"repos"`
}

// Locked is what we record after cloning: the tag resolved to a commit.
type Locked struct {
	Name     string    `json:"name"`
	URL      string    `json:"url"`
	Tag      string    `json:"tag"`
	Commit   string    `json:"commit"`
	SyncedAt time.Time `json:"synced_at"`
}

// Load reads and validates repos.yaml.
func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Config
	if err := yaml.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

// Validate catches mistakes in repos.yaml before we touch the network.
func (c *Config) Validate() error {
	if len(c.Repos) == 0 {
		return errors.New("repos.yaml lists no repos")
	}
	seen := map[string]bool{}
	for i, r := range c.Repos {
		switch {
		case r.Name == "":
			return fmt.Errorf("repo #%d has no name", i+1)
		case r.URL == "":
			return fmt.Errorf("repo %q has no url", r.Name)
		case r.Tag == "":
			return fmt.Errorf("repo %q has no tag (every repo must be pinned)", r.Name)
		case strings.ContainsAny(r.Name, `/\ `):
			return fmt.Errorf("repo name %q must be a plain directory name", r.Name)
		case seen[r.Name]:
			return fmt.Errorf("repo %q is listed twice", r.Name)
		}
		seen[r.Name] = true
	}
	return nil
}

// Sync makes sure dir/<name> holds the repo checked out at its tag and
// returns the resolved commit. An existing clone at the right tag is reused.
//
// Clones are shallow (depth 1) to save disk. Week 2+ needs history for
// commit_search; we deepen those clones then.
func Sync(ctx context.Context, r Repo, dir string) (Locked, error) {
	dest := filepath.Join(dir, r.Name)
	if _, err := os.Stat(filepath.Join(dest, ".git")); err == nil {
		// Already cloned. Make sure HEAD is the tag we want.
		head, err := git(ctx, dest, "rev-parse", "HEAD")
		if err != nil {
			return Locked{}, err
		}
		tagCommit, err := git(ctx, dest, "rev-parse", r.Tag+"^{commit}")
		if err == nil && tagCommit == head {
			return lock(r, head), nil
		}
		// Wrong or missing tag: fetch it and check it out.
		if _, err := git(ctx, dest, "fetch", "--depth", "1", "origin", "tag", r.Tag); err != nil {
			return Locked{}, err
		}
		if _, err := git(ctx, dest, "checkout", "-q", r.Tag); err != nil {
			return Locked{}, err
		}
	} else {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return Locked{}, err
		}
		if _, err := git(ctx, dir, "clone", "-q", "--depth", "1", "--branch", r.Tag,
			"--single-branch", r.URL, r.Name); err != nil {
			return Locked{}, err
		}
	}
	head, err := git(ctx, dest, "rev-parse", "HEAD")
	if err != nil {
		return Locked{}, err
	}
	return lock(r, head), nil
}

func lock(r Repo, commit string) Locked {
	return Locked{Name: r.Name, URL: r.URL, Tag: r.Tag, Commit: commit, SyncedAt: time.Now().UTC()}
}

// WriteLock saves the resolved commits as pretty JSON.
func WriteLock(path string, locked []Locked) error {
	b, err := json.MarshalIndent(locked, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o644)
}

// git runs a git command in dir and returns trimmed stdout.
func git(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s (in %s): %w: %s", strings.Join(args, " "), dir, err, strings.TrimSpace(errb.String()))
	}
	return strings.TrimSpace(out.String()), nil
}
