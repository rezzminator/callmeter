# callmeter store schema

Every table, one row per what, and the columns whose meaning is not their name. Times are Unix milliseconds UTC; `seat_dir` is the Claude Code config dir the row came from, `config_dir` the home whose `projects/` holds the transcripts, both the omp home (the folder with `sessions/`) for an omp chat, whose rows are described under [omp chats](#omp-chats); On `calls`, `requests` and `agents`, `source` is `hook` for a row a hook wrote and `transcript` for one rebuilt from a transcript by a report run; a `requests` row can also be `ledger`, a call no stored transcript request holds (usually a side call no transcript records, also, until its transcript request is written, a call whose request the hooks have not stored yet) that a hook or a report run took from the cost ledger (`events.source` is something else, below). Contents: [calls](#calls) · [call_files](#call_files) · [call_commits](#call_commits) · [requests](#requests) · [request_iterations](#request_iterations) · [request_cache](#request_cache) · [agents](#agents) · [agent_turns](#agent_turns) · [turns](#turns) · [events](#events) · [sessions](#sessions) · [command_parts](#command_parts) · [faults](#faults) · [compactions](#compactions) · [session_costs](#session_costs) · [stop_hooks and stop_hook_runs](#stop_hooks-and-stop_hook_runs) · [turn_durations](#turn_durations) · [meter_readings](#meter_readings) · [omp chats](#omp-chats) · [Joins](#joins)

A store gains newer tables and columns on its next open; `PRAGMA user_version` stays 1, so test for one with `SELECT 1 FROM pragma_table_info('requests') WHERE name = 'cost_usd_micros'` or `sqlite_master`, never by version.

## calls

One row per tool call. Key `tool_use_id`.

- `session_id`, `agent_id` (NULL: the main chat), `agent_type`, `request_id` (the model request that issued it), `prompt_id` (the user prompt it ran under).
- `ts`: the call's start; NULL when no hook gave one and the transcript entry that issued it had no readable timestamp. `duration_ms`: NULL while running or when no result hook landed.
- `tool`: the name as called (`Bash`, `Read`, `Agent`, `mcp__server__tool`, …).
- `input`: sanitized JSON, never content. Every text field it drops becomes `{name}_bytes`, its byte count. Bash and Monitor keep `command`, with each heredoc body cut (`heredoc_bytes`) and a commit message, the operands an `echo`/`printf` writes to a file (or into `tee` or a pipe ending in one) and every `<<<` here-string replaced by `'[cut]'` (`operand_bytes`); a command that cannot be cut safely keeps only `command_bytes`. Edit and Write keep `file_path`, with `content_bytes`, `old_string_bytes`, `new_string_bytes`; MultiEdit `edits_bytes`. Agent keeps `subagent_type`, `model` and its booleans, with `prompt_bytes`, `description_bytes`, `name_bytes`. File tools keep `file_path`, `path`, `pattern`, `glob`; numbers and booleans stay. An `mcp__` tool keeps only numbers, booleans and `*_bytes` of its strings.
- `cwd`: for Bash, the directory the command started in (where it ended when its start hook was lost); for other tools, the directory the result hook reported; NULL for refused calls.
- `failed`: 1 failed, 0 succeeded, NULL outcome not recorded. `is_interrupt`: the user interrupted or rejected it (rows from before it was derived: `callmeter backfill`). `error`: never the error text, only `Exit code N`, an outcome label (`denied by a PreToolUse hook`, `denied by permission`, `rejected or interrupted by the user`, `refused by Claude Code`, `refused: agent limit`, `MCP tool error`) or `error text not stored`.
- `bytes_real`: the tool's real output size; `bytes_delivered`: what reached the model's context (smaller when Claude Code spilled the output to a file, whose path is `persisted_path`). `bytes_real` is NULL for a successful Edit, Write or Agent call; a failed call of any tool stores its error text's length.
- `file_path`: the file a file tool named. `file_bytes`, `file_bytes_before`: its size after and before an Edit or Write; `file_bytes_before` is 0 on a Write that created the file and NULL when the call recorded no result. MultiEdit and NotebookEdit carry `file_bytes` only, and NotebookEdit no line counts. `read_start`, `read_lines`, `read_total_lines`: the range a Read returned and the file's length. A file tool's input or result field of the wrong type leaves its own column NULL (a Read whose offset is not a number has `read_start` NULL) and is one `payload` fault; the other columns are kept.
- `lines_added`, `lines_removed`: an Edit's or Write's diff size; a Write that created a file counts its content's lines, with or without a `structuredPatch`. `commit_sha`, `commit_branch`: a `git commit` the call made. `test_runner`: the runner a test command used.
- `effort`, `permission_mode`: as the hook payload carried them.
- `result_tokens`, `result_basis`, `result_write_micros`: what the call's result cost the context, read from the request after the one that issued the call (the next request of the same `session_id` and `agent_id` stream), forward only; NULL on every call written before the columns existed, on every call whose request is the stream's latest, and while either request is pending. They depend only on the stored rows, never on the order the hooks landed them. `result_tokens` is the context growth from the issuing request to the next, `context_tokens(next) − context_tokens(issuing) − output_tokens(issuing)` clamped at 0, NULL when the next request is not known or the context fell by more than 5 000 tokens (a compaction). `result_basis` is `exact` when the issuing request issued this one call, `split` when it issued several and the growth is divided in proportion to each call's `bytes_delivered` (NULL tokens with basis `split` when a size is unknown or all are 0); once the next request is known it is set even when `result_tokens` is NULL. `result_write_micros` is `result_tokens` at the next request's average cache-write price per token, in USD millionths; NULL when `result_tokens` is NULL, when the next request carries no price, or when the next request's model has no row in callmeter's embedded price table (the ledger's price is a total and holds no per-token cache-write rate, so the rate is always the table's). The tokens are the context growth between the two requests, an estimate for a `split`, never a count the API reported. The growth is everything that entered the context in that step, so it also holds what the harness added besides the result (a system reminder, a hook's context, a loaded tool schema): a call whose `result_tokens` far exceed its `bytes_delivered` is carrying that, and the first call of a stream usually is (the step after a stream's first request adds about 2 000 to 3 000 tokens; 78% of first calls exceed their delivered bytes by over 300 tokens, against 5% of later calls). To price the results alone, take the later calls, or cap each call at its `bytes_delivered`, since a text result is at most one token per byte.

## call_files

One row per further file a call changed; its first file is in `calls`, or in none when the tool names no file (`Bash`, `Eval`). Only omp chats fill it. Key `tool_use_id`, `seq`. `ts`, `tool` (`Edit` or `Write`: what was done to the file, not the call's own tool), `file_path`, `file_bytes`, `file_bytes_before`, `lines_added`, `lines_removed` as on `calls`. Files and line sums are `calls` `UNION ALL` `call_files`; count calls over `calls` alone. A Bash or Eval call's file here can also stand in its `command_parts` as a `write`: one write, count it once.

## call_commits

One row per further commit a call made; its first is in `calls.commit_sha`. Only omp chats fill it: an `Eval` cell can commit several times. Key `tool_use_id`, `seq`. `ts`, `commit_sha`, `commit_branch`. All commits are `calls` with a `commit_sha` `UNION ALL` `call_commits`.

## requests

One row per model request (one assistant message). Key `request_id`: the API message id, or `pending:{first tool_use_id}` with `pending = 1` until the transcript shows it, or (`source = 'ledger'`) the API request id of a call the cost ledger holds and no stored transcript request holds.

- `session_id`, `agent_id` (NULL: the main chat), `prompt_id`, `ts` (NULL: its transcript entry's timestamp could not be read), `model`, `stop_reason`.
- Every token column below is NULL on a request no transcript entry of its message gave usage: unknown, never 0.
- `input_tokens` (uncached input), `cache_read_tokens`, `cache_creation_tokens` (split by cache lifetime into `cache_creation_5m_tokens` and `cache_creation_1h_tokens`), `context_tokens` (the sum of the first three: the request's whole prompt), `output_tokens`, `thinking_tokens` (part of output; NULL when not reported).
- `api_request_id`: the Anthropic API request id (`req_…`), the transcript line's `requestId` (the key is the message id, this is the other id the cost ledger uses); NULL on a row written before the column existed and not yet matched to a ledger row. On a `ledger` row it equals `request_id`.
- `cost_usd_micros`: the request's price in USD millionths (divide by 1e6), `cost_source` where it came from, set when the row is written: `ledger` is Claude Code's own price of the call, taken from the cost ledger by `api_request_id` (it wins, and stays once present); `omp` is omp's own price, from its session file; `table` is callmeter's embedded price list applied to the row's own tokens (the 5 m / 1 h cache split when it has one, else every cache write at the 5-minute rate; Haiku 5.5 above 100 000 context tokens at its long-context rates; no server-tool fee such as a web search, and no advisor iteration); both NULL for a pending row or a model the list does not name: an unknown price, never a zero. A `table` price is set when the request is written and changes only when the row is written again with other tokens: a row written before this existed keeps its price or its NULL as it was. Sum with `COALESCE(SUM(cost_usd_micros), 0)` only after counting the NULL rows.
- A GPT request (`model` starting `gpt-`) is priced from the list too, but its price is a list-equivalent, never a bill: the GPT route runs on a ChatGPT subscription, so there is no per-token charge, and the cost ledger holds no GPT call. For GPT, `input_tokens` is the uncached input and `cache_read_tokens` the cached part; cache-write tokens are priced at the input rate; above 272 000 context tokens (`input + cache read + cache creation`) the long-tier rates apply. GPT rows written before the list named these models stay NULL. Say "list-equivalent" when quoting a GPT sum, and split it from the Claude sum with `lower(model) LIKE 'gpt-%'`.
- There is no per-agent cost column: `agents` holds no price. An agent's spend is the sum of its requests, `SUM(requests.cost_usd_micros) GROUP BY agent_id` (NULL `agent_id`: the main chat), its own side calls included and its sub-agents' requests not.
- `account_uuid`: the seat's signed-in Claude account id when the request was written (`.claude.json` `oauthAccount.accountUuid`); NULL for an API-key seat, a `ledger` side call, or a row written before the column existed (`callmeter backfill` fills those only where the config folder ever named one account). Join to `meter_readings` on it.
- `query_source`: what the call was for, as the cost ledger reported it (`repl_main_thread`, `agent:builtin:general-purpose`, `web_search_tool`, `web_fetch_apply`, `agent_summary`, `prompt_suggestion`, `compact`, …); NULL when no ledger row priced it.
- `source = 'ledger'`: a call no stored transcript request holds: usually a side call, spend Claude Code made that no transcript records (a WebSearch or WebFetch helper call, an agent summary tick, a prompt suggestion), but also, until the transcript request is written (its write adopts the row) or a report run classifies it, a call whose request the hooks have not stored yet; written from the cost ledger (`$CALLMETER_COST_LEDGER_DIR`; unset, there is none) by the Stop, SubagentStop and SessionEnd hooks (the new bytes of the session's file, `sessions.ledger_offset`) or by a report run with its `session_id`, `agent_id` (NULL: the main chat; `?`: the ledger could not learn the agent), tokens and price; it has no `stop_reason`, `prompt_id` or `calls`, and a transcript analysis (`request_cache`, `context`, `waiting`, a session's model) leaves it out. When a transcript request later turns up for the same `api_request_id` its write adopts the ledger row's price and `query_source` and drops the ledger row (a report run does the same for any left over); the transcript row is the call. Without a ledger directory a store has no such rows: a chat's request sum then leaves its side calls out, and `session_costs.cost_usd` (Claude Code's own total) is the figure that includes them. A ledger line with a field missing or unreadable is still written: its tokens, ts or cost NULL where the line lacked them; a table price needs all four token counts.
- `unknowable`: 1 on a pending request whose chat ended without a transcript: its tokens and price will never be known. `pending` stays 1, so a filter on `pending = 0` leaves it out.
- `calls`: how many tool calls the request issued. A request with none (a final text answer) has no `calls` row pointing at it, so a filter that goes through `calls` drops it.
- A request whose usage lists `iterations` with a `type` other than `message` has a `request_iterations` row for each such entry. For a `fallback_message` (a fallback model answered) the request keeps the answering attempt's `input_tokens`, `cache_read_tokens`, `cache_creation_tokens` and `output_tokens`, never their sum over the attempts, and its 5 m / 1 h split can be the first attempt's, so the two split columns may not add up to `cache_creation_tokens`; for any other type the relation is unverified.

## request_iterations

One row per entry of a request's transcript usage `iterations` whose `type` is not `message` (the message itself). Key `request_id`, `seq`: the entry's index in that list (0 is the first attempt). Seen so far: `fallback_message`, the answer of a fallback model after the first model's attempt (`seq` 1). Other types are stored the same way; how their tokens relate to the request's columns is unverified.

- `ts`: the request's. `type`, `model` (NULL when the entry names none).
- `input_tokens`, `cache_read_tokens`, `cache_creation_tokens`, `cache_creation_5m_tokens`, `cache_creation_1h_tokens`, `output_tokens`: the entry's own counts, copied, never derived; NULL when the entry lacks one.
- A request with no such attempt has no row here: no row is not "no fallback" for a request recorded before this table existed.

## request_cache

A view, computed at read time: one row per request that is not pending and has a `ts`, judged against the previous request of its party, the same `session_id` and `agent_id` (the main chat, or one sub-agent).

- `request_id`. `gap_ms`: this request's `ts` minus the previous one's; NULL for a party's first request.
- `entry_ttl`: the lifetime of the cache this request could read, from the latest earlier request of the party that wrote cache (`cache_creation_tokens > 0`): `1h` or `5m` by its split, `mixed` when it wrote both; NULL when none wrote, or the writer carried no split.
- `expected_read`: the previous request's `context_tokens`, what a full cache hit would read.
- `outcome`: `first` (no previous request), `hit` (`cache_read_tokens` at least 95 % of `expected_read`), `partial` (at least 50 %), `miss`; NULL when either count is unknown, never a miss.
- `cause`, for `partial` and `miss` only, the first the stored columns prove: `model_changed` (another model than the previous request's), `compacted` (a `compactions` row of the party between the two requests), `expired` (`gap_ms` past `entry_ttl`: 1 h, or 5 m for `5m` and `mixed`), else `unknown`. No stored column proves a changed thinking block or prompt prefix: those land in `unknown`.
- It leaves out `requests` rows with `source = 'ledger'`. Join it to `requests` on `request_id` for the party, model and time. It reads only this file; an open recreates it when its SQL differs from the shipped one, unless the stored view's `-- version N` marker is newer; a callmeter older than the stored view does not read it.

## agents

One row per sub-agent. Key `agent_id`, the id the Agent tool returns.

- `session_id`: the main chat it belongs to. `agent_type`, `model`, `prompt_id`.
- `parent_tool_use_id`: the `calls.tool_use_id` of the Agent call that started it; NULL when that link was never recorded.
- `started`, `stopped` (NULL: running, or its stop never recorded). `total_tokens`, `tool_uses`: whole-transcript totals written when a stop is recorded or rebuilt by a report run; NULL while running or after a lost stop; filled, never overwritten, by a rebuilt stop earlier than the stored one; unchanged when the transcript's totals could not be read.
- `stop_source`: `chat_end` when the run sent no stop and `stopped` is the time of its last request or call, set as its chat ended; leave those out of run lengths (`stop_source IS NULL`). NULL: the stop is the agent's own.
- `verdict`: the word the last message of the latest stop opened with: `DONE`, `PARTIAL`, `BLOCKED`, `PASS`, `FIXED`, `FAIL`, `REVIEWED`, `BUILT`, `QUESTION`, `CLEAN`, `APPROVED`, `REJECTED`, `STOP`, or `unstated`; NULL for no message. Never the message's text.
- `transcript_path`: may be NULL; sub-agent transcripts sit at `{config dir}/projects/{project}/{session_id}/subagents/agent-{agent_id}.jsonl`.
- An omp sub-agent's id is `{session_id}/{name}`, and its file sits at `{transcript_path of the session, without .jsonl}/{name}.jsonl`.

## agent_turns

One row per turn of a sub-agent (an agent woken again by a message gets another). Key `agent_id`, `seq` (from 1). `started`, `stopped` (NULL: open; `started` NULL: a stop with no recorded start), `start_event_id`, `stop_event_id` into `events`.

## turns

One row per `Stop` or `SubagentStop` firing: turn ends only, never prompts. Key `event_id`. `event`, `agent_id`, `prompt_id`, `ts`, `effort`, `permission_mode`, `last_assistant_message_bytes`, `stop_hook_active`, `background_tasks` and `session_crons` (sanitized JSON). `origin`: the `events.origin` of the prompt a main-chat `Stop` served.

## events

One row per lifecycle hook firing other than the four tool events: `Stop`, `UserPromptSubmit` (prompts live here, `prompt_bytes` their size), `SessionStart`, `SessionEnd`, `SubagentStart`, `SubagentStop`, `Notification`, `PreCompact`, `PostCompact`, `InstructionsLoaded`, `PermissionRequest`, `UserPromptExpansion` (a typed slash command: `command_name`), `StopFailure` (`error_type`), and others as Claude Code adds them. Key `event_id`.

- `source`: SessionStart's `startup`, `resume`, `clear`, `compact`, `fork`. `reason`: SessionEnd's reason. `trigger`: a compaction's `auto` or `manual`. `load_reason`, `memory_type`, `file_path`: an InstructionsLoaded's.
- `detail`: sanitized JSON of the rest, numbers and labels only; the `tool_input` of an `mcp__` tool's permission event keeps only numbers, booleans and `*_bytes`. A resume's `SessionStart` carries `seconds_since_last_response`, `context_tokens`, `prompt_cache_likely_expired`, `estimated_cache_write_usd`; a Notification carries `notification_type` (`idle_prompt`, `permission_prompt`, …).
- `PreCompact` and `PostCompact` carry no `agent_id`, so they cannot tell a sub-agent's compaction from the main chat's: `compactions.agent_id` does.
- `origin`, of a `UserPromptSubmit`: `person`, `task` (a finished background task or another agent's message), `command` (a slash command), `script` (a chat nobody attends); NULL when it cannot be told, and on every row stored before the column.

## sessions

One row per session. Key `session_id`.

- `first_ts`, `last_ts`: over every run of the session. Recording starts when the hooks were installed, so a session older than that begins mid-way.
- `model`: of its latest main-chat request. `start_source`: its first SessionStart's source. `end_reason`: its latest SessionEnd's reason, `never` (the latest run ended with no SessionEnd), `lost` (the SessionEnd hook ran and its write was lost), NULL (unknown or still running).
- `attended`: 1 an interactive chat, 0 a headless or SDK one, NULL unknown (from `CLAUDE_CODE_ENTRYPOINT` at SessionStart). Average per chat over attended and unattended apart and say both counts.
- `cwd`, `transcript_path`, `host`, `tz_name`, `tz_offset_minutes` (the user's time zone), `engine`. Each `{column}_ts` is the ts of the run that supplied that column.
- `transcript_state`: what the hooks last found at the session's transcript path: `read`, `partial`, `absent` (no file: its tokens and cost are unknown for good) or `unreadable`; `transcript_state_count` times in a row, from `transcript_state_first_ts` to `transcript_state_last_ts`. NULL on a session from before the column existed.
- `ledger_offset`: how many bytes of the session's cost-ledger file the hooks have ingested, always the end of a complete line (a file shorter than it, or with no line end just before it, is read again from 0); NULL until the first ingest. Bookkeeping, not a fact about the chat: ignore it in queries.
- No chat name is stored: the name lives in the transcript (`customTitle`, `aiTitle`; in an omp file the `title` of the first line), and the report topics show it.

## command_parts

One row per simple command inside a Bash call, written by the async hook that writes the call, and by a report run or `callmeter backfill` for what is left. Key `tool_use_id`, `seq`.

- `lang` (`sh`, `python`, …), `program`, `args` (JSON list). `files`: JSON list of `{action}\t{range}\t{exists 0|1|?}\t{path}` strings (exists: `0` missing at parse time, `1` present, `?` unknown, the stat failed for another cause), action one of `read-whole`, `read-range`, `search`, `write`, `exec`, `stat`, `unknown`.
- `conditional`: 1 when the part sits in an `if` branch, `case` arm or after `&&` / `||`. `parse_status`: `ok`, `error`, `unparsed`, `script-body` (a heredoc script, whose body is not stored), `python-unavailable`, `python-error`.
- A Bash call with no rows here was not yet parsed, has no `cwd`, or stored only `command_bytes`.

## faults

One row per failure to record or parse. Key `fault_id`. `ts` (milliseconds; whole seconds for rows ingested from `missed.log`), `session_id`, `tool_use_id`, `stage` (`payload`, `store`, `transcript`, `parse`, `binary`, `terminated`, `recovered`), `error` (the failure's own message, which may name a file path; a parse fault keeps only a label and byte count). `agent_id`, `op` (the operation, `hook.PostToolUse`), `outcome` (`failed`, `cut` or `lost`) and `cause` as in [run_counts](#run_counts-and-recording_loss); a NULL `outcome` is a run that went on with less, or a row from before the column existed. `terminated` and `binary` rows are events lost before they reached the store; count losses with `recording_loss` before claiming something did not happen, and read its 0 on a day before `run_counts` existed as not counted. A `recovered` row is a call, turn end or stop whose hook left nothing and that a transcript filled in. A row with `outcome` `lost` and `cause` `recovered` is a loss made good, whatever its `stage`: a `terminated` one was `cut` after its event was stored, and recovery read its transcripts again. A cost-ledger error (`stage = 'parse'`, an error beginning `cost ledger:`) is stored once per session and error text; a repeat of it is only logged.

## run_counts and recording_loss

`run_counts`: how every run of callmeter ended. One row per `hour` (Unix ms of its start), `op`, `outcome` (`done`, `refused`, `failed`, `cut`, `lost`) and `cause`; `n` runs, `ms_sum` and `ms_max` their time, `hold_ms_max` the longest one held the write lock, `first_ts`, `last_ts`. Sum `n`, never count rows. It begins with the release that added it.

`recording_loss`: a view over it, one row per UTC `day`: `runs` (hook runs; NULL on a day before runs were counted, unknown and not 0), `failed`, `cut`, `lost` (filled in from a transcript, no longer missing), `cause` (the most frequent one of the failed and cut), `chats_without_cost` (chats begun that day whose every request is pending), `last_ts`.

`missed_counters`, `ledger_files`, `ledger_calls` and `ledger_holds` are bookkeeping: ignore them.

## compactions

One row per context compaction. Key `entry_id` (the entry's `uuid`; `line#` and 16 hex digits of the line's SHA-256 when it has none). `session_id`, `agent_id`, `ts` (NULL: the entry's timestamp could not be read), `trigger`, `pre_tokens`, `post_tokens`, `cumulative_dropped_tokens` (Claude Code's running count), `duration_ms`. `source`: NULL for one the transcript records; `inferred` (`entry_id` `inferred:{request_id}`, no `trigger`) for a context that fell by half or more between two requests of one loop with none recorded: count those apart.

## session_costs

A forked chat's `cost_usd` still holds what its parent had spent when it was forked (the `cost` report takes it out where the parent's total then is known).

One row per session: Claude Code's latest cumulative cost snapshot. Key `session_id`. `ts`, `started`, `cost_usd`, `api_ms`, `api_no_retry_ms`, `tool_ms`, `wall_ms` (all running totals), `model_costs` (JSON `{model: usd}`; model names may carry a context suffix such as `[1m]` that `requests.model` lacks). An entry for a non-Claude model (a `gpt-` one) is Claude Code's own fallback rate applied to that model's tokens, not a price: measured about $0.59 per million context tokens for both gpt-6-sol and gpt-6-luna, whatever either costs. Never quote it as what a GPT model costs: the GPT part of a chat is `requests.cost_usd_micros` over its `gpt-` rows (a list-equivalent).

## stop_hooks and stop_hook_runs

`stop_hooks`: one row per Stop-hook summary of a turn, key `entry_id`: `session_id`, `agent_id`, `prompt_id`, `ts` (NULL, here and in `stop_hook_runs`: the entry's timestamp could not be read), `hook_count`, `hook_errors`. `stop_hook_runs`: one row per hook run in a summary, key `entry_id`, `seq`, joined to `stop_hooks` by `entry_id` (it has no `session_id`): `name` (derived from the command's program or script, `prompt#…` for a prompt hook, never the command text), `command_bytes`, `duration_ms` (NULL for an async hook: counted, never timed).

## turn_durations

One row per turn wall time Claude Code measured: a `turn_duration` line it wrote twice (same timestamp, `durationMs` and `messageCount`) is one row, though a store an earlier release wrote may hold both. Key `entry_id`. `session_id`, `agent_id`, `prompt_id`, `ts` (NULL: the entry's timestamp could not be read), `duration_ms`, `message_count`, `background_agents`. Join to prompts by `prompt_id`.

## meter_readings

One row per distinct usage-meter value an account's status line reported, written by `callmeter meter` in the seat's status line command, by omp's extension from the headers of each response, from the history omp keeps, or brought in by `callmeter import-readings`; a redraw repeating a value adds nothing. Key `reading_id`: `{account_uuid, else seat:{seat_dir}}|{meter}|{resets_at}|{used_percentage}`, then `|{session_id}` for a percentage below what the window had reached (a meter cleared early, or an idle chat), or `|h{hour}` for a reading that names no chat (an imported one).

- `ts`: when that value was first seen; `resets_at`: the meter window's reset, Unix ms (`five_hour` windows start 5 h before it, `seven_day*` and `weekly*` 7 days).
- `meter`: `five_hour`, `seven_day`, `seven_day_{model}` (that model alone), or a model-scoped limit as `{kind}:{model}` (`weekly_scoped:fable`). A ChatGPT account's window of another length is `{n}_hour` or `{n}_day`.
- `used_percentage`: 0–100 as Claude Code reported it.
- `account_uuid`, `organization_uuid`, `rate_limit_tier` (`default_claude_max_20x`, …): from the seat's `.claude.json`; never a name or email. A ChatGPT account's readings carry `chatgpt` or `chatgpt_{plan}` here, and that is what tells it from a Claude account. NULL account: a seat with no subscription sign-in.
- `seat_dir`, `host`, `session_id`: where the reading came from; the meter itself is the account's, whatever seat or chat read it.
- Dollars per 1 % of a meter = the account's `SUM(requests.cost_usd_micros)/1e6` from the window's start (`resets_at` minus its length) to a reading's `ts`, over that reading's `used_percentage`; the `meter` report topic does this, and `weekly-limit` over every machine.

## unhooked_requests, unhooked_files

Requests found in the transcripts of config homes the hooks do not cover, and in omp chats `callmeter omp ingest` never read, written by the `weekly-limit` report topic alone; in no other topic. `unhooked_requests`, key `request_id`: `session_id`, `ts`, `model`, the token columns of `requests`, `account_uuid`, `home_dir`, `api_request_id`, `engine` (`claude`, `omp`; NULL on a row from before the column), `cost_usd_micros` (omp's own price; NULL for a Claude Code request, whose price is not stored). A `request_id` that is also in `requests` is the same request, and so is a `source` `ledger` row of `requests` whose `request_id` is an `api_request_id` here: count it once in a sum over both. `unhooked_files`, key `path`: the transcripts read, with `ts` and `size`.

## omp chats

`sessions.engine` is `omp` for a chat of omp (Oh My Pi), `claude` for one of Claude Code. omp's chats fill the same tables with the same meanings: read from its session files by `callmeter omp ingest`, which its extension starts as a chat runs. What differs, table by table; a column not named here is filled as above. "Extension only" is what omp's file does not hold: NULL, or no row, for a chat read back later or run without the extension.

| Table | In an omp chat | Empty, and why |
| --- | --- | --- |
| `calls` | `tool` in Claude Code's names (`Bash`, `Read`, `Edit`, `Write`, `Grep`, `Glob`, `Agent`, `WebSearch`), `Eval` for a Python or JavaScript cell, any other tool under omp's own name (`wait`, `todo`, …). A call of several files or commits: the first here, the rest in `call_files` and `call_commits` | `permission_mode`: extension only, omp's approval mode in Claude Code's words (`yolo` is `bypassPermissions`, `write` is `acceptEdits`, `always-ask` is `default`), but `plan` is in the file |
| `requests` | `request_id` is the provider's response id, else `{session id}:{entry id}`; `prompt_id` `{session_id}:{entry id}`; `cost_source` `omp`; `account_uuid` the account that paid, a Claude or a ChatGPT one. `source` `ledger` with `cost_source` `omp` is a side call, its purpose in `query_source` (`job-caption`, `auto-thinking`, `title`, `recap`, …); it carries its `prompt_id` | `cache_creation_5m_tokens`, `cache_creation_1h_tokens`, `api_request_id`: only Anthropic's API gives them. `account_uuid` of a provider used with an API key, `prompt_id` of a side call before the first prompt. `unknowable`: the file always holds the usage. `stop_reason` is `aborted` or `error` where Claude Code has no word |
| `request_iterations` | one row per attempt the provider refused before the answer: `type` `provider_retry` | its token columns: such an attempt used none |
| `agents`, `agent_turns` | ids as above; an agent started by an agent is `{session_id}/{parent}/{parent}.{name}` | `stop_source`: a run cut off is closed by its file |
| `turns` | `background_tasks`: the jobs still running | `session_crons`, `stop_hook_active`: omp has no crons and no Stop hooks. `permission_mode` as in `calls` |
| `events` | `trigger` `cold_resume` too: omp cut the context as a chat was taken up with its cache gone. `reason` is `exit`, a signal's name (`sighup`), `crash`, `clear`, `new` or `fork`. `InstructionsLoaded` is a rule omp put in mid-turn (`load_reason` `rule_injected`, `file_path` the rule's name) | `PermissionRequest`, `PermissionDenied`, `Notification`: extension only. `InstructionsLoaded` for the files loaded at the start, and `task_id` (no task list events): omp writes neither down |
| `sessions` | `/clear` goes on in the same session: a `SessionEnd` and a `SessionStart` with `clear`, one row | `attended`: 1 or 0 from the extension; without it 1 when a person typed, else NULL. `ledger_offset`: omp has no cost ledger |
| `command_parts` | an `Eval` cell in Python has a `lang` `python` row, parsed as it was read, then one row per command line it ran, as a Bash call has; its code is not stored. The `python` row (`seq` 0, no `args`) is the cell itself, no command | the files the code of a cell in another language touches: no parser; its command lines have rows |
| `compactions` | `trigger` also `cold_resume`, `idle_timer`, `model_switch`; NULL when it cannot be told | `duration_ms` of a cut that called no model |
| `session_costs` | the sum of omp's own prices up to the last turn's end, side calls included | |
| `stop_hooks`, `stop_hook_runs` | | no row: omp has no Stop hooks |
| `meter_readings` | from response headers (extension) and from the hourly history omp keeps, so past weeks too | `session_id` on a reading from the history, `organization_uuid` on one from the headers, `rate_limit_tier` on a Claude account: omp gives none of them |

`omp_files` is bookkeeping, how far each session file was read: ignore it.

## Joins

| From | To | On |
| --- | --- | --- |
| `calls` | `requests` | `calls.request_id = requests.request_id` |
| `request_iterations`, `request_cache` | `requests` | `request_id` |
| `agents` | the Agent call that started it | `agents.parent_tool_use_id = calls.tool_use_id` (that call's `agent_id` is the parent agent, NULL for the main chat) |
| `requests`, `calls`, `events`, `turns`, `compactions`, `turn_durations` | `agents` | `agent_id` |
| any table with `session_id` | `sessions`, `session_costs` | `session_id` |
| `calls`, `requests`, `turns`, `events`, `turn_durations` | one user prompt | `prompt_id` |
| `command_parts`, `call_files`, `call_commits` | `calls` | `tool_use_id` |
| `stop_hook_runs` | `stop_hooks` | `entry_id` |
| `meter_readings` | `requests` | `requests.account_uuid = meter_readings.account_uuid` and `requests.ts` inside the meter's window |
| `agent_turns` | `events` | `start_event_id`, `stop_event_id` = `events.event_id` |
