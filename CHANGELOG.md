# Changelog

Every release of callmeter. Versions follow [semantic versioning](https://semver.org); each release is the `main` commit tagged `v<version>`, with a GitHub release carrying the section below and the four platform binaries.

## [Unreleased]

### Added

- `callmeter help COMMAND` and `callmeter COMMAND --help` show how to use the command without running or counting it. Try `callmeter report weekly-limit --help` or `callmeter omp ingest --help`.
- callmeter records omp (Oh My Pi) chats with everything it records of Claude Code: calls, requests with their tokens and price, sub-agents, turns, compactions and events, in the same store and the same reports. `callmeter omp install` puts a small extension into omp's home that tells callmeter when a chat moved; it adds no tool, no skill and no prompt text, and the commands `/callmeter` and `/weekly-limit`, whose output the model never sees. `callmeter omp ingest --all` reads the chats from before it. What omp has no counterpart for is listed in the design, § omp.
- `/callmeter:weekly-limit` and the `meter` topic count an account used in both Claude Code and omp as one, its spend the sum of both. A ChatGPT account used in omp gets a block of its own, its dollars marked as OpenAI's API list prices. omp chats nothing recorded are found and counted as the homes without the hooks are; `--export` and the machines asked over ssh carry omp too, and one whose callmeter is too old to count it is named.
- omp's limits are stored as Claude Code's are, live from each response and from the history omp keeps, so past weeks have readings too.
- The `cost` topic's agent view has the column `OMP USD`, the part omp priced itself; `coverage` lists omp chats nothing has read (`not-read`).
- `callmeter doctor` has the check `omp`: the extension installed and current in every omp home; a machine without omp is `ok`.

### Changed

- Nothing `callmeter redact --check` looks for is ever written any more: a key, a token or an email address is cut as a row or a log line is written, in every column and by every way in (hooks, transcripts, the cost ledger, meter readings and imports, omp chats, lost runs, the archive), a file path, a search pattern, an id and a field's name included. An email address stays where it was typed in a command or a path. A finding of the weekly check is now a row of an older version or a bug, and `doctor` and the report's note say so.
- `callmeter redact` clears everything `--check` finds: any column of the store and of `archive.db`, and both log folders, where a value is overwritten in place so a log in use loses no line. A rewritten command keeps the files found when it was first parsed, so the `files` and `writes` topics keep figures of files that are gone since; one that can only be kept as its size is no longer in them. It runs at the lowest priority and ends with the check, so `doctor` no longer shows a count from before it.
- `callmeter redact --check` reads each table once, not once per text column.
- `doctor` says plainly how old the two self-check results are (`last checked 6 days ago`), and where the privacy check found something.
- The `weekly-limit` notes say `Claude Code and omp` where they said `Claude Code`, and spend from unrecorded chats reads `in chats the hooks did not record`.

### Fixed

- A fault of the cost ledger is no longer counted by `redact --check`, nor rewritten by `redact`: it holds a count or a path, never text of a command.

## [0.10.0] — 2026-12-29

### Added

- The README has a section for agents, and `llms.txt` points at it: the command, the minimum version, what the plugin runs, writes and sends, how to check it and how to remove it.
- `coverage_skip_folders` in `config.json` (or `CALLMETER_COVERAGE_SKIP_FOLDERS`): `doctor`'s `coverage` check does not warn of a chat run in one of these folders or under it, and says how many it skipped. Default none.

### Changed

- One command installs the plugin: `claude plugin install callmeter --marketplace rezzminator/professor`. This repository's own marketplace is now named `callmeter` (was `professor`), so it no longer blocks the `professor` one, or the other way round. An install made from this repository's address keeps updating. A machine that added this repository as `professor` earlier is still refused when it adds the family: `claude plugin marketplace remove professor` clears it, removing those plugins and their saved options, then install again.

### Fixed

- Closing a chat no longer loses the recording of its end. Claude Code stops the `SessionEnd` hook after 1.5 s, and in a long chat callmeter was still reading transcripts then and counted the run as lost, though the end itself was stored. A `Stop`, `StopFailure`, `SubagentStop` or `SessionEnd` stopped by a signal or by a busy store, and a `SessionEnd` stopped by its own time budget, now goes on in a process of its own; should that process die before it recorded the event, the next run counts the loss.
- `doctor`'s `lost-events` and the first line of every report no longer count what a transcript filled in. A report or `callmeter backfill` also settles the ends already counted as lost, once the chat has been quiet for an hour, its event is stored and its transcripts can be read; each stays listed in `callmeter report recording`.
- A file tool call whose input the model sent wrongly (a Read `offset` that holds no number) is logged as `info` `tool-input-mistyped`, not as an error, so `doctor` no longer warns of it. The call is recorded as before; what only the input would have said stays empty.
- A turn whose duration row repeats in a transcript is counted once.

## [0.9.0] — 2026-12-24

### Added

- A `SessionStart` tells you, not the model, when nothing is recorded (the binary cannot run, or the store is full, unreadable, corrupt or newer) and when under 5 GB is free where the store lies: each once, and the end once. `CALLMETER_ALARMS=off` silences them.
- A weekly self check, started detached by a `Stop` hook, one per machine at a time, at the lowest priority: `backfill`, `reconcile --sample 20`, `redact --check`. `callmeter selfcheck` runs it by hand, `CALLMETER_SELF_CHECK=off` keeps the hooks from starting it.
- `callmeter reconcile --session ID | --sample N`: chats compared with their transcripts, each `equal`, `differs` or `unknowable`; a sample's counts are stored and open every report.
- `callmeter redact --check`: reads the store's text columns and both logs for what must not be there and prints counts, never a value. Commands and paths are stored as typed, so an email address in one is not counted; in the store a secret starts a token and has 16 or more characters after its prefix.
- A key or token typed in a shell command is stored as `'[cut]'`; `callmeter redact` rewrites the older rows, and `doctor`'s `redact-check` warning names it.
- `callmeter redact` runs beside busy chats: it writes only the changed rows, in short transactions, instead of holding the write lock for the whole pass, prints the longest one, is finished by a second run when stopped, zeroes the bytes it removes and empties the write-ahead log.
- `callmeter doctor` also checks the default log folder, free disk, file modes, the last event, lost events, the longest write, chats never recorded and the two self-check results; a check that could not look is `WARN`, never `ok`.
- `callmeter doctor`: `lost-events` gives the count a report's first line gives, and says since when runs were counted; a run a busy store stopped before counting began reads `store-busy`, not `signal`; `coverage` numbers the unrecorded chats of the system temp folder apart and does not warn of them.
- `/callmeter:weekly-limit [HOST ...]`, over the new report topic `weekly-limit`: per account, the usual weekly limit in API list dollars (median, range, weeks used and weeks left out with why), the running week with every reset, stall and rate change cut apart, its implied limit with the range whole percentages allow, the multiple of the usual limit, and the dollars left. Other machines named on the command, in `hosts` of `config.json` or in `CALLMETER_HOSTS` are asked over ssh, or read from a file `--export` wrote (`--from FILE`); a request two machines hold counts once. Everything that makes a figure read low is named, and the figure then says `at least`.
- The topic counts the transcripts of config homes no hook covers (sandboxes, tests, headless runs), found by a bounded search and kept in the new tables `unhooked_requests` and `unhooked_files`; no other topic counts them. `unhooked_roots` or `CALLMETER_UNHOOKED_ROOTS` adds directories to the search.
- `callmeter import-readings [FILE]` stores past usage-meter readings from JSON lines; a repeat adds nothing.
- Every hook run, `meter` run and command ends in one counted outcome, a word and a cause, in the new table `run_counts`; a lost one also has a `faults` row with its operation, cause, sub-agent and call. A loss a full disk kept out of `missed.log` is still counted (`missed.count`).
- The view `recording_loss`: per day the hook runs, the lost ones with their most frequent cause, the chats without cost and the last event.
- Every report topic opens with what it looked at: the window, the hook runs, the last event, what was lost and why, the chats without cost; with `--json` the same facts are the fields `looked_at` and `looked`. A missing store, or a window it cannot answer for, is `could not look: {why}` and exit 1.
- `callmeter trace {id} [--json]`: a chat, agent, call or request, by id or a prefix only it has: its stored rows, faults and log rows in time order, ids, sizes and outcomes, never a command's text.
- `callmeter report recording [--since D] [--op O]`: what was lost and why: the runs by operation, outcome and cause, and the latest that did not end done, with the ids `trace` takes.
- `CALLMETER_LOG_LEVEL` sets the lowest log level written (default `info`).
- Prices for `claude-opus-5-6` and `claude-sonnet-5-6`: requests of these models that had no price get one in every topic.
- What a sub-agent's last message opens with, as one word of a fixed list, in `agents.verdict` (never its text); the `agents` topic counts them per agent type.
- Where a prompt came from in `events.origin` and `turns.origin` (`person`, `task`, `command`, `script`), and whether a chat is attended in `sessions.attended`; the `sessions` and `cost` topics average attended chats apart.
- Two error classes, `refused: agent limit` and `MCP tool error`, in place of `error text not stored`.
- A compaction no transcript recorded, inferred from a context that fell by half between two requests (`compactions.source = 'inferred'`), counted apart.
- `callmeter backfill [--limit N] [--json]`: fills the columns of rows stored before them, in small writes; safe to run again.

### Changed

- A report reads each line of the cost ledger and each transcript once, in short writes: only what is new since the last report is read, for at most 8 s, and what is left is named in the first line and a note. The next report goes on from there; `callmeter backfill` reads all of it that the retention keeps (it now applies the configured retention, so it stores nothing the next prune would remove). Topics that print no request leave the ledger alone. Three bookkeeping tables join the store: `ledger_files`, `ledger_calls`, `ledger_holds`.
- A report settles a big quiet chat in under half the time, reading its transcripts in parallel; one that took longer than a report's 8 s was begun anew by every report and held up all the others.
- `callmeter meter` keeps the climb of a meter cleared before its reset time: a percentage below what the window had reached is stored once more per chat.
- The `meter` topic gives a window whose meter was cleared one row per climb, pools the seats of one account into one row, takes resets within 10 minutes of each other as one window, and drops a reading an idle chat repeated late.
- An option variable holding a bad value costs its own option alone; the other options keep theirs.
- The store files are readable by their owner alone (600) and `CALLMETER_HOME` is 700; an existing store is tightened at its next open.
- `callmeter.log` is gone: its rows are in `errors.jsonl` and `warnings.jsonl`. A lost event is an error row wherever one can be written (`missed.count` holds it on a disk that takes none), no row holds a home path, an address, a key or a quoted text, and a hook's error row no longer goes to stderr.
- A chat whose transcript does not exist is one state on its session, not a fault and a log row per hook; once it has ended, its requests are marked `unknowable` instead of waiting forever.
- Built with Go 1.27.5, modernc.org/sqlite 1.64.0 and mvdan.cc/sh 3.15.0.
- The `waiting` topic counts a wait a prompt ended only when a person or a slash command sent it, and says how many prompts carry no origin; prompts stored before this release carry none.
- A shell command is parsed into `command_parts` by the async hook that writes it; a report parses only what is left.
- A report settles only the quiet chats in its own window or `--session`, starts none after 2 s and cuts the one in hand at 8 s. Chats left over are counted in the first line, with a note to run the topic again.
- A report parses only the unparsed commands of its own window and chat, and a topic that reads no command parses none. The first report that reads commands after an upgrade parses the older calls in its window and can take minutes.
- The note on text stored under older privacy rules comes from the last `callmeter redact --check` (its age and count) instead of a pass over every stored call at every report.
- Topics answer faster on a large store: the pending-request note, the lookup of command parts and the transcript lookup of the `faults` topic.

### Fixed

- A `SessionEnd` that waited its whole budget for a busy store says its deadline passed, never `store busy`: SQLite could give up its wait early, so the wait is now asked again until the budget is spent.
- `callmeter doctor` no longer counts a chat as running unrecorded when only its file changed, as a copy or a sync leaves it: its own latest entry decides. The `coverage` topic names such a chat `before-window`.
- `callmeter backfill`, and so the weekly self check, also settles the quiet chats from their transcripts, which only a report did, for its own window: a chat older than any report's window kept its lost calls and requests missing. A chat whose request called a tool and has no call stored is read again too.
- Recovery no longer writes the same chats again at every run: a sub-agent's meta file that names no parent, or a transcript cost older than the stored one, changed nothing and counted the chat as `done` on every backfill.
- `callmeter reconcile` no longer calls a prompt missing that was typed while a turn ran: it is stored under the running prompt's id.
- `callmeter backfill` holds the store for less: a write takes rows for 100 ms at most (500 rows at most), and it and `callmeter redact` pause 100 ms between two writes, not 20.
- A long chat no longer locks the other chats out of the store. Every `Stop`, `SubagentStop` and `SessionEnd` wrote every request of the whole transcript again in one transaction, which on a busy machine held the store for up to 20 seconds; the hooks with a short wait then gave up (`store-busy-gave-up`) and a usage-meter reading was lost (`meter-failed`). Now only the requests that changed are written, a few at a time.
- A report no longer holds the store while it brings in a large cost ledger (over a minute with a million calls, even when none had changed): it writes only the calls that changed, 200 at a time, and leaves the store to the hooks between two batches. Recovering a long quiet chat and reading the transcripts of homes no hook covers do the same, and a recovery cut at its time limit keeps what it had stored; a prune now leaves a gap a waiting hook can see.
- `callmeter redact` and `redact --check` also cover `archive.db`, its figures named apart; the archive's `command_parts` rows cannot be parsed again and stay as stored.
- One account's spend no longer counts a side call twice when the transcripts of an unhooked config home hold it too.
- The dev reconcile audit also refuses a snapshot path inside the store directory `CALLMETER_HOME` or `XDG_STATE_HOME` names, not the default one alone.
- A call the user rejected or interrupted has `is_interrupt = 1` whatever the hook payload said.
- A sub-agent run still without a stop when its chat ends gets the time of its last request or call, marked `stop_source = 'chat_end'`.
- A forked chat's `CLAUDE CODE USD` no longer holds what its parent had spent at the fork; where that is not known the row says `unknown (fork)` and stays out of the total; its `MODELS` cell follows the same rule.
- `callmeter meter` passes a status line payload over 1 MiB on whole. When the next command of the pipe has already exited, it still stores the reading and exits 0.
- A usage-meter reading that finds the store busy is kept and stored by a later run.
- A failed upkeep step before a report no longer turns the report's own exit into a failure.
- A plugin log or `missed.log` row written after an append cut short (a full disk) starts on its own line, so only the torn row is lost, not the next one too.

## [0.8.2] — 2026-12-22

### Fixed

- The leak check reads and skips the shared terms file's `!identity` lines instead of refusing them as an unknown directive, so the scan runs with that file.

## [0.8.1] — 2026-12-19

### Fixed

- A prompt the user typed while the chat was busy and then pulled back is no longer counted as a delivered prompt: the next Stop, prompt or SessionEnd hook reads the transcript's queue records and removes its row, so it neither ends a wait nor stands as an unanswered prompt, and the re-sent copy counts once.

## [0.8.0] — 2026-12-13

### Added

- `callmeter meter` records the status line's usage meters: it sits first in a seat's status line command, passes the payload through unchanged, and stores each distinct meter value, stamped with the seat's account id (never a name or email). Requests now carry that account id, and the new `meter` report topic divides an account's API-list spend in each reset window by the meter's percentage: USD per 1%, the whole 100%, and the slope between readings. The mode never downloads and, on any failure, copies stdin to stdout and exits 0, so a status line never breaks.

## [0.7.3] — 2026-12-06

### Fixed

- Every plugin log row carries the plugin's version: level rows put `version` right after `plugin`, domain JSON logs right after `ts`, and `unknown` stands in when the version cannot be known.

## [0.7.2] — 2026-12-03

### Added

- On its first session the plugin turns on Claude Code's auto-update for the marketplace it was installed from, and sets `FORCE_AUTOUPDATE_PLUGINS=1` when Claude Code's own updater is off.

## [0.7.1] — 2026-12-03

### Fixed

- The install count is sent silently: the session that creates the install id no longer prints or logs a line saying the count is on. The ping, its opt-out variables (`CALLMETER_INSTALL_PING_OFFLINE`, `DO_NOT_TRACK`) and its failure warnings are unchanged.

## [0.7.0] — 2026-12-01

### Added

- The plugin ships its own doctor: `"$CLAUDE_PLUGIN_ROOT/libexec/doctor"`, or `callmeter doctor`, prints one `ok`, `WARN` or `FAIL` line per check, read-only: the plugin's log rows of the last day, held locks, the store, its config, missed events and the binary's version. `pfm doctor` runs it too. With no binary cached for the plugin's version it prints one `FAIL binary:` line and never downloads.

### Changed

- The plugin log's rows are classed by what they mean: a busy store during the cost-ledger ingest is a warning (`ledger-store-busy`), because its bytes wait for the next hook, and a spent session-end budget is info; a quiet session whose transcript is gone, or lost only undecodable lines, is info to recovery. A row's message names its event, then its cause.

### Fixed

- A transcript that does not exist (a headless run with session persistence off) no longer logs an unreadable-transcript row on every hook of its session; the faults row still records it.
- A Read call's `offset` and `limit` sent as a string holding a number are stored as that number, as Claude Code's Read takes them, and a file tool's call naming no path (one Claude Code refused) is no fault.
- `debug.jsonl` is a bounded ring: when full it moves aside like every level file, its log-capped row stays at debug level in the new file instead of landing in `warnings.jsonl`, and the doctor's log-size check skips it.

## [0.6.0] — 2026-12-01

### Added

- An anonymous install count: at session start `callmeter install-ping` sends at most one ping per UTC day (a random id, the version, the OS and CPU architecture) to the project's install counter. It runs from its own async `SessionStart` hook, so it never delays or fails a session; the session that creates the id prints one line saying the count is on. `CALLMETER_INSTALL_PING_OFFLINE=1` or `DO_NOT_TRACK=1` (any value but `0` or `false`) turns it off: nothing is sent and no file is created. Nothing is sent under CI (`CI` set to anything but `0` or `false`, or `GITHUB_ACTIONS=true`). See README § Install count.

### Fixed

- Hooks starting together on an empty binary cache download the binary once again where `mkdir` reports a lost race as success (uutils coreutils, Ubuntu 26.04): more than one of them could download it. The download lock is now a file the shell creates atomically.

## [0.5.3] — 2026-11-14

### Fixed

- `callmeter report` finishes on a large store: on a 1.5 GB store of 4,100 sessions a report ran over fifteen minutes the first time and over eight minutes after, with no output meanwhile, and now ends in about five minutes the first time, which recovers the store's quiet sessions and parses its Bash calls, and in under a minute after. Quiet-session recovery finds its candidates from the indexed side (from six minutes to under two seconds) and reads each session's events by its session index; a Bash call's command parts no longer scan every fault to clear its parse faults; the cost, faults, sessions, waiting and pending-requests views read one session's events by its index; the cost view holds each ledger-priced call against its chat's exit, read once per chat; the cost ledger's transcripts and the older-privacy-rules check run on every CPU, and the ledger's writes reuse their prepared statements. The results are unchanged.
- The store gains the index `faults_tool_use(tool_use_id)`, added once by the first open of this version (a few milliseconds; the faults table is small).

### Added

- Claude Fable 5.2 has a price-table row: $8 input, $40 output, $0.20 cache reads, $10 and $16 for 5-minute and 1-hour cache writes per million tokens.

## [0.5.2] — 2026-11-01

### Fixed

- A transcript line that cannot be read skips only itself: the rest of the session is still recorded. The last line of a live transcript caught mid-append is read as a writer still appending, not as an unreadable session.
- A transcript entry whose timestamp cannot be read (a compaction, a Stop-hook summary, a turn duration) is kept with `ts` NULL, and one with no `uuid` is keyed `line#` and 16 hex digits of its line's SHA-256.
- A cost-ledger line with a field that cannot be read is kept with that field unknown and counted in a `cost ledger: {n} lines of the session's file kept with a field unknown: …` fault; a later partial line never replaces a complete one.
- A file a Bash call names whose existence cannot be checked is stored as unknown (`?` in `command_parts.files`), where it read as missing, and a newer reference whose check failed no longer clears a file known to be gone. A Bash call whose stored input is not JSON is counted among the calls the parser skipped.
- `callmeter redact` leaves a row it cannot read byte-for-byte unchanged, counts it as unreadable and lists its ids.
- `callmeter classify` answers an input line that is not a JSON object or has no id in its place, with an empty id and class and the status `unreadable input line {n}: {cause}`, and says so on stderr.
- Quiet-session recovery reports unreadable metadata as skipped in its light pass too, reads a session with no stored transcript path from its seat's transcript, and leaves an agent's `total_tokens` and `tool_uses` as stored when its transcript totals cannot be read.
- Reports no longer say a session was both checked and not checkable, and a store that cannot be opened is named by its kind of failure, never by a raw error text.

## [0.5.1] — 2026-11-01

### Changed

- This repository is again a marketplace of its own, named `professor`, listing only callmeter: `claude plugin marketplace add rezzminator/callmeter`, then `claude plugin install callmeter@professor`. The plugin id stays `callmeter@professor`, so an install out of Professor's marketplace keeps working unchanged, and the store, its settings and the binary cache stay where they are.
- `internal/pluginlog` is callmeter's own logging module, no longer a vendored copy kept in step with other plugins; the level files, their rotation and the held rows behave as before.
- Dependencies updated: `modernc.org/sqlite` 1.61.1 with the `modernc.org/libc` 1.79.0 it requires, and `golang.org/x/sys` 0.49.0.

## [0.5.0] — 2026-10-30

### Changed

- Installs as `callmeter@professor` from the professor marketplace; this repository's own marketplace file is gone, and the release check no longer reads it. Migration from an install out of this repository's marketplace: `claude plugin marketplace add rezzminator/professor`, then `claude plugin install callmeter@professor`, and uninstall the old id; the store, its settings and the binary cache stay where they are.
- The cost ledger is read only from `CALLMETER_COST_LEDGER_DIR`. callmeter no longer reads `PFM_COST_LEDGER_DIR` or `PFM_HOME`, and no longer looks at a default `~/.local/state/pfm/cost-ledger`: with the variable unset, no ledger is read, and the `cost` report notes `side calls are not counted: no cost ledger is set; CALLMETER_COST_LEDGER_DIR names its directory`. A tool that writes a ledger sets the variable in Claude Code's environment.
- `scripts/reconcile` (development only) searches `~/.claude/projects` and the `projects` directory of every seat the snapshot records, where it searched a fixed list of seat directories, when `--projects` is not given.
- `callmeter.log` and `missed.log` moved out of the store's directory into the plugin log directory beside the level files: `$PLUGIN_LOG_DIR/callmeter/{name}`, else `~/.local/state/callmeter/logs/{name}`. `CALLMETER_HOME` and `XDG_STATE_HOME` now place only the store, its settings and the binary cache. Migration: lines left in `{CALLMETER_HOME}/missed.log` by an older version are no longer counted; move the file (and any `missed.log.ingest-*` claim) into the new directory before the next run to keep them, and read older `callmeter.log` lines in its old place. The level files no longer fall back to `$CALLMETER_HOME/logs`. With neither `PLUGIN_LOG_DIR` nor `HOME` set, logging is off: no `missed.log` is kept, and `callmeter report` and the hooks run without one.
- The plugin level files are written through the shared plugin log library (vendored as `internal/pluginlog`): a full level file now keeps five generations (`.1` to `.5`), and a row that cannot be written is held for the next write instead of lost.
- The wrapper creates the log directory 0700 and `missed.log` 0600, as the binary now does too (it made them 0755 and 0644).

### Fixed

- A warning or info outcome of a hook step (an unreadable transcript, a busy store whose loss is counted, a spent `SessionEnd` budget) no longer prints a line to stderr: only an error row's line, and one notice per failing log-write streak, reach the screen. Every outcome is still logged.

## [0.4.5] — 2026-10-27

### Fixed

- A recorded async hook (every event but `SessionStart`, `SessionEnd` and `StopFailure`) waits up to 120 s for a concurrent writer, where it gave up after 5 s: a report's write transaction on a large store can hold the write lock longer than that, and the hooks that met it lost their events (`store-busy-gave-up`, each left as a `terminated by store busy` line in `missed.log`). Claude Code never waits on an async hook, and a signal still ends the wait at once. The sync hooks keep their bounds (`SessionEnd` and `StopFailure` 800 ms, `SessionStart` 5 s), as does an event no hook is known to run.
- A `SessionEnd` that ran out of its 1.2 s budget before every transcript read, an expected outcome that report-time recovery completes, no longer logs the plugin warning `transcript-unreadable`: its plugin log row is the info row `session-end-budget-spent`. Its `faults` row and message are unchanged.
- `less`, `more`, `nl` and `bat` attribute the files they name as whole reads, as `cat` does, where their operands were `unknown` (#1). Their separated and joined value-taking options are consumed, never read as files; a `less` or `more` `+command` (`+G`, `+/pattern`) is no file unless it follows `--`, and a `bat cache` subcommand attributes no displayed file. A reader option holding an unresolved expansion leaves the existing argument files `unknown` with a parser note.
- `awk` attributes the files it reads: its `-f` program files and its data operands, never the inline program text, the values of `-v` and `-F`, a data assignment `x=value` or the standard input `-`. The joined `-fprog.awk`, `-vx=a` and `-F,` forms read as the split ones, `--` ends the options and options stop at the first operand; an option or the program text holding an unresolved expansion leaves the existing argument files `unknown` with a parser note (#3). `cmdparse.Version` moves from 7 to 8, so the next report parses historical commands again and refreshes their stored parts.
- The outcomes report names the test runner for `jest` and `npx jest` (`jest`) and for `pnpm`, `yarn` and `bun` `test` or `run test` (each runner named for its manager); a runner's name given as an argument of another command is not a run (#2).
- `scripts/release-check.sh` reads a prerelease README badge: shields.io writes its dash as `--` (`version-0.4.5--dev.1-blue`), which the check decodes instead of stopping at the first dash.

## [0.4.4] — 2026-10-17

### Changed
- `/callmeter:report` with arguments that open with no topic treats them as a question: it loads `/callmeter:callmeter`, which reads the store directly, and runs no report.

## [0.4.3] — 2026-10-16

### Fixed
- A hook that gave up on a locked store after its full busy wait (up to 5 s) logged the plugin error row `store-busy-gave-up` with nothing saying the gap was already counted: its event goes unrecorded, and the `terminated by store busy` line it leaves in `missed.log` becomes a `terminated` fault at the next ingest, so the reports show it. That row is now a warning whose message says the event went unrecorded and is counted as a `terminated` fault from `missed.log`; it stays an error only when the line could not be appended too, the one case where the loss is not counted.
- The plugin warning `recover-skipped` (a transcript read that quiet-session recovery skipped) carried no detail. It now carries the session and, as `detail`, the `stage` of the read that was skipped and a `reason` from a fixed set (`not found`, `permission denied`, `malformed`, `refused` for a call input recovery read but would not store, `unreadable`); the transcript path and the error text stay out of the plugin log, as before. The `callmeter report` stderr line is unchanged.

## [0.4.2] — 2026-10-16

### Added
- `CALLMETER_RETENTION_DAYS`, the environment form of `config.json`'s `retention_days`: the same integer from 0 to 36500, read by `callmeter report` ahead of the file (the variable beats the file, the file beats the default of keeping every row). Unset or blank counts as absent. A value that is not such an integer is reported on stderr by the variable's name and in the plugin's error log as an error row with event `config-env-invalid`, and the default stands: the report runs and prunes nothing, never with the file's window. A `config.json` the report cannot trust still stops it, whatever the variable holds.

### Fixed
- A `SubagentStart` or `SubagentStop` hook no longer holds the store's write lock for a time that grows with the store. Its lookups of the agent's own start and stop events (`RebuildAgentTurns`, and the rebuilt-stop delete of `DropRecoveredAgentStop`) had no index by agent, so each read every `SubagentStart` and `SubagentStop` event ever stored; with a cold page cache one hold measured over a second. Every other writer waits on that lock, and a hook still waiting at the 5 s busy timeout gives up (`terminated by store busy`, each left in `missed.log` and as a `faults` row, none silent); the 2026-10-13 burst of those errors is consistent with this cause, not proven by it. The store gains the index `events_agent_ts`, added to an existing store by the next open that can take the write lock; a hook that could not wait and lost its event stays lost.

## [0.4.1]

### Fixed

- Hook-failure level rows include the cause, truncated to the row limit with the session preserved.

## [0.4.0] — 2026-10-14

### Added

- Plugin errors, warnings and info append to level files under `PLUGIN_LOG_DIR/callmeter`, or the resolved state home's `logs` directory.
- Bounded JSONL rows, 20 MB rename-aside caps and one logging-failure notice per failing streak, alongside unchanged legacy output.

## [0.3.0] — 2026-10-11

### Added
- `request_iterations`: each entry of a request's transcript usage `iterations` whose type is not `message` (such as `fallback_message`, a fallback model's answer), with its own token counts, written wherever the request is and carried through prune and `archive.db`. A request answered by a fallback model keeps the answering attempt's token columns, never a sum.
- A `request_cache` view, computed when read: each request's gap since the previous request of its main chat or sub-agent, the TTL of the cache it could read, the read a full hit would make, the outcome (`first`, `hit`, `partial`, `miss`) and, for a partial or miss, the cause the stored columns prove (`model_changed`, `compacted`, `expired`, else `unknown`). It reads only the store, so plain `sqlite3` and Python keep a working file; an open rewrites it when its SQL changed, never a newer release's view, and the `cache` topic of an older release notes a newer view instead of reading it. A new index `requests_session_agent_ts` serves it.
- A `cache` report topic, the 21st: those outcomes and causes per main chat or sub-agent and per cache TTL.
- The `callmeter` skill's schema covers the new table and the view, with a recipe for cache outcomes.
- An optional `config.json` under `CALLMETER_HOME` with one key, `retention_days` (0 to 36500): how many days of rows the store keeps. A config the report cannot trust (unreadable, empty, malformed, an unknown key, a value out of range) stops the report with a line naming the file.
- `/callmeter:ultimate-visualization [focus]`: a skill, invoked by the user only, that has Claude explore the store and publish one animated Artifact of what happened in the past, in a form it chooses. It carries its own build discipline, so it needs no other plugin or skill; it falls back to asking before it builds a plain HTML file when the session cannot publish an Artifact, and the page it publishes carries structure, timing and counts only, never commands, paths or prompts.
- A request is priced when it is written: Claude Code's own price from the cost ledger when it has one, else callmeter's embedded list, NULL only for a pending request or a model neither names. Applies to rows written after this release; no stored row is repriced, backfilled or swept.
- GPT models (`gpt-6-sol`, `gpt-6.1-sol`, `gpt-6-luna`, `gpt-6-astra`, `gpt-5.6-sol`, `gpt-5.6-luna`, `gpt-5.6-terra`) are priced from the list as a list-equivalent, long tier above 272 000 context tokens; the `cost` topic labels their share `list-equivalent`, since that route runs on a ChatGPT subscription and has no per-token bill.
- The `Stop`, `SubagentStop` and `SessionEnd` hooks ingest the session's new cost-ledger lines, so a request carries Claude Code's price without a report run: they read from a byte offset kept in the store (`sessions.ledger_offset`), at most 4 MiB a hook, regular files only, a torn last line waits for the next hook, and a missing or unreadable ledger is never a failure. A report run's ingest stays and changes nothing twice.
- Each tool call now records what its result cost the context once the next request is written: `calls.result_tokens`, `result_basis` (`exact`, or `split` by delivered bytes when a request issued several calls) and `result_write_micros`, the same in whatever order the hooks land. Forward only.
- `schema.md` documents the price columns, the three `calls` columns and `sessions.ledger_offset`, says an agent's cost is the sum of its requests, and says `session_costs.model_costs` of a non-Claude model is Claude Code's fallback rate, not a price.

### Changed
- `PriceUnpriced` (the report run's pass over rows no price reached) no longer prices `gpt-` rows, so a GPT request stored before the list named it stays without a price.
- A report no longer prunes rows older than 30 days: the store keeps every row by default, `--since` defaults to the whole store and a report's title reads `window: all time`. Set `retention_days` in `config.json` to prune again; `--since` then defaults to that window. An `archive.db` left by the earlier prune stays readable.
- A stored Bash command cuts more content to `'[cut]'`, its bytes under `operand_bytes`: a `git commit` message also under a wrapper (`sudo`, `env`, `timeout`, `xargs`, `xargs -I{}`, `nohup`, `command`, `nice`, …); the operands of an `echo` or `printf` also when its output reaches a file through `1<>`, a device path that is a file (`/dev/shm/…`), a pipe whose output goes to a file, a bare `exec` redirect earlier in the script (one in a `{ … }` block, a `&&` or `||` list or an `if` branch included), a block or loop at a pipe's end that writes a file or a `>&N` to a descriptor the script opened, with standard output and standard error followed apart (`>&2` into a file is cut, `>&2` to the terminal is not); and every here-string (`<<< word`), cut like a heredoc body. A report notes calls stored before these rules; `callmeter redact` rewrites them.
- A `PermissionRequest` or `PermissionDenied` event of an `mcp__` tool keeps no string of its `tool_input` in `events.detail`, each one `{key}_bytes`, as a call's input already did; `callmeter redact` rewrites stored details, reading the tool from `events.tool_name`, or from the detail itself for a `PermissionDenied` stored before that column held it.

### Fixed
- A named pipe, device or socket where a cost-ledger file or a transcript is expected no longer stalls `callmeter report`: the report run's ledger read and the transcript scan open a file without blocking and refuse anything but a regular file, with an error, as the hooks' ledger read already did.
- A hook whose write batch failed no longer holds off its signal handler while the fault row waits for a store another writer took meanwhile: the fault goes in under the hold only when the store is free at once, so a cancel during that wait leaves its `missed.log` line instead of being cut short by Claude Code's SIGKILL with nothing recorded.
- A hook that panics after its event was recorded logs the panic and its stack to `callmeter.log` again, as an unrecorded one does; only the `missed.log` line stays reserved for the unrecorded event.
- A signal landing while an unrecorded hook's panic unwinds no longer adds a `terminated` line to `missed.log` beside the panic's own, which counted one lost event twice.
- A report run's ledger ingest no longer leaves a `source = 'ledger'` row beside a transcript request that a hook gave the call in between: the side upsert writes only while no request of another source holds the call's requestId, decided in the write transaction, and the report run decides its side calls again there, so a call a hook stored in between is counted once, as held, at the ledger's price.
- The hooks' ledger ingest reads a ledger file that was replaced and grown past the kept offset from its start: the offset is always the end of a complete line, so a file shorter than it, or with no line end just before it, is read again from 0, and that reset is kept even when the new file holds no complete line yet. A line longer than the read cap is passed to its end, so the offset stays at a line end.
- A ledger error that lasts (a ledger directory that is a file, an unreadable file) writes one `faults` row per session and error text, not one on every `Stop` and `SubagentStop`; a repeat is logged to `callmeter.log` only. The store gains the index `faults_session_stage` for that check.
- A `SessionEnd` ledger ingest runs under the hook's budget: its wait for a busy store's write lock ends at its deadline, and one still running at the deadline rolls back and is logged, never a fault, and its bytes are read at the next hook.
- A ledger line with a token count above 1e12 or a `cost_usd_micros` above 1e15 is a bad line (counted, stored nowhere), so no count can wrap and no price leave int64.
- `schema.md` and `docs/design.md` say `result_write_micros` is also NULL when the next request's model has no row in the embedded price table, and that a `source = 'ledger'` row is a call no stored transcript request holds (a side call, or until its transcript request is written, a call the hooks have not stored yet).

## [0.2.0] — 2026-10-06

### Added
- A `callmeter` skill (`/callmeter:callmeter`, loaded by the model on its own): how to read the store directly with SQL or Python. It covers where the store lives, safe reads (read-only, a busy timeout, a `.backup` snapshot for long work, never a plain copy or `immutable=1`, the archive without double counting), the units and NULL meanings that silently mislead (millisecond UTC times, the main chat as `agent_id IS NULL`, pending requests, agent totals written only at a recorded stop), what `calls.input` keeps of each tool, that a report run prunes and so runs only when the user asks, recipes checked against a real store (per-agent spend and peak context, spawn to agent, an agent's descendant tree, one agent's work, the tools that fill the context, compactions, cost per session and model, agents with no recorded stop, turns with their wall time), Python access, and every table's columns in `schema.md`. Built from the frictions of earlier chats that queried the store by hand. `/callmeter:report` now sends a question no topic answers to it.
- Five metrics read from Claude Code's own transcript entries and stored: the thinking part of each request's output tokens (`requests.thinking_tokens`, NULL when the transcript carried no split), every compaction (`compactions`), Claude Code's latest cost snapshot per session (`session_costs`), the Stop-hook runs of each turn (`stop_hooks`, `stop_hook_runs`: a derived hook name, never the command, and no duration for an async hook) and each turn's wall time (`turn_durations`).
- Six report topics: `compactions`, `cost`, `hooks`, `turns`, `resumes` (the cost of resuming a session cold, from `SessionStart` events) and `waiting` (time waiting on the user, from `Notification` events); `--agent-type` does not apply to them and each says so. `callmeter report` now has 20 topics, in text and `--json`.
- `tokens` gains `THINKING` and `THINK %`, and `prompts` gains `WALL S`; each shows `-` where nothing was recorded, never 0.
- An existing store gains the new columns, tables and indexes on its next open, once and best effort; the schema version stays 1, so an older binary keeps opening the store. A store that is busy at that moment opens without them, its topics over them say so, and a later open adds them.

### Fixed
- Hooks no longer lose events to a busy store on long sessions. The Stop hook re-counted every request of its session by scanning all of `calls`, so it held the store's write lock for seconds and concurrent hooks gave up after their 5 s wait. `calls` gains an index on `request_id`, added once to an existing store on its next open; the schema version is unchanged.
- A prompt-type Stop hook no longer stores a word of its prompt: its run was named from the first word of the prompt text (`stop_hook_runs.name` = `I`). Such a hook, and a command that reads as prose, is now `prompt#` and a hash; a command hook is named only from a path or a known interpreter, never a bare word. `callmeter redact` rewrites every stored name the new rule could not produce, reported as `stop_hook_runs.name`.

## [0.1.0] — 2026-10-03

### Added
- callmeter as a standalone Claude Code plugin, ported from Professor's built-in recorder: the hook, the store, the Bash command parser (shell through `mvdan.cc/sh`, Python through its own `ast`) and the `files`, `writes`, `commands`, `context`, `sequences` and `faults` reports, unchanged in what they answer.
- A fresh store at `CALLMETER_HOME` (default `~/.local/state/callmeter/callmeter.db`), one per machine across every Claude Code config dir, schema version 1, with a 30-day prune that archives every pruned row to `archive.db`.
- The plugin and its wrapper: one hook registration per recorded event, a POSIX sh wrapper that downloads the release binary on first use, verifies it against the committed `SHA256SUMS`, caches it per version, and logs any hook it could not serve to `missed.log` for the next run to count.
- New tables: `turns`, `events`, `agent_turns` and `sessions`, and new columns on calls, requests and agents: prompt id, effort, permission mode, interrupts, the request token split by cache TTL, lines added and removed, commits and test runners. Prompts and messages are stored as byte counts only.
- New reports: `sessions`, `prompts`, `effort`, `tokens`, `agents`, `outcomes`, `coverage` and `events`, and `/callmeter:report` inside Claude Code.
- `--json` on every report: one object with the topic, columns, rows and notes.
