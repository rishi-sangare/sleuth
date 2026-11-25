package tools

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/rishi-sangare/sleuth/internal/files"
	"github.com/rishi-sangare/sleuth/internal/nav"
	"github.com/rishi-sangare/sleuth/internal/store"
	"github.com/rishi-sangare/sleuth/internal/zoekt"
)

// These run every tool against the real corpus (Zoekt on :6070, Postgres with
// the SCIP data, clones in data/repos). They skip when any of those is missing,
// e.g. in CI.
func realDeps(t *testing.T) map[string]Tool {
	t.Helper()
	if _, err := os.Stat("../../data/repos/cobra/command.go"); err != nil {
		t.Skip("no cloned corpus")
	}
	if resp, err := http.Get("http://localhost:6070/"); err != nil {
		t.Skip("zoekt-webserver not running")
	} else {
		resp.Body.Close()
	}
	db, err := store.Open(context.Background(), store.URL())
	if err != nil {
		t.Skip("no Postgres")
	}
	t.Cleanup(db.Close)
	var n int
	if db.QueryRow(context.Background(), `SELECT count(*) FROM repos`).Scan(&n); n == 0 {
		t.Skip("SCIP data not loaded")
	}
	m := map[string]Tool{}
	for _, tl := range All(Deps{Zoekt: &zoekt.Client{BaseURL: "http://localhost:6070"}, Nav: &nav.Nav{DB: db}, Files: &files.Store{Root: "../../data/repos"}}) {
		m[tl.Def.Name] = tl
	}
	return m
}

func run(t *testing.T, tl Tool, input string) (Result, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), tl.Timeout)
	defer cancel()
	return tl.Run(ctx, json.RawMessage(input))
}

func TestRealTools(t *testing.T) {
	ts := realDeps(t)

	res, err := run(t, ts["keyword_search"], `{"query":"sym:ExecuteC repo:^cobra$","max_files":3}`)
	if err != nil || !strings.Contains(res.Text, "cobra/command.go") || len(res.Spans) == 0 {
		t.Fatalf("keyword_search: %v\n%s", err, res.Text)
	}
	if res, _ := run(t, ts["keyword_search"], `{"query":"sym:Execute repo:kubernetes","max_files":30}`); strings.Contains(res.Text, "/vendor/") {
		t.Fatalf("vendor not excluded:\n%s", res.Text)
	}
	if _, err := run(t, ts["keyword_search"], `{"query":"\"func (c\""}`); !errors.Is(err, ErrBadInput) {
		t.Fatalf("bad regex should be ErrBadInput, got %v", err)
	}

	res, err = run(t, ts["go_to_definition"], `{"repo":"caddy","path":"cmd/main.go","line":72,"column":36}`)
	if err != nil || !strings.Contains(res.Text, "defined at cobra/command.go:1070") || len(res.Spans) == 0 {
		t.Fatalf("go_to_definition cross-repo: %v\n%s", err, res.Text)
	}

	res, err = run(t, ts["find_references"], `{"repo":"cobra","path":"command.go","line":1070,"column":19,"in_repo":"caddy"}`)
	if err != nil || !strings.Contains(res.Text, "caddy/cmd/main.go:72") {
		t.Fatalf("find_references: %v\n%s", err, res.Text)
	}

	res, err = run(t, ts["read_file"], `{"repo":"cobra","path":"command.go","start_line":1070,"end_line":1073}`)
	if err != nil || len(res.Spans) != 1 || res.Spans[0].Start != 1070 || res.Spans[0].End != 1073 {
		t.Fatalf("read_file: %v %+v", err, res.Spans)
	}
	if _, err := run(t, ts["read_file"], `{"repo":"cobra","path":"../etc/passwd"}`); !errors.Is(err, ErrBadInput) {
		t.Fatalf("path escape should be ErrBadInput, got %v", err)
	}

	res, err = run(t, ts["list_files"], `{"repo":"etcd","dir":"server/lease","glob":"*_test.go"}`)
	if err != nil || !strings.Contains(res.Text, "server/lease/") {
		t.Fatalf("list_files: %v\n%s", err, res.Text)
	}
}
