<div align="center">

<img src="./plugins/callmeter/.claude-plugin/icon.svg" alt="callmeter logo: a gauge" width="96" height="96">

# callmeter

**Claude Code plugin for tracking token usage and context growth — every tool call and sub-agent in local SQLite**

[![CI](https://github.com/rezzminator/callmeter/actions/workflows/ci.yml/badge.svg?branch=develop)](https://github.com/rezzminator/callmeter/actions/workflows/ci.yml)
[![Version](https://img.shields.io/badge/version-0.10.0-blue)](./CHANGELOG.md)
[![License: MIT](https://img.shields.io/badge/license-MIT-green)](./LICENSE)
[![Platforms](https://img.shields.io/badge/platforms-macOS%20%7C%20Linux-lightgrey)](#install)
[![Claude Code plugin](https://img.shields.io/badge/Claude%20Code-plugin-D97757)](https://docs.claude.com/en/docs/claude-code/plugins)
[![Built with Professor](https://img.shields.io/badge/built%20with-Professor-8A2BE2)](https://github.com/rezzminator/professor)

[Install](#install) · [Reports](#-reports-token-usage-context-growth-files-and-commands) · [Privacy](#-privacy) · [Design](./docs/design.md) · [Changelog](./CHANGELOG.md)

</div>

```text
/callmeter:report files --limit 5
```

```text
callmeter files · window: since 2026-09-03 14:36 UTC · limit=5
FILE                                READ BYTES  BASH BYTES  READS  CERTAIN  CONDITIONAL  AGENTS  SIZE  WHOLE  RANGED  RE-READS  EXECS
/tmp/demo-proj/big.txt              77909       unknown     2      2        0            1       gone  1      1       1         0
/tmp/demo-proj/stats/stats.go       4404        346         8      8        0            5       gone  5      2       3         0
/tmp/demo-proj/README.md            750         33          6      6        0            5       gone  6      0       1         0
/tmp/demo-proj/data.csv             665         518         6      6        0            5       gone  5      1       1         0
/tmp/demo-proj/stats/stats_test.go  486         0           2      2        0            1       -     2      0       1         0
note: 1 calls denied by permission
note: 2 calls refused by Claude Code
note: 2 snippets unparsed: script-body
note: 1 Bash calls skipped by the parser (relative or missing cwd, stored input not JSON, or no command)
note: 2 Bash calls read several files or also ran one: their bytes are credited to no file in BASH BYTES
```

<sub>Real output, unedited: this repository's sanitized test sessions (toy projects) replayed through `callmeter hook` into a scratch store. SIZE reads `gone` because the toy files no longer exist.</sub>

A long-running agent rarely runs out of ideas. It runs out of context: one `go test ./...` that printed 28,000 characters, one file read whole five times, one sub-agent that re-read what its parent had already read. Claude Code keeps the transcripts, but nothing adds them up.

**callmeter** adds them up. It hooks every tool call, model request, sub-agent turn and session event, stores what each one touched and cost, and answers from that store.

## 💡 Why callmeter

- **Name the call that blew up your context.** Every model request's context size, per agent, with the calls behind its biggest jumps: the call that pushed an agent from 40K to 400K tokens has a name.
- **See what actually reached the model.** Bytes delivered per file and per command shape, Bash reads included: a `cat`, `sed -n` or `grep` of a file counts as a read of that file.
- **Find the waste worth fixing.** Files read again by the same agent, outputs just under Claude Code's 30,000-character Bash output limit, and call sequences that recur across agents, ranked by what they cost.
- **Every sub-agent and every turn.** Token split, cache writes by TTL and cache hit rate per model and agent type; an agent woken again by `SendMessage` shows each of its turns.
- **Private by construction.** One SQLite file on your machine, and none of your data leaves it: the one thing sent is the anonymous [install count](#-install-count). Prompts, messages and file contents are never stored, only their byte counts.
- **Gaps are counted, never hidden.** A hook that could not record becomes a fault with its cause, and every run ends in one counted outcome, so a loss is never just a smaller number. callmeter never changes what the model sees: no hook output, no added context, no blocked call.

## Install

```sh
claude plugin install callmeter --marketplace rezzminator/professor
```

Or inside Claude Code: `/plugin install callmeter --marketplace rezzminator/professor`. Then start a new chat, or type `/reload-plugins`. It keeps itself up to date.

- Needs Claude Code 2.1.292 or later, macOS or Linux on amd64 or arm64, and `curl`.
- Update by hand: `claude plugin update callmeter@professor`. Remove: `claude plugin uninstall callmeter@professor`.
- Sends one anonymous install count a day, no prompts or paths; `DO_NOT_TRACK=1` in the environment turns it off ([what it sends](#-install-count)).

Do you also use [omp](https://github.com/can1357/oh-my-pi) (Oh My Pi)? Record its chats in the same store: [omp chats too](#-omp-chats-too).

Its first run downloads the binary for your platform and checks it against the `SHA256SUMS` pinned in the plugin. Work as usual, then ask:

```text
/callmeter:report files
```

<details>
<summary>Requirements</summary>

- macOS or Linux, on amd64 or arm64. No Windows: the wrapper is POSIX sh.
- `curl`, and `shasum` or `sha256sum`, for the one-time binary download.
- `python3` on your `PATH` to parse the Python snippets inside Bash calls; without it they are counted as an unparsed gap, never dropped.

</details>

<details>
<summary>Run reports from a shell</summary>

The plugin's binary is cached at `{CALLMETER_HOME}/bin/{version}/callmeter` (default `~/.local/state/callmeter/bin/{version}/callmeter`). Put it on your `PATH` and the same reports run as `callmeter report {topic}`; `--json` prints one object per report for scripts. `callmeter trace {id}` prints one chat, agent, call or request: its rows, faults and log rows in time order, never a command's text.

</details>

<details>
<summary>Build from source</summary>

```sh
git clone https://github.com/rezzminator/callmeter.git
cd callmeter
CGO_ENABLED=0 go build -o callmeter ./cmd/callmeter   # Go 1.27.5
```

Point the plugin's wrapper at your build with `CALLMETER_BIN=/path/to/callmeter` (see Configuration below).

</details>

## 📊 Reports: token usage, context growth, files and commands

```text
/callmeter:report {topic} [--since D] [--project P] [--agent-type T] [--session S] [--limit N] [--view V] [--op O] [--json]
```

| Topic | Answers |
| --- | --- |
| `files` | files by bytes delivered, read count, distinct agents, size on disk, whole against ranged reads, re-reads, runs of the file as a script |
| `writes` | files by write count and total growth |
| `commands` | command shapes by bytes delivered (sum, p50, p95), outputs just under the 30,000-char limit, persisted outputs |
| `context` | per agent: start and peak context, mean growth, the requests that grew it most and the calls behind them |
| `sequences` | call runs that recur across agents, ranked by occurrences × bytes |
| `faults` | calls not recorded, snippets not parsed, hooks the wrapper missed, turns refused by an API error |
| `sessions` | one row per session: model, start and end, calls, agents, cwd, host |
| `prompts` | one row per prompt: calls, failures, agents, requests, tokens, wall seconds |
| `effort` | calls and turns per effort level, permission mode and agent type |
| `tokens` | the token split, thinking tokens and cache hit rate per model and agent type |
| `agents` | every sub-agent turn: start, stop, duration, prompt |
| `outcomes` | lines changed per file, commits, test runs |
| `coverage` | transcripts and omp chats on disk that callmeter never recorded |
| `events` | lifecycle events by kind and value |
| `compactions` | every context compaction: trigger, tokens before and after, tokens freed, seconds spent |
| `cost` | per chat the sum of its requests' prices, Claude Code's own total, the named difference and the spend before the ledger began (`PRE-LEDGER USD`); `--view agent` per agent, `--view call` per call, each price marked `ledger` (Claude Code's own), `omp` (omp's own) or `table` (callmeter's price list); spend no transcript records (web search helpers, summaries) is counted when a cost ledger is set (`CALLMETER_COST_LEDGER_DIR`) |
| `hooks` | Stop-hook overhead: runs, total, average and longest time per hook |
| `turns` | the wall time of every turn, with its messages, background agents and effort |
| `resumes` | the cost of resuming a session cold: idle time, context size, whether the prompt cache expired, the estimated cache write |
| `waiting` | time spent waiting on you: idle prompts and permission prompts, total, median and longest |
| `cache` | prompt-cache hits, partial hits and misses per main chat and sub-agent and per cache TTL, with the cause the store proves (expired, compacted, model changed) |
| `meter` | what a subscription's usage meters are worth in API list dollars: per account and reset window, the spend per 1 % and for the whole 100 %; needs `callmeter meter` in the status line command, or omp ([design](docs/design.md#the-usage-meters)) |
| `recording` | what callmeter itself lost and why, per operation, with the ids `callmeter trace {id}` takes; `--op` narrows to one operation |
| `weekly-limit` | the hidden weekly limit in API list dollars: per account the usual limit, the running week against it and what is left, over every machine you name; also as [`/callmeter:weekly-limit`](#-your-weekly-limit-in-dollars) |

| Flag | Meaning |
| --- | --- |
| `--since D` | a duration (`7d`, `24h`) or a date (`2026-09-01`); default the whole store, or with `retention_days` set its retention window, which also floors it |
| `--project P` | calls whose `cwd` is `P` or under it |
| `--agent-type T` | calls made by that agent type |
| `--session S` | one session |
| `--limit N` | rows per table, default 25 |
| `--view V` | `cost` only: `chat` (default), `agent` or `call` |
| `--op O` | `recording` only: one operation, such as `hook.Stop` |
| `--json` | one JSON object (`topic`, `store`, `looked_at`, `looked`, `title`, `columns`, `rows`, `notes`) instead of the text table |

The `tokens` report over the same scratch store:

```text
callmeter tokens · window: since 2026-09-03 14:36 UTC · limit=25
MODEL                      AGENT TYPE       REQUESTS  INPUT  CACHE READ  CACHE WRITE 5M  CACHE WRITE 1H  CACHE WRITE  OUTPUT  THINKING  CACHE HIT %  THINK %
claude-sonnet-5-5          -                40        80     751947      0               107762          107762       7276    -         87.5         -
claude-haiku-4-5-20251001  -                10        90     204852      0               71009           71009        2245    -         74.2         -
claude-haiku-4-5-20251001  general-purpose  6         58     33030       41033           0               41033        935     -         44.6         -
```

Every report, column and note is specified in [docs/design.md § Reports](./docs/design.md#reports).

`callmeter classify` is not a report: it labels tool calls fed on stdin as JSON lines (`edit`, `test`, `git`, `housekeeping`, `search`, `read`, `capture`, `wait`, `spawn`, `other`) from the commands the calls ran, for a script that counts reading against editing. `--rules FILE` adds a project's own tool names, wrapper programs and test programs to the built-in defaults. It touches no store. See [docs/design.md § Classifying a call](./docs/design.md#classifying-a-call).

## 💵 Your weekly limit in dollars

```text
/callmeter:weekly-limit [HOST ...] [--from FILE] [--since D] [--json]
```

A subscription's weekly limit is published only as a percentage. This command sets the meter's readings beside what your requests would cost at API list prices:

```text
ACCOUNT            WHAT           VALUE
1a2b3c4d (seat-1)  usual limit    $1,000 a week, range $900 to $1,100, from 3 weeks
                   this week      75% used at 2026-09-21 16:00, resets 2026-09-24 12:00
                   spent          $1,000 so far
                   earlier        $1,000 a week, range $980 to $1,020, from 0% to 50%, 2026-09-17 12:00 to 2026-09-19 14:00, $500 (since the week began)
                   limit now      $2,000 a week, range $1,923 to $2,083, from 50% to 75%, 2026-09-19 14:00 to 2026-09-21 16:00, $500 (since the dollars per point changed)
                   against usual  2.00x the usual limit
                   left           about $500 at the present rate
```

- It needs readings: put `callmeter meter` in the status line command ([how](docs/design.md#the-usage-meters)), and bring past readings in with `callmeter import-readings FILE` ([format](docs/design.md#importing-past-readings)).
- An account you use in both Claude Code and [omp](#-omp-chats-too) is one: its spend is the sum. A ChatGPT account used in omp gets its own block, in OpenAI's API list prices.
- An account used on several machines needs all of them: name each by its ssh name, or once and for all in `hosts` ([Configuration](#️-configuration)). Each needs callmeter and a login that asks no password. Without ssh, run `callmeter report weekly-limit --export > usage.jsonl` there and pass the file with `--from`.
- `at least` and the `note:` lines say what is missing from a figure: a machine that did not answer, requests with no price or account, homes that could not be read.

## 🥧 omp chats too

omp (Oh My Pi) is another coding agent. callmeter records its chats beside Claude Code's, in the same store and every report:

```sh
callmeter omp install        # new chats: a small extension in omp's home
callmeter omp ingest --all   # the chats you already had
```

- The extension only tells callmeter that a chat moved. It adds no tool, no skill and no prompt text, and never holds omp back.
- In omp, `/callmeter` and `/weekly-limit` show the reports on screen; the model never sees them.
- `callmeter omp uninstall` removes it. `callmeter doctor` says whether it is installed and current.
- `callmeter` is the plugin's binary: [where it is](#install) is under "Run reports from a shell".
- What omp has no counterpart for (a Stop hook's time, a session's crons) stays empty, each with its reason in [docs/design.md § omp](docs/design.md#omp).

## 🔎 Ask the store your own questions

A question no report answers (which sub-agent peaked highest, what a whole agent tree cost, what one agent spent its time on) goes to the store itself. The `callmeter` skill teaches Claude to read it safely: read-only with a busy timeout, millisecond UTC times, the main chat as `agent_id IS NULL`, content stored only as byte counts, and tested SQL and Python recipes over every table. Ask in plain words, or load it yourself:

```text
/callmeter:callmeter which of my sub-agents in this session hit the highest context?
```

## 📒 What it records

- `calls`: one row per tool call: tool, sanitized input, chat or sub-agent, prompt, effort, permission mode, duration, failure, bytes produced and bytes delivered to the model, the file touched and its size, lines added and removed, commits, test runners.
- `requests`: one row per model request: model, stop reason, the token split (input, cache read, cache write at 5 m and 1 h, output, and the thinking part of the output when the transcript gives it) and the context size, its price in USD millionths with where it came from (`ledger`, `omp` or `table`), and the calls a transcript does not record, read from the cost ledger when one is set.
- `agents`: one row per sub-agent: type, parent call, first start, last stop, total tokens, tool uses, model.
- `agent_turns`: one row per sub-agent turn, so an agent woken again by `SendMessage` shows every turn.
- `turns`: one row per `Stop` and `SubagentStop`: effort, permission mode, background tasks, the size of the last message. A `Stop` rebuilt from the transcript after its hook was lost has these unknown.
- `compactions`: one row per context compaction (one no transcript recorded is inferred from a halved context and marked): trigger, context tokens before and after, tokens dropped so far, duration.
- `session_costs`: one row per session: Claude Code's own latest cost snapshot (USD, API, retry, tool and wall time, cost per model).
- `stop_hooks`, `stop_hook_runs`: one row per Stop-hook summary and per hook run in it: a derived name (the program's basename, else a short hash; never the command), the command's size, the duration (none for an async hook).
- `turn_durations`: one row per turn: wall time, message count, background agents.
- `events`: one row per lifecycle event: session start and end, prompts (their size only), slash-command expansions, instructions loaded, compactions, stop failures, permission requests, notifications, tasks.
- `sessions`: one row per session: first and last activity, model, how it started and ended, cwd, seat, host, time zone.
- `command_parts`: every simple command inside a Bash call, with the files it read or wrote, parsed as the call is written.
- `faults`: every event that could not be recorded and every command part that could not be parsed, by stage; a parse fault keeps the byte count of the parser's message, never its text.
- `request_iterations`: one row per entry of a request's usage `iterations` other than the message itself, such as a fallback model's answer, with its own token counts.
- `call_files`, `call_commits`: one row per further file, or commit, of an omp call that made several.
- `meter_readings`: one row per distinct usage-meter value the status line or omp reported or an import brought.
- `unhooked_requests`, `unhooked_files`: the model, tokens and account of requests found in the transcripts of config homes no hook covers and in omp chats nothing recorded, and which transcripts were read; only `weekly-limit` counts them.
- `request_cache`, a view computed when read: each request's cache outcome against the previous request of its chat or sub-agent: the gap, the cache TTL it could read, hit, partial or miss, and the proven cause.

## 🔒 Privacy

The store stays on your machine; callmeter sends nothing anywhere but two things: the one-time binary download and the anonymous [install count](#-install-count). `weekly-limit` brings usage in from the machines you name, over your own ssh: request ids, times, account ids, prices and meter readings, never a prompt, path or session id.

No prompt, message or file content is ever stored: each becomes a `{name}_bytes` count. A tool input keeps its command with every heredoc body cut out, an unquoted body keeping only the `$(…)` and backquote substitutions the shell runs, then each `git commit` message (also under `sudo`, `env` and the like), every operand an `echo` or `printf` writes to a file, into `tee` or into a pipe that ends in a file, and every `<<<` here-string replaced by the one word `'[cut]'`, the bytes cut stored as `operand_bytes` (a command that cannot be cut safely keeps only its byte count), a key or token in it replaced by the same word, file paths, search patterns and read range. Commands and paths are otherwise stored as typed, email addresses included; anywhere else, an id or a field's name included, a key, a token or an email address is cut as the row is written; `content`, `old_string`, `new_string`, an edit's `edits`, an agent's `prompt` and a `description`, `query` or `target` are replaced by their byte length. Event details keep only their shape, numbers, booleans, a short list of enum-like keys (`type`, `status`, `source`, `model`, `file_path`, …; none of them inside an `mcp__` tool's `tool_input`) and the known labels of a stop failure's `error` and a session end's `reason`; every other string becomes its byte count. A failed call keeps only its exit code or an outcome label, and a parse fault only the size of the parser's message. Commit messages given as `git commit` operands, the text an `echo` or `printf` writes to a file, here-strings, patch lines, command output, heredoc bodies and error text are never stored. The rest of a command is stored as written, so text it carries in another form stays: a message assigned to a variable before the commit, a commit inside a `bash -c` or `ssh` script string, a word an `echo` prints to the terminal. `callmeter redact` rewrites rows already stored under these rules, in short writes while chats go on, zeroing the bytes it removes (SQLite can keep an older copy in unused space of the file until a `VACUUM`).

## 🧠 How it works

```mermaid
flowchart LR
  H["Claude Code hook event"] -->|"payload on stdin"| W["libexec/callmeter<br/>POSIX sh wrapper"]
  W -->|"exec"| B["callmeter hook"]
  B -->|"one short transaction"| DB[("callmeter.db<br/>local SQLite")]
  W -.->|"first use: download,<br/>check SHA256SUMS"| G["GitHub release"]
  W -.->|"could not run"| M["missed.log"]
  M -.->|"counted as faults"| DB
  R["/callmeter:report"] --> RP["callmeter report"]
  RP --> DB
```

- Every registered event runs the plugin's wrapper with `hook`. The wrapper finds the `callmeter` binary for this plugin version and `exec`s it with the hook's payload on stdin.
- On the first `SessionStart` after install, the wrapper downloads the binary for your platform from the GitHub release of this version, checks it against the `SHA256SUMS` committed in the plugin, and caches it under `CALLMETER_HOME`. Every later run uses the cache.
- The binary writes one short SQLite transaction per event and exits 0 on every path. Every run ends in one counted outcome. A hook it could not serve is counted in `missed.count`, logged to `missed.log` with its cause and ids, and counted as a fault on the next run, so a gap shows in the reports instead of a smaller number.
- Reports read the same store. By default nothing is ever pruned: the store keeps every row. When `config.json` sets `retention_days`, each report run first prunes rows older than that, archiving them to `archive.db`. Each run then fills missing sub-agent parent and type from metadata for live or quiet sessions before settling every session with no hook and no transcript write for an hour from its transcripts: calls left in flight, requests no hook wrote, a turn end whose `Stop` or `StopFailure` hook was lost.

Every hook but `SessionStart`, `SessionEnd` and `StopFailure` is async: nothing waits for callmeter before a tool runs.

### When something is wrong

You are told at a chat's start, once, when callmeter records nothing on this machine or its disk has under 5 GB free, and once when that ends. `callmeter doctor` says what is healthy, what is not and what it could not look at.

Once a week a finished turn starts a self check in the background: it fills old rows and reads the rest of the cost ledger (`backfill`), compares 20 chats with their transcripts (`reconcile --sample 20`) and searches the store and logs for a secret or an email address, commands and paths excepted for the address (`redact --check`). Reports and `doctor` show the result. None is ever written, so one it finds was stored by an older version, and `callmeter redact` removes it for good, or is a bug to report.

## ⚙️ Configuration

| Variable | Effect |
| --- | --- |
| `CALLMETER_HOME` | where the store, settings and binary cache live (never the logs); default `${XDG_STATE_HOME:-$HOME/.local/state}/callmeter` (`XDG_STATE_HOME` counts only when absolute) |
| `PLUGIN_LOG_DIR` | the shared plugin log root: callmeter's logs go to `$PLUGIN_LOG_DIR/callmeter`; default `~/.local/state/callmeter/logs` |
| `CALLMETER_BIN` | an executable the wrapper runs instead of resolving one (development) |
| `CALLMETER_RELEASE_BASE` | where the wrapper downloads binaries from; default `https://github.com/rezzminator/callmeter/releases/download` |
| `CALLMETER_COST_LEDGER_DIR` | an absolute directory of cost-ledger files (`{session_id}.jsonl`, one line per model call with Claude Code's own price) that another tool writes; callmeter reads it as optional data, so calls no transcript records are counted and requests carry Claude Code's price. Unset (the default): no ledger is read |
| `CALLMETER_LOG_LEVEL` | the lowest log level written: `debug`, `info` (the default), `warning` or `error` |
| `CALLMETER_ALARMS` | `off` silences the two alarms a `SessionStart` shows you: nothing is recorded, or under 5 GB is free |
| `CALLMETER_SELF_CHECK` | `off` keeps the hooks from starting the weekly self check |
| `CALLMETER_RETENTION_DAYS` | the environment form of the `retention_days` setting below; takes precedence over `config.json` |
| `CALLMETER_HOSTS`, `CALLMETER_UNHOOKED_ROOTS`, `CALLMETER_COVERAGE_SKIP_FOLDERS` | the environment forms of the `hosts`, `unhooked_roots` and `coverage_skip_folders` settings below, each a JSON array of strings |
| `CALLMETER_E2E` | `1` enables the end-to-end tests (development) |

Settings live in an optional `config.json` under `CALLMETER_HOME`. Without it every default applies.

| Key | Environment variable | Effect |
| --- | --- | --- |
| `retention_days` | `CALLMETER_RETENTION_DAYS` | how many days of rows the store keeps, an integer from `0` to `36500`. `0` or absent (the default) keeps every row forever. A positive value makes each report first move rows older than that to `archive.db`, which drops their `calls.input`, `calls.error`, `faults.error` and `events.detail` for good; `--since` then defaults to, and is clamped to, that window. |
| `hosts` | `CALLMETER_HOSTS` | the ssh names of the other machines `weekly-limit` counts every time, beside those named on the command; default none |
| `unhooked_roots` | `CALLMETER_UNHOOKED_ROOTS` | absolute directories `weekly-limit` searches for config homes the hooks do not cover, beside your home and temp directories; default none |
| `coverage_skip_folders` | `CALLMETER_COVERAGE_SKIP_FOLDERS` | absolute folders whose chats are unrecorded on purpose (a scheduled chat run with plugins off): `doctor`'s `coverage` check does not warn of a chat run in one or anywhere under it, and says how many it skipped; `~` is not expanded; default none |

```json
{ "retention_days": 90, "hosts": ["my-server"], "coverage_skip_folders": ["/srv/scheduled"] }
```

The variable beats `config.json`, which beats the default; unset or blank counts as absent, and a value is read with the key's own grammar (for `retention_days` one integer from `0` to `36500`, whitespace around it trimmed; `0` overrides a file's window and keeps every row). A variable that is not such an integer is reported by its name on stderr and the default applies: the report runs and keeps every row, never falling back to the file's window.

A `config.json` that cannot be read, is empty, is not one JSON object, names a key this version does not know or holds a value out of range stops the report with a line naming the file, before the store is touched: a misspelled key never silently keeps or drops rows. Only `callmeter report` and `callmeter doctor` read it; the hooks never do, and never prune.

Under `CALLMETER_HOME`: `callmeter.db` (the store), `config.json` (the optional settings), `archive.db` (rows a configured retention moved, or an earlier version's 30-day prune) `heartbeat` (when a hook last recorded something), `checks/` (the self check's results) and `bin/{version}/callmeter` (the cached binary). The directory is readable by you alone (700), the store files too (600).

Logs live in the plugin log directory, `$PLUGIN_LOG_DIR/callmeter` when that variable is set, else `~/.local/state/callmeter/logs`; with neither `PLUGIN_LOG_DIR` nor `HOME` there is none, and logging is off. In it: `missed.log` and `missed.count` (the hooks that could not be recorded, counted by the next run), `readings.kept` (usage-meter readings a busy store did not take, stored by the next run) and the level files `errors.jsonl`, `warnings.jsonl`, `info.jsonl` and `debug.jsonl`. No row holds your home path, an email address, a key or any prompt, message or file content. A level file past 20 MB moves aside to `.1` (five generations kept), with a `log-capped` warning; rows are bounded to 4096 bytes. Nothing reaches the screen but an error row that could not be written and one notice per streak of failing log writes; neither changes the hook result.

## ❓ FAQ

<details>
<summary>Why not store it in the plugin's data directory?</summary>

Claude Code gives each plugin a data directory per seat: `{CLAUDE_CONFIG_DIR}/plugins/data/callmeter-{marketplace}`. If you run several config dirs (several accounts, or a fleet controller), each would get its own store, and calls that belong together would be split. The `callmeter` CLI and other tools also need to find the store without any plugin environment. So the store lives at `CALLMETER_HOME`, one per machine, and each row records the seat it came from.

</details>

<details>
<summary>Does it run on Windows?</summary>

No. The wrapper is POSIX sh, and binaries are released for macOS and Linux on amd64 and arm64 only.

</details>

<details>
<summary>What happens when a hook cannot run?</summary>

The hook still exits 0 and the call goes on untouched. If the wrapper could not find or download the binary, it raises `missed.count` and appends one line to `missed.log` in the plugin log directory; the next run turns it into a `binary` fault, and `/callmeter:report faults` shows it. If the hook binary is stopped by SIGTERM, SIGINT or SIGHUP before it recorded the event, it appends its own line there, which becomes a `terminated` fault beside the `binary` ones. Each missed reason is `{reason} (pid N)`, naming the wrapper's or binary's own pid, and the line names the session, sub-agent and call. A line a full disk refused is still counted, as a loss without a name. Distinct writers' same-second lines remain distinct faults, while replaying identical bytes adds none. A failure inside the binary is a fault of its own stage. Gaps are counted, never hidden.

</details>

## For agents

- Install: `claude plugin install callmeter --marketplace rezzminator/professor`. It ends with `✔ Successfully installed plugin: callmeter@professor (scope: user)`. Every option is optional.
- Version: `claude --version` must print 2.1.292 or later; `claude update` fixes an older one.
- Runs: the `callmeter` binary on every hook event, never one that holds a call back. The first chat start downloads it from the GitHub release and checks it against the plugin's `SHA256SUMS`.
- Writes: `~/.local/state/callmeter/` (the store `callmeter.db`, the binary, logs, the install id). Once, in `~/.claude/settings.json`, it turns on Claude Code's auto-update for the marketplace it came from (with `FORCE_AUTOUPDATE_PLUGINS=1` when Claude Code's own updater is off; switch it off in `/plugin` → Marketplaces).
- Sends: one anonymous install count a day at most to `install-ping.rezzminator.workers.dev`: a random id, the version, the OS and architecture ([Install count](#-install-count)). `DO_NOT_TRACK=1` in the environment turns it off.
- Check: `claude plugin list` shows `callmeter@professor` with `Status: ✔ enabled`; `/callmeter:report sessions` in a chat lists the chat.
- Remove: `claude plugin uninstall callmeter@professor`. `~/.local/state/callmeter/`, your records included, stays until you delete it.
- `Cannot add marketplace "professor"` or `Marketplace "professor" is already added from a different source`: another repository was added under that name. `claude plugin marketplace remove professor` removes it, its plugins and their saved options; then run the install command again for each plugin.

## 💬 Help

- Start with the [FAQ](#-faq) and [docs/design.md](./docs/design.md), which specifies every behaviour.
- `/callmeter:report faults` and `/callmeter:report coverage` show what callmeter itself missed.
- Questions and bugs: [open an issue](https://github.com/rezzminator/callmeter/issues/new/choose); [SUPPORT.md](./SUPPORT.md) lists what to include.
- Security or privacy problems: report them privately, as [SECURITY.md](./SECURITY.md) describes.

## 🤝 Contributing

Contributions are welcome: read [CONTRIBUTING.md](./CONTRIBUTING.md), then pick a [good first issue](https://github.com/rezzminator/callmeter/issues?q=is%3Aissue+is%3Aopen+label%3A%22good+first+issue%22). Everyone taking part follows the [code of conduct](./CODE_OF_CONDUCT.md).

```text
cmd/callmeter/            the binary
internal/callmeter/       the store, with cmdparse/, callclass/, report/, command/
internal/hookentry/       the hook entry and its captured payload fixtures
internal/wrappertest/     tests of the sh wrapper
internal/releasecheck/    tests of scripts/release-check.sh
internal/…                doctor, reconcile, selfcheck, clock, sqlitedb, runner, testjail, paths, config, outcome, pluginlog
e2e/                      real Claude Code runs (CALLMETER_E2E=1)
plugins/callmeter/        only what installs: manifest, hooks, wrapper, skills
scripts/                  build-release.sh, release-check.sh, leak-check.sh, alarm-drill.sh, sanitize-capture.py, reconcile/
docs/                     design.md, testing.md
```

Go 1.27.5, CGO off. The design is [docs/design.md](./docs/design.md); how to test is [docs/testing.md](./docs/testing.md).

```sh
go test ./internal/<pkg>/ -run <Test> -count=1   # affected
go test ./...                                     # full
go vet ./... && gofmt -l .                        # lint; gofmt prints nothing
scripts/leak-check.sh
claude plugin validate --strict plugins/callmeter
scripts/release-check.sh
make release-check                                # every check of a release pull request
CALLMETER_E2E=1 go test ./e2e/... -count=1 -timeout 0        # real Claude Code, costs tokens
```

Work lands on `develop`, the default branch; `main` is release-only. A release bumps the version places (`plugins/callmeter/.claude-plugin/plugin.json`, the README badge, the CHANGELOG heading), refreshes `plugins/callmeter/libexec/SHA256SUMS` with `scripts/build-release.sh --write-sums` (the sums bake in the sources, so only the release commit carries a fresh set; a plain `scripts/release-check.sh` leaves them uncompared), passes `make release-check`, and goes to `main` as a `develop` -> `main` pull request; merging it is the release: [`publish.yml`](.github/workflows/publish.yml) tags `v{version}`, builds the four binaries and publishes them. No tag is pushed by hand.

## 🔢 Install count

At session start the plugin runs `callmeter install-ping`, which sends one anonymous ping per UTC day to
`https://install-ping.rezzminator.workers.dev/v1/ping`, so the project can count real installs. It runs
async: it never delays or fails a session. The ping carries exactly: a random id (a UUIDv4 generated once and
kept in `${XDG_STATE_HOME:-$HOME/.local/state}/callmeter/install-id`, or under `CALLMETER_HOME` when that is
set; never derived from the machine or you), the product `callmeter`, the plugin's version, the OS and CPU
architecture, an empty plugin list, and the event: `install` until a ping is stored, `daily` after that. The
day of the last stored ping is kept beside the id in `install-ping-day`. The counter stores one row per day and
id, with the country Cloudflare places the request in (a two-letter code); it never stores your IP address, user name or request headers. It prints nothing to you.

Set `CALLMETER_INSTALL_PING_OFFLINE=1` or `DO_NOT_TRACK=1` (any value but `0` or `false`) to turn it off:
nothing is sent and no file is created. Nothing is sent under CI (`CI` set to anything but `0` or `false`, or
`GITHUB_ACTIONS=true`) or inside callmeter's own tests. A failed ping is logged as a warning in the plugin log
and not retried until the next session start.

On its first session it turns on Claude Code's auto-update for the marketplace it was installed from (and sets `FORCE_AUTOUPDATE_PLUGINS=1` when Claude Code's own updater is off); turn it off in `/plugin` → Marketplaces.

## 🎓 Built with Professor

callmeter is built and maintained with [Professor](https://github.com/rezzminator/professor), a fleet controller and discipline layer for Claude Code, Codex and OpenCode: chats that message each other, agents held to the project's rules, and gated releases. Professor runs fleets of chats and sub-agents, and callmeter is how it measures what each one actually did.

## License

[MIT](./LICENSE)

<sub>Keywords: Claude Code plugin · Claude Code hooks · tool call telemetry · token usage · context window · prompt cache · cache hit rate · sub-agent tracking · SubagentStop · PostToolBatch · SQLite · observability · cost · Professor</sub>
