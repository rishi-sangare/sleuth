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

-- Week 3: every agent run and every step in it, so a bad answer can be
-- replayed and debugged later, and so the eval (week 4) can compare runs.
CREATE TABLE IF NOT EXISTS runs (
    id            bigserial PRIMARY KEY,
    question      text        NOT NULL,
    provider      text        NOT NULL,
    outcome       text        NOT NULL,
    answer        text        NOT NULL DEFAULT '',
    citations     jsonb       NOT NULL DEFAULT '[]',
    steps         int         NOT NULL,
    tool_calls    int         NOT NULL,
    input_tokens  bigint      NOT NULL,
    output_tokens bigint      NOT NULL,
    cache_read_tokens  bigint NOT NULL,
    cache_write_tokens bigint NOT NULL,
    cost_usd      numeric(10,4) NOT NULL,
    duration_ms   int         NOT NULL,
    repaired      boolean     NOT NULL,
    files_seen    int         NOT NULL,
    error         text        NOT NULL DEFAULT '',
    created_at    timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS run_steps (
    run_id      bigint  NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
    seq         int     NOT NULL,           -- order within the run
    step        int     NOT NULL,           -- model step this belongs to
    kind        text    NOT NULL,           -- model | tool
    tool        text    NOT NULL DEFAULT '',
    input       jsonb,
    output      text    NOT NULL DEFAULT '',
    is_error    boolean NOT NULL DEFAULT false,
    duration_ms int     NOT NULL,
    model       text    NOT NULL DEFAULT '',
    input_tokens  bigint NOT NULL DEFAULT 0,
    output_tokens bigint NOT NULL DEFAULT 0,
    PRIMARY KEY (run_id, seq)
);

-- Week 5: one row per function, method or type body, with its embedding.
-- halfvec (16-bit floats) halves storage with no measurable retrieval loss
-- for cosine search; 1024 dims = Qwen3-Embedding-0.6B.
CREATE EXTENSION IF NOT EXISTS vector;
CREATE TABLE IF NOT EXISTS chunks (
    id          bigint PRIMARY KEY,          -- line number in data/chunks.jsonl
    repo        text   NOT NULL,
    path        text   NOT NULL,
    start_line  int    NOT NULL,             -- 1-based, inclusive
    end_line    int    NOT NULL,
    name        text   NOT NULL,
    kind        text   NOT NULL,
    embedding   halfvec(1024)
);
CREATE INDEX IF NOT EXISTS chunks_repo_idx ON chunks (repo);
