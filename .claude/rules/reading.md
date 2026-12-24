---
paths:
  - "**/internal/callmeter/command/**/*.go"
  - "**/internal/callmeter/report/**/*.go"
  - "**/internal/doctor/**/*.go"
  - "**/plugins/callmeter/skills/**/*.md"
---

# Every answer read from the store says what it misses

Binds every agent changing a report topic, a doctor check or a recipe of a callmeter skill.

- Register a topic in `topics` (`internal/callmeter/command/command.go`): `reportAction` opens it with the line of `report.Look`, window, hook runs, losses with their cause, chats without cost, last comparison with transcripts; the topic never prints its own.
- ✗ `no rows` with exit 0 on a missing store or a window with no hook run → ✓ `could not look: {why}`, exit 1 (`report.NotLooked`).
- A doctor check that could not look is `WARN` or `FAIL`, never `ok`.
- A recipe that sums over a window reads that window's loss first, `SELECT * FROM recording_loss WHERE day >= '{YYYY-MM-DD}'`, and its answer states it.
- ✗ `avg(cost_usd_micros)` alone, which skips every NULL unseen → ✓ the same with `sum(cost_usd_micros IS NULL)` beside it.
- A topic prints ids, sizes, counts, program names and paths, never a prompt, a message or a command's text.
- A recipe for the history of one chat, agent, call or request is `callmeter trace {id}`, never a new query.
- Guard: `go test ./internal/callmeter/command/ -run TestEveryTopicOpensWithWhatItLookedAt` fails a topic that opens otherwise or exits 0 on a missing or empty store; review alone holds the doctor checks and the recipes.
