package corpus

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidate(t *testing.T) {
	ok := Repo{Name: "a", URL: "u", Tag: "v1"}
	cases := []struct {
		name    string
		repos   []Repo
		wantErr string // "" means valid
	}{
		{"valid", []Repo{ok}, ""},
		{"empty", nil, "no repos"},
		{"no name", []Repo{{URL: "u", Tag: "v1"}}, "no name"},
		{"no url", []Repo{{Name: "a", Tag: "v1"}}, "no url"},
		{"unpinned", []Repo{{Name: "a", URL: "u"}}, "no tag"},
		{"slash in name", []Repo{{Name: "a/b", URL: "u", Tag: "v1"}}, "plain directory"},
		{"duplicate", []Repo{ok, ok}, "twice"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := (&Config{Repos: tc.repos}).Validate()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("want valid, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("want error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestLoadRealConfig(t *testing.T) {
	c, err := Load("../../corpus/repos.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Repos) < 10 {
		t.Fatalf("expected the full corpus, got %d repos", len(c.Repos))
	}
}

// TestSyncLocalRepo clones a tiny repo made on the fly, so the test needs no network.
func TestSyncLocalRepo(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	src := t.TempDir()
	run := func(args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = src
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-q")
	os.WriteFile(filepath.Join(src, "main.go"), []byte("package main\n"), 0o644)
	run("add", ".")
	run("commit", "-qm", "first")
	run("tag", "v0.1.0")
	want := run("rev-parse", "HEAD")

	dir := t.TempDir()
	r := Repo{Name: "tiny", URL: "file://" + src, Tag: "v0.1.0"}
	got, err := Sync(context.Background(), r, dir)
	if err != nil {
		t.Fatal(err)
	}
	if got.Commit != want {
		t.Fatalf("commit = %s, want %s", got.Commit, want)
	}
	// Second sync reuses the clone and gives the same answer.
	again, err := Sync(context.Background(), r, dir)
	if err != nil || again.Commit != want {
		t.Fatalf("resync: %v %s", err, again.Commit)
	}
}
