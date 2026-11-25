// Package zoekt is a small client for the zoekt-webserver JSON API
// (POST /api/search, available when the server runs with -rpc).
//
// We define our own structs instead of importing zoekt's Go module: the API
// is plain JSON, and this keeps Sleuth's dependency tree small. Only the
// fields Sleuth uses are decoded.
package zoekt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Options mirrors the subset of zoekt.SearchOptions we send.
type Options struct {
	// Max files returned to us. Zoekt still scores everything it matched.
	MaxDocDisplayCount int `json:",omitempty"`
	// Lines of context around each match.
	NumContextLines int `json:",omitempty"`
	// BM25-style ranking (filename and symbol matches boosted).
	UseBM25Scoring bool `json:",omitempty"`
	// Server-side time limit. time.Duration encodes as nanoseconds, which is
	// what zoekt expects.
	MaxWallTime time.Duration `json:",omitempty"`
}

type request struct {
	Q    string
	Opts *Options `json:",omitempty"`
}

// LineMatch is one matching line. Zoekt sends Line/Before/After as []byte,
// which JSON encodes as base64; encoding/json decodes them back for us.
type LineMatch struct {
	Line       []byte
	LineNumber int
	Before     []byte
	After      []byte
	Score      float64
}

// FileMatch is one matching file.
type FileMatch struct {
	FileName    string
	Repository  string
	Language    string
	Score       float64
	LineMatches []LineMatch
}

// Stats is the subset of zoekt's search stats we report.
type Stats struct {
	FileCount     int // files with at least one match
	MatchCount    int // total matches
	ShardsSkipped int
	Duration      int64 // nanoseconds
}

// Result is the decoded search response.
type Result struct {
	Stats
	Files []FileMatch
}

// Client talks to one zoekt-webserver.
type Client struct {
	BaseURL string       // e.g. http://localhost:6070
	HTTP    *http.Client // nil means a client with a 30s timeout
}

// ErrBadQuery means zoekt rejected the query syntax (HTTP 400). Callers such
// as the agent should treat this differently from the server being down.
var ErrBadQuery = errors.New("zoekt rejected the query")

// Search runs a query. Errors are never swallowed: a failed search returns an
// error, not an empty result, so callers can tell "nothing found" from "broken".
func (c *Client) Search(ctx context.Context, q string, opts *Options) (*Result, error) {
	if strings.TrimSpace(q) == "" {
		return nil, fmt.Errorf("%w: empty query", ErrBadQuery)
	}
	body, err := json.Marshal(request{Q: q, Opts: opts})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(c.BaseURL, "/")+"/api/search", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("zoekt unreachable at %s: %w", c.BaseURL, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, err
	}

	if resp.StatusCode != http.StatusOK {
		var e struct{ Error string }
		_ = json.Unmarshal(raw, &e)
		msg := e.Error
		if msg == "" {
			msg = strings.TrimSpace(string(raw))
		}
		if resp.StatusCode == http.StatusBadRequest {
			return nil, fmt.Errorf("%w: %s", ErrBadQuery, msg)
		}
		return nil, fmt.Errorf("zoekt HTTP %d: %s", resp.StatusCode, msg)
	}

	var reply struct{ Result *Result }
	if err := json.Unmarshal(raw, &reply); err != nil {
		return nil, fmt.Errorf("decode zoekt reply: %w", err)
	}
	if reply.Result == nil {
		return &Result{}, nil
	}
	return reply.Result, nil
}
