package zoekt

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// fakeZoekt answers like zoekt-webserver does, so these tests need no index.
func fakeZoekt(t *testing.T, handler func(q string) (int, any)) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/search" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		var req struct {
			Q    string
			Opts map[string]any
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatal(err)
		}
		status, body := handler(req.Q)
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(body)
	}))
	t.Cleanup(srv.Close)
	return &Client{BaseURL: srv.URL}
}

func TestSearchDecodesBase64Lines(t *testing.T) {
	c := fakeZoekt(t, func(q string) (int, any) {
		if q != "func Execute" {
			t.Errorf("query = %q", q)
		}
		return 200, map[string]any{"Result": map[string]any{
			"FileCount": 1, "MatchCount": 1,
			"Files": []map[string]any{{
				"FileName": "command.go", "Repository": "cobra", "Language": "Go", "Score": 12.5,
				// []byte fields arrive base64-encoded: "func (c *Command) Execute() error {"
				"LineMatches": []map[string]any{{"Line": "ZnVuYyAoYyAqQ29tbWFuZCkgRXhlY3V0ZSgpIGVycm9yIHs=", "LineNumber": 1071}},
			}},
		}}
	})
	res, err := c.Search(context.Background(), "func Execute", &Options{MaxDocDisplayCount: 5})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Files) != 1 || res.Files[0].Repository != "cobra" {
		t.Fatalf("files = %+v", res.Files)
	}
	lm := res.Files[0].LineMatches[0]
	if string(lm.Line) != "func (c *Command) Execute() error {" || lm.LineNumber != 1071 {
		t.Fatalf("line match = %q at %d", lm.Line, lm.LineNumber)
	}
}

func TestBadQueryIsTyped(t *testing.T) {
	c := fakeZoekt(t, func(string) (int, any) {
		return 400, map[string]string{"Error": "regexp: missing closing )"}
	})
	_, err := c.Search(context.Background(), "foo(", nil)
	if !errors.Is(err, ErrBadQuery) {
		t.Fatalf("want ErrBadQuery, got %v", err)
	}
}

func TestServerErrorIsNotEmptyResult(t *testing.T) {
	c := fakeZoekt(t, func(string) (int, any) {
		return 500, map[string]string{"Error": "shard crashed"}
	})
	res, err := c.Search(context.Background(), "x", nil)
	if err == nil || errors.Is(err, ErrBadQuery) || res != nil {
		t.Fatalf("want a non-query error and no result, got %v %v", res, err)
	}
}

func TestEmptyQueryRejectedLocally(t *testing.T) {
	c := &Client{BaseURL: "http://127.0.0.1:1"} // never called
	if _, err := c.Search(context.Background(), "  ", nil); !errors.Is(err, ErrBadQuery) {
		t.Fatalf("want ErrBadQuery, got %v", err)
	}
}

func TestUnreachableServer(t *testing.T) {
	c := &Client{BaseURL: "http://127.0.0.1:1"}
	if _, err := c.Search(context.Background(), "x", nil); err == nil {
		t.Fatal("want an error for an unreachable server")
	}
}
