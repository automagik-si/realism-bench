# RFC: Session Usage Accounting

- **Status:** Implemented
- **Scope:** Token and cost collection for the Codex, Claude Code and Antigravity (`agy`) harnesses in `internal/runner`. The stored JSON schema and all scoring formulas are unchanged.

## Problem

One benchmark run normally opens several sessions: the agent's own and one per subagent. The old parsers recorded only part of them:

- **Codex:** only the last matching rollout, usually a subagent's. Nine of ten published Suite 2.0 runs had 4 or 5 rollouts.
- **Claude Code:** only top-level session logs, not `<session>/subagents/`. Records written after the agent changed directory were also dropped.
- **agy:** only the largest transcript, matched by searching for the workspace path anywhere in the text.

All three also stopped reading a log, without an error, at the first line over 4 MiB. Seven of the ten published Codex runs have such a line in the parent rollout; reading stopped with between 20% and 88% of its tokens counted.

## Do sessions overlap?

Findings come from the session logs of one machine: 1,326 Codex rollouts, about 3,900 Claude Code logs and 1,831 agy transcripts.

**Codex: totals do not overlap between parent and subagent, with one exception.**

- In all but two of the 1,295 rollouts that report tokens, the sum of the per-request `last_token_usage` values equals the final `total_token_usage`. A parent's total therefore covers its own requests only.
- A forked subagent rollout starts with a copy of its parent's `session_meta` and history, but no token events are copied. Its first total equals its first request.
- The two exceptions are approval-review sessions that continued an earlier one. Before their first turn they restate the predecessor's final total, exactly. Adding final totals would count that amount twice.
- A resumed session appends to the same rollout and keeps counting from its old total.
- Every subagent rollout names its parent in `parent_thread_id`. The only rollout with `forked_from_id` and no parent is a separate session a user forked, so a fork alone does not make a child.

**Claude Code: message ids overlap.**

- One API response is written as several records with the same message id, and early ones can carry partial usage.
- A forked subagent's log begins with a copy of the parent message that spawned it, with partial usage. A forked session copies earlier messages under their original ids. Adding files together would count these again.
- Each record names the model that served it. Subagents can run on a different model from the parent.

**agy: no overlap.**

- Each model step carries the tokens of one request, and a subagent transcript starts at step 0 without copied history.
- The parent transcript records each subagent's `conversationId` in the tool result that creates it. This held for all 449 parent/child pairs in agy's own database.
- Path matching is unsafe. One long supervising conversation of 241 million tokens mentions every agy run's workspace, and only its modification time kept it out.

## Counting rules

A session belongs to a run through its recorded working directory or an explicit parent id. Time only excludes requests made before the run started or after it ended.

| Harness | Root session | Subagents | Counted once by |
|---|---|---|---|
| Codex | `session_meta.cwd` equals the run workspace, no known parent, started before the run ended | Parent id from `parent_thread_id`, `source.subagent.thread_spawn` or a differing `session_id`, at any depth and in any directory | Increases of `total_token_usage` within each rollout, above any inherited total |
| Claude Code | First recorded `cwd` equals the run workspace, started before the run ended | Every `.jsonl` under `<session>/subagents/` | Message id across all files; the fullest record wins |
| agy | First user-started conversation that begins during the run and whose own tool calls use the workspace path before the run ends | `conversationId` in subagent creation results, followed recursively | Conversation id; each step's tokens are added |

An inherited Codex total is either one written before the rollout's first turn, or the part of the first total that exceeds that request's own usage.

Cost uses the price table in `internal/runner/prices.go`, per request, at the model that served the request:

- Models match by exact name, after removing a provider path and a reasoning-effort suffix. A model that is not in the table has no price; it never takes the price of a similar name. Neither does a route to a local runtime, such as `ollama/`.
- Prices are standard list prices, each with its source page and the date it was checked. Fast, batch and regional rates are not applied.
- OpenAI models above 272,000 prompt tokens and Claude Haiku 5.5 above 100,000 charge the whole request at a higher rate. Cached tokens count towards the size.
- Claude Code logs separate 5-minute and 1-hour cache writes, and each has its own price. In the logs checked, the main session writes 1-hour entries and most subagents 5-minute ones.
- Codex logs have a `cache_write_input_tokens` field, which is priced. It is 0 in all of the 1,494 rollouts checked, so any cache writes, which OpenAI bills at 1.25x input, are counted as ordinary input.
- agy logs do not report cache writes. Google charges them as ordinary input until 2027-01-12.
- Local runs never use the table, and a dollar total from the harness is ignored for them: harnesses compute it from cloud prices. Electricity or an explicit manual cost applies.
- A harness that reports only run totals is priced at the lower tier. If the total could have reached the higher one, the cost is a minimum and is stored with `cost_coverage: "partial"`. Cache writes in such totals are counted as ordinary input.

A total reported by Claude Code itself covers that session only; other sessions are still priced from the table.

JSONL records of up to 64 MiB are read; the largest one found in real logs is 8 MB. A larger record is skipped and reading continues. If a record is skipped, a log cannot be read to the end, a session file is missing, or a model has no list price, the runner prints a `WARN: usage telemetry:` line on stderr.

## Orchestration telemetry

Orchestration counters read the same files, so they now use the same root session lookup and reader. Two gaps have other causes and remain:

- Codex shell calls are logged as `custom_tool_call`, which `tool_calls_total` does not count.
- `max_parallel_subagents` is 1 for Codex even when subagents overlap, because each spawn returns before the next one starts.

## Known limits

- agy transcripts do not record a workspace. A second `agy` process started by the agent from a shell is not counted; a warning is printed when more than one conversation matches.
- For Codex and Claude Code, any session started by hand in the private run workspace during the run is counted.
- Requests that a harness does not log cannot be counted. Claude Code compaction calls, for example, are kept in a separate file and are not included.
- Tokens of a model without a list price are in the token totals but not in the cost. The cost of the other tokens is then stored with `cost_coverage: "partial"`, which v2.2 does not score, and a warning is printed.
- A local server that is set only through `ANTHROPIC_BASE_URL`, `OPENAI_BASE_URL` or a harness configuration file is not recognised as local for Claude Code and Codex. Such runs need `--local`.
- A subagent still running when the run ends is counted up to a short grace period (30 seconds, or 15 for Claude Code).
- The next three cases need a reused workspace or an unusual log. Each run gets a fresh workspace, and none of them affects an existing local run:
  - Two Codex runs in one workspace within 10 seconds can share the first run's last tokens and mix orchestration counters. A Codex session started more than a day before the run and resumed during it is not found.
  - A continued Codex review session that stops before its first turn counts its predecessor's last request again.
  - Two agy conversations that start in the same second and use the same workspace cannot be told apart reliably.
- Stored runs are not changed by this RFC. Correcting published values is a separate decision.
