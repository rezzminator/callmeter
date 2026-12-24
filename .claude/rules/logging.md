---
paths:
  - "**/cmd/callmeter/**/*.go"
  - "**/internal/**/*.go"
---

# Every callmeter log line goes through `internal/pluginlog`

Binds every agent writing callmeter's Go code, `internal/pluginlog/` and test files excepted.

- Log with the logger `ctx` carries, `log := pluginlog.From(ctx)`; an entry point puts it there, `ctx = pluginlog.With(ctx, pluginlog.Open("", getenv, stderr).Bind(session))`, and a `ctx` without one logs nothing.
- Write a row as `log.Record(pluginlog.Row{Level: "info", Event: "prune-end", Msg: "old rows archived", Where: "internal/callmeter/store.go#Prune", Detail: pluginlog.Fields{pluginlog.FieldRows: n}})`: `Event` fixed lower-case words joined by hyphens, `Where` the call's file and function, every value in `Detail`.
- Log an error once, where it is handled: `log.Failed(row, err, nil)`, the third argument the stack of a recovered panic.
- Log each change to stored rows, decision, retry, HTTP call and child process; a run's own start and end come from `internal/outcome`.
- Level: `debug` a step of a hook or `meter` run, `info` a command's step, changed rows, or what a later run finishes (a spent SessionEnd budget), `warning` the run went on with less, `error` an event or a whole command was lost.
- Log the byte count of a prompt, message, command or file content (`FieldBytes`), never its text.
- Declare a new field twice in `internal/pluginlog/redact.go`, as a constant and in `declared`; the door replaces an undeclared one's value.
- Give a new `warning` or `error` event its status and fix in `events`, `internal/doctor/doctor.go`.
- Print a command's answer to stdout, its words to a person with `Say`, a failure with `sayFailed`, which also logs it (`internal/callmeter/command/say.go`).
- Move a call counted in `scripts/facade-log.baseline` to the door when an edit changes its line, then run `scripts/facade-log.sh --measure`.
- Read the log with `callmeter trace {id}` for one chat, agent or call, else `sort {dir}/*.jsonl*`, `{dir}` on the `log-dir` line of `callmeter doctor`.
- Guard: `scripts/facade-log.sh`, part of `make check`, fails `fmt.Print*`, `print`, `fmt.Fprint*` to stderr, `log`, `log/slog`, `pluginlog.New` and `pluginlog.For`; review alone holds the rest.
