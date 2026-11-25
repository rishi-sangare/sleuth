// Package store opens Sleuth's Postgres database and applies the schema.
package store

import (
	"context"
	_ "embed"
	"fmt"
	"os"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Schema is the SQL applied by Open (exported for tests that use their own
// search_path).
//
//go:embed schema.sql
var Schema string

// DefaultURL matches the Docker container from the README.
const DefaultURL = "postgres://sleuth:sleuth@localhost:5433/sleuth"

// URL returns $SLEUTH_DB or the default.
func URL() string {
	if u := os.Getenv("SLEUTH_DB"); u != "" {
		return u
	}
	return DefaultURL
}

// Open connects and makes sure the schema exists.
func Open(ctx context.Context, url string) (*pgxpool.Pool, error) {
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, err
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("postgres unreachable at %s (is the sleuth-pg container running?): %w", url, err)
	}
	if _, err := pool.Exec(ctx, Schema); err != nil {
		pool.Close()
		return nil, fmt.Errorf("apply schema: %w", err)
	}
	return pool, nil
}
