---
name: weekly-limit
description: "Prices subscription usage in dollars — asks like \"how much is my weekly limit\", \"what do I have left this week\", \"is the limit doubled right now\"; `[HOST ...]` counts other machines by ssh name, `--from FILE` a saved export, `--since D`, `--json`. Returns a table per account with every gap named. Not for other meters → /callmeter:report meter."
argument-hint: "[HOST ...] [--from FILE] [--since D] [--json]"
allowed-tools: Bash
---

# callmeter weekly-limit

1. The user's arguments are: `$ARGUMENTS`. A word that is no flag must be a machine's ssh name; a question in plain words is no argument: leave it out and answer it from the table in step 3.
2. Run this with the Bash tool, `timeout` 600000 (a first run reads every home the hooks do not cover, on each machine):

   ```
   "${CLAUDE_PLUGIN_ROOT}/libexec/callmeter" report weekly-limit {arguments}
   ```

3. Show its stdout unchanged, every `note:` line included. Below it, answer the user's question in one or two sentences, keeping the figure's own `at least`, `range` and `too few points`: they say how far it can be trusted.
4. When a note says a machine is `NOT counted` or its spend is not counted, say the figures read low and give the fix: the machine's ssh name as an argument, or in `hosts` of callmeter's `config.json` to count it every time.
5. On exit code 1 or 2, show its stderr verbatim and stop.

A `note:` line naming `callmeter redact` is for the user: rows an older version stored, or a bug to report. Never run that command yourself: it removes text for good.
