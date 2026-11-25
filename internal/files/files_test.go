package files

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func fixture(t *testing.T) *Store {
	t.Helper()
	root := t.TempDir()
	repo := filepath.Join(root, "demo")
	write := func(p, body string) {
		full := filepath.Join(repo, p)
		os.MkdirAll(filepath.Dir(full), 0o755)
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var long strings.Builder
	for i := 1; i <= 700; i++ {
		fmt.Fprintf(&long, "line %d\n", i)
	}
	write("main.go", "package main\n\nfunc main() {}\n")
	write("pkg/util.go", "package pkg\n")
	write("pkg/util_test.go", "package pkg\n")
	write("vendor/x/x.go", "package x\n")
	write("big.txt", long.String())
	write("bin.dat", "ab\x00cd")
	for _, args := range [][]string{{"init", "-q"}, {"add", "."}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	// Something outside the repo that a bad path might try to reach.
	os.WriteFile(filepath.Join(root, "secret.txt"), []byte("nope"), 0o644)
	os.Symlink(filepath.Join(root, "secret.txt"), filepath.Join(repo, "escape.txt"))
	return &Store{Root: root}
}

func TestReadRange(t *testing.T) {
	s := fixture(t)
	ex, err := s.Read("demo", "main.go", 3, 3)
	if err != nil {
		t.Fatal(err)
	}
	if ex.StartLine != 3 || ex.EndLine != 3 || ex.Lines[0] != "func main() {}" || ex.TotalLines != 3 {
		t.Fatalf("excerpt = %+v", ex)
	}
	if !strings.Contains(ex.Format(), "     3  func main() {}") {
		t.Fatalf("format:\n%s", ex.Format())
	}
}

func TestReadCapsLongRanges(t *testing.T) {
	s := fixture(t)
	ex, err := s.Read("demo", "big.txt", 1, 700)
	if err != nil {
		t.Fatal(err)
	}
	if len(ex.Lines) != MaxLinesCap || !ex.Truncated || ex.EndLine != MaxLinesCap {
		t.Fatalf("got %d lines, truncated=%v", len(ex.Lines), ex.Truncated)
	}
	def, _ := s.Read("demo", "big.txt", 650, 0) // default length, clipped at EOF
	if def.StartLine != 650 || def.EndLine != 700 || def.Truncated {
		t.Fatalf("default range = %d-%d truncated=%v", def.StartLine, def.EndLine, def.Truncated)
	}
}

func TestReadRejectsBadInput(t *testing.T) {
	s := fixture(t)
	cases := []struct {
		repo, path string
		want       error
	}{
		{"demo", "../secret.txt", ErrBadPath},
		{"demo", "/etc/passwd", ErrBadPath},
		{"demo", "escape.txt", ErrBadPath}, // symlink pointing outside
		{"demo", "nope.go", ErrNotFound},
		{"../demo", "main.go", ErrUnknownRepo},
		{"missing", "main.go", ErrUnknownRepo},
	}
	for _, c := range cases {
		if _, err := s.Read(c.repo, c.path, 1, 0); !errors.Is(err, c.want) {
			t.Errorf("Read(%q, %q) = %v, want %v", c.repo, c.path, err, c.want)
		}
	}
	if _, err := s.Read("demo", "bin.dat", 1, 0); err == nil || !strings.Contains(err.Error(), "binary") {
		t.Errorf("binary file: %v", err)
	}
	if _, err := s.Read("demo", "main.go", 99, 0); err == nil {
		t.Error("start past EOF should error")
	}
}

func TestList(t *testing.T) {
	s := fixture(t)
	ctx := context.Background()
	all, total, err := s.List(ctx, "demo", "", "", false, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range all {
		if strings.HasPrefix(f, "vendor/") {
			t.Fatalf("vendor file listed: %v", all)
		}
	}
	if total != 5 { // main, util, util_test, big, bin (escape.txt is untracked)
		t.Fatalf("total = %d (%v)", total, all)
	}
	tests, _, _ := s.List(ctx, "demo", "pkg", "*_test.go", false, 0)
	if len(tests) != 1 || tests[0] != "pkg/util_test.go" {
		t.Fatalf("tests = %v", tests)
	}
	withVendor, _, _ := s.List(ctx, "demo", "", "*.go", true, 0)
	if len(withVendor) != 4 {
		t.Fatalf("with vendor = %v", withVendor)
	}
	capped, total2, _ := s.List(ctx, "demo", "", "", false, 2)
	if len(capped) != 2 || total2 != 5 {
		t.Fatalf("capped = %v total = %d", capped, total2)
	}
}
