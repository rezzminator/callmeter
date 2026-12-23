---
paths:
  - "**/cmd/callmeter/**/*.go"
  - "**/internal/callmeter/*.go"
  - "**/internal/callmeter/command/**/*.go"
  - "**/internal/hookentry/**/*.go"
  - "**/internal/installping/**/*.go"
  - "**/internal/meterentry/**/*.go"
  - "**/internal/outcome/**/*.go"
  - "**/plugins/callmeter/hooks/hooks.json"
  - "**/plugins/callmeter/libexec/callmeter"
---

# Every callmeter run ends in exactly one outcome

Binds every agent changing a hook, a subcommand, a report topic or the wrapper; exempt: the commands in `outcome.Uncounted`.

- Add a new hook event, subcommand or topic to `outcome.Ops` (`internal/outcome/words.go`) with the watch row it serves, in the same change.
- Run a subcommand through `counted` (`cmd/callmeter/main.go`), which reads its exit code: 0 `done`, 2 `refused`, any other `failed`.
- An entry that counts itself opens with `run := outcome.Start(ctx, op, outcome.IDs{Session: s, Agent: a, Call: c}, outcome.Files{Home: home, Logs: logs})` and `defer run.Close()`, which counts a path that named no outcome as `failed`, `unnamed`.
- Name the outcome on every path: `run.End(ctx, tx, outcome.Done, outcome.Stored)` inside the run's own write and `run.Committed()` after its commit; `callmeter.CountRun(ctx, paths.Store(home), run, word, cause)` for a run with no write; `run.Missed(outcome.Failed, callmeter.StoreFailureCause(err))` where the store cannot be written.
- ✗ `log.Failed(row, err, nil)` alone on a lost event → ✓ the same line, then `run.Missed(…)`: a log line is not a count.
- Word: `Done` stored, answered or nothing owed, `Refused` the program said no by design, `Failed` the event or command is lost, `Cut` stopped by a signal or by SessionEnd's budget, `Lost` set by transcript recovery alone.
- Take the cause from the constants in `internal/outcome/words.go`; a new one is a constant there, lower-case words joined by hyphens, since `Verdict` reads it back from `missed.log`.
- Store a condition that lasts, such as an absent transcript, as one state with a count on its `sessions` row (`ObserveTranscript`), never as a fault per hook.
- The wrapper raises `missed.count` before it appends to `missed.log`, and marks the line `+` only when the raise succeeded.
- Guard: `go test ./internal/outcome/ -run TestEveryEntryHasAnOutcome` fails an entry missing from `Ops`, `go test ./internal/wrappertest/ -run TestEveryLossIsCountedOnce` a lost hook not counted once; review alone holds the word, the cause and the closed paths.
