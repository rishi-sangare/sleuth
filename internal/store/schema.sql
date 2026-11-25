-- Sleuth's Postgres schema. Applied on startup; every statement is idempotent.
--
-- Week 2 stores the SCIP code graph: which symbols exist, where each one is
-- defined, and every place it is used. Positions are stored 0-based, exactly
-- as SCIP gives them; the tools convert to 1-based line numbers for people
-- and the agent.

CREATE EXTENSION IF NOT EXISTS pg_trgm;

-- One row per repo in corpus/lock.json.
CREATE TABLE IF NOT EXISTS repos (
    id      serial PRIMARY KEY,
    name    text NOT NULL UNIQUE,
    tag     text NOT NULL,
    commit  text NOT NULL
);

-- One row per source file that SCIP indexed. path is relative to the repo root.
CREATE TABLE IF NOT EXISTS documents (
    id        bigserial PRIMARY KEY,
    repo_id   int  NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
    path      text NOT NULL,
    language  text NOT NULL DEFAULT '',
    UNIQUE (repo_id, path)
);

-- One row per distinct SCIP symbol string, e.g.
--   scip-go gomod github.com/spf13/cobra v1.10.2 `github.com/spf13/cobra`/Command#ExecuteC().
--
-- symbol_key is the same string with the package version removed. cli depends
-- on cobra v1.10.2, kubernetes might vendor v1.9.1: different symbol strings,
-- same symbol_key. Joining on symbol_key is what makes cross-repo
-- "find references" work. Local symbols (variables inside one function) get
-- a NULL key because they can never be referenced from another file.
CREATE TABLE IF NOT EXISTS symbols (
    id             bigserial PRIMARY KEY,
    symbol         text NOT NULL UNIQUE,
    symbol_key     text,
    display_name   text NOT NULL DEFAULT '',
    kind           text NOT NULL DEFAULT '',
    documentation  text NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS symbols_key_idx  ON symbols (symbol_key);
CREATE INDEX IF NOT EXISTS symbols_name_idx ON symbols (display_name);
CREATE INDEX IF NOT EXISTS symbols_name_trgm_idx ON symbols USING gin (display_name gin_trgm_ops);

-- One row per place a symbol appears in a file. This is the big table
-- (tens of millions of rows for kubernetes), so it has no surrogate key and
-- only the two indexes the tools need.
CREATE TABLE IF NOT EXISTS occurrences (
    document_id      bigint  NOT NULL REFERENCES documents(id) ON DELETE CASCADE,
    symbol_id        bigint  NOT NULL REFERENCES symbols(id),
    start_line       int     NOT NULL,
    start_col        int     NOT NULL,
    end_line         int     NOT NULL,
    end_col          int     NOT NULL,
    is_definition    boolean NOT NULL,
    -- For definitions: the whole body (e.g. the full function), when the
    -- indexer provides it. Lets read tools show a definition in one call.
    enclosing_start  int,
    enclosing_end    int
);
-- "where is this symbol used / defined?"
CREATE INDEX IF NOT EXISTS occurrences_symbol_idx ON occurrences (symbol_id, is_definition);
-- "what symbol is at line L, column C of this file?"
CREATE INDEX IF NOT EXISTS occurrences_position_idx ON occurrences (document_id, start_line);
