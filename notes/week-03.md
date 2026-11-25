# Week 3: the agent loop

## What got built

- `internal/llm`: a small `Provider` / `Session` interface, and a Claude
  implementation on the official Go SDK (`anthropic-sdk-go/v2`). The loop never
  sees SDK types; each session keeps the native history, so Claude's thinking
  blocks are sent back unchanged without the loop knowing they exist. The same
  interface takes a scripted fake (tests) and, in week 7, the local model.
  - Model: `claude-opus-5-5` by default, effort set explicitly (`medium`),
    because Opus 5.5 can't turn thinking off and effort is the main cost lever.
  - Server-side refusal fallback is on (`fallbacks: "default"`), so a safety
    classifier false positive gets re-served by a fallback model in the same call.
  - Prompt caching: tool list + system prompt are cached, plus an auto-placed
    breakpoint on the growing conversation.
- `internal/tools`: five tools with Sourcegraph's MCP names: `keyword_search`,
  `go_to_definition`, `find_references`, `read_file`, `list_files`.
  - Each has a timeout and a 12,000-character output cap.
  - Bad arguments come back as `ErrBadInput` with a message the model can act on.
  - Each result lists the line spans it showed the model.
- `internal/agent`: the loop, about 300 lines.
  - Budgets: steps (25), dollars ($0.50), wall-clock (4 min). At 80% of any of
    them the model gets a warning; at 100% it's told to answer now with no more
    tools, and if it still asks for tools the run ends.
  - Thrash guard: an exact repeat of an earlier call (JSON keys sorted first) is
    refused with a pointer to the earlier result.
  - Parallel tool calls run concurrently; all results go back in one message.
  - Evidence ledger: every line range shown to the model.
  - Citation check: every `repo/path:line` in the answer is either verified
    (exists and was shown), `not_seen` (exists, never shown), or `invalid`
    (unknown repo, missing file, past end of file). If any fail, the model gets
    one repair round (with tools, within budget), then whatever is still bad is
    marked and the outcome is `answered_bad`.
- `internal/runlog` + two tables: every run and every step (tool inputs,
  outputs, tokens, durations) is stored, so any answer can be replayed later.
- `sleuth ask "question"`: streams the steps, prints the answer with a ✓ or ✗
  on each citation, then outcome, steps, files read, time and cost.

## Tests

- 9 loop tests with a scripted fake model, run with `-race`:
  - a verified answer
  - unseen / missing / unknown-repo citations triggering a repair
  - a repair that fails
  - the repeat-call guard (same arguments, different key order)
  - tool timeout and unknown tool
  - the step budget warning, then forcing an answer
  - the cost budget
  - a refusal
  - citation parsing (prose like "3:4" and version numbers don't count)
- One integration test runs all five tools against the real corpus, including the
  caddy → cobra cross-repo jump, vendor exclusion, a bad regex and a path escape.

## Not done yet

- **No real model run yet.** There's no `ANTHROPIC_API_KEY` on this machine.
  Everything up to the API call is tested; the first real runs and their cost
  are the first thing to do once the key is set.
- No summarisation of old tool output yet (context compaction). With a 25-step
  budget and capped tool output, runs stay well inside the context window; revisit
  if real traces show long runs getting expensive.
- `go_to_definition` by name can return several symbols with the same name
  (e.g. many `NewServer`s). The model has to pick; that's a likely eval failure.

## Your part this week

1. **Set your API key** in your own shell (I don't handle keys):
   `export ANTHROPIC_API_KEY=...`, then run three questions you wrote in weeks 1-2,
   for example:
   `./sleuth ask "Where does caddy hand control to cobra, and what does Execute do with os.Args?"`
   Note the cost, the steps and whether each citation is right.
2. **Read `internal/agent/agent.go` line by line.** Then rewrite `finish()` (the
   citation repair) yourself without looking, and make the tests pass again. This
   is the part an interviewer will poke at hardest.
3. **Answer in this file:**
   - Why is a citation to lines the agent never viewed rejected even when the
     lines exist and the claim is true?
   - Why does the thrash guard sort JSON keys?
   - What happens if two tool calls in one turn fail and one succeeds?
4. **Break it on purpose.** Stop the Zoekt server mid-run (`pkill zoekt-webserver`)
   and watch what the agent does with "Tool failed: … backend error". Write down
   whether it recovers sensibly. That's rehearsal for the "harden the agent" round.
5. **Look at a stored trace**:
   `docker exec -it sleuth-pg psql -U sleuth -c "select seq, kind, tool, left(output, 80) from run_steps where run_id = 1 order by seq"`
