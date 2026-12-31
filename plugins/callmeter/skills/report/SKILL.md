---
name: report
description: "Show callmeter reports: tool calls, files, commands, context, tokens, sessions, prompts, effort, agents, outcomes, coverage, lifecycle events, compactions, cost, Stop-hook overhead, turn durations, resumes, waiting on the user, lost recordings and prompt-cache hits and misses, recorded from Claude Code hooks and transcripts."
argument-hint: "{topic} [--since D] [--project P] [--agent-type T] [--session S] [--limit N] [--view V] [--op O] [--json]"
allowed-tools: Bash
---

# callmeter report

Show one callmeter report over the local store the hooks fill.

The topics are `files`, `writes`, `commands`, `context`, `sequences`, `faults`, `sessions`, `prompts`, `effort`, `tokens`, `agents`, `outcomes`, `coverage`, `events`, `compactions`, `cost`, `hooks`, `turns`, `resumes`, `waiting`, `cache`, `meter`, `recording` and `weekly-limit` (which has its own command, `/callmeter:weekly-limit`). The flags are `--since D` (a duration such as `7d` or `24h`, or a date such as `2026-09-01`), `--project P`, `--agent-type T`, `--session S`, `--limit N`, `--view V` (`cost` only: `chat`, `agent` or `call`), `--op O` (`recording` only) and `--json`.

## Steps

1. The user's arguments are: `$ARGUMENTS`
2. With no argument, list the 24 topics above with their flags and run nothing.
3. Arguments that open with no topic are a question: load `/callmeter:callmeter`, which reads the store directly, and answer it there; run nothing here.
4. Otherwise run this with the Bash tool, the arguments passed through as given:

   ```
   "${CLAUDE_PLUGIN_ROOT}/libexec/callmeter" report $ARGUMENTS
   ```

5. Show its stdout unchanged.
6. On exit code 1 or 2, show its stderr verbatim and stop.

The report runs through the command above only. A `note:` line naming `callmeter redact` is for the user: rows an older version stored, or a bug to report. Never run that command yourself: it removes text for good.
