# callmeter — a Claude Code plugin recording every tool call, request, agent and turn into SQLite

Every hook of every live session on the host runs the binary cache: a bad binary deployed there loses events silently across every chat, and the store is the user's only record of them.

# Vocabulary

- plugin: what installs into Claude Code · `plugins/callmeter/`
- manifest: the plugin's version and author · `plugins/callmeter/.claude-plugin/plugin.json`
- hooks: every registered event runs the wrapper with `hook`, async · `plugins/callmeter/hooks/hooks.json`
- wrapper: the POSIX sh entry every hook and the report and weekly-limit skills run; resolves the binary as `$CALLMETER_BIN`, then the binary cache, then a checksum-verified download pinned in `plugins/callmeter/libexec/SHA256SUMS` · `plugins/callmeter/libexec/callmeter` · design `docs/design.md` § The wrapper
- binary: the Go program behind `callmeter {hook|meter|import-readings|install-ping|report|trace|classify|redact|reconcile|selfcheck|backfill|doctor|version|help}` · `cmd/callmeter/main.go`
- `CALLMETER_HOME`: the store's directory, `${XDG_STATE_HOME:-$HOME/.local/state}/callmeter` when unset; it places the store, settings and binary cache, never the logs · `internal/paths/paths.go`
- settings file: the one optional config: `retention_days` (absent keeps every row forever), `hosts`, `unhooked_roots` and `coverage_skip_folders`; `callmeter report` and `callmeter doctor` read it · `{CALLMETER_HOME}/config.json`, `internal/config/config.go` · design `docs/design.md` § Where the store lives
- option variable: `CALLMETER_{OPTION}`, a settings-file option in upper snake (`CALLMETER_RETENTION_DAYS`), read over `config.json` by `config.Resolve`, the single reader, which `callmeter report` and `callmeter doctor` call · `internal/config/config.go`
- binary cache: the installed binary per plugin version · `{CALLMETER_HOME}/bin/{version}/callmeter`
- `missed.log`: one line per run whose outcome could not be written to the store, the wrapper's lost hooks included, each announced first in `missed.count` beside it; counted on the binary's next run · `missed.log` in the plugin log directory, `$PLUGIN_LOG_DIR/callmeter`, else `~/.local/state/callmeter/logs`
- store: SQLite rows per tool call, request, agent, turn, event and command part · `{CALLMETER_HOME}/callmeter.db`, schema `internal/callmeter/store.go` · design `docs/design.md` § The store
- seat: one Claude Code config dir; every seat writes the one store, its rows told apart by `seat_dir` · design `docs/design.md` § Where the store lives
- `hookentry`: the `callmeter hook` handler, with the captured payload fixtures · `internal/hookentry/`
- cmdparse: the Bash command parser filling `command_parts` · `internal/callmeter/cmdparse/` · design `docs/design.md` § Parsing a command
- callclass: the call classifier behind `callmeter classify`, labelling a tool call `edit`, `test`, `git`, `housekeeping`, `search`, `read`, `capture`, `wait`, `spawn` or `other` from cmdparse's parts, plus the optional `--rules` file naming a project's wrappers, test programs and tool classes · `internal/callmeter/callclass/` · design `docs/design.md` § Classifying a call
- reports: `callmeter report {name}`, read by the report and weekly-limit skills · `internal/callmeter/report/`, `plugins/callmeter/skills/{report,weekly-limit}/SKILL.md` · design `docs/design.md` § Reports
- `testjail`: every test package's `TestMain` points `HOME`, `TMPDIR` and `CALLMETER_HOME` into temp dirs and clears `CALLMETER_COST_LEDGER_DIR` and `CALLMETER_COVERAGE_SKIP_FOLDERS` · `internal/testjail/testjail.go`
- cost ledger: per-call price files `{session_id}.jsonl` in `$CALLMETER_COST_LEDGER_DIR`, which another tool writes; unset means none; read as optional data by the settling hooks and `callmeter report` · `internal/callmeter/ledger.go`; `requests.api_request_id` links a row to transcripts
- price table: Anthropic's and OpenAI's published per-token rates, embedded; prices a request the cost ledger did not, and a price change is a new release · `internal/callmeter/pricing.go`
- e2e: real `claude -p` runs reading the store they wrote · `e2e/`
- sanitizer: the only writer of captured fixtures · `scripts/sanitize-capture.py`
- leak gate: the identifying-content scan over a private, untracked terms file · `scripts/leak-check.sh`
- version places: the manifest, the README badge and the `CHANGELOG.md` heading, kept in agreement · `scripts/release-check.sh`
- release: merging the `develop` -> `main` pull request tags `v{version}` on the merge commit and publishes the four binaries; no tag is pushed by hand · `.github/workflows/publish.yml`, `scripts/build-release.sh`
- testing manual: what a change owes in tests, and every run command · `docs/testing.md`

# Runtime

## Local

- One package: `go test ./internal/{pkg}/ -count=1`; one test: add `-run {Test}`
- Every test: `go test ./...`; full check: `make check`
- Lint: `go vet ./...`, and `"$(go env GOROOT)/bin/gofmt" -l .` printing nothing: the toolchain's own gofmt, since a `gofmt` on `PATH` from another Go formats differently.
- Leak gate: `scripts/leak-check.sh`; in a worktree, `LEAK_TERMS={checkout}/scripts/leak-terms.txt scripts/leak-check.sh`.
- Validate: `claude plugin validate --strict plugins/callmeter`
- Version places: `scripts/release-check.sh`
- Release check: `make release-check`, after `git fetch origin main`, runs every check the release pull request runs: `make check` (the leak gate last), `make release`; `make release` fails on `develop` between releases by design (undated heading, stale `SHA256SUMS`).
- e2e: `CALLMETER_E2E=1 go test ./e2e/... -count=1`; real Claude Code, costs tokens.
- Scratch: `/tmp/callmeter/{purpose}/`

## CI

- `.github/workflows/ci.yml` on every pull request to `main`, never on a push: `check` (gofmt, vet, the log guard, the alarm drill, tests, the plugin validate, the leak gate) on Linux and macOS and `release` (the version moved past main's, `scripts/release-check.sh --release`, non-empty CHANGELOG notes), each a `make` target, and `ci`, green only when every one succeeded; merging it runs `.github/workflows/publish.yml`: `publish` tags `v{version}` and publishes, then `verify` checks the published assets.

## Dev install

- Plugin copy: `~/.local/share/professor-dev/plugins/callmeter`, in the `professor` directory marketplace.
- Plugin cache: `~/.claude/plugins/cache/professor/callmeter/{version}`
- Binary cache: `~/.local/state/callmeter/bin/{version}/callmeter`
- Deploy order: the new version's binary into the binary cache first, then the plugin copy; a plugin version without its cached binary falls through to the download, which an unreleased version's `SHA256SUMS` rejects, and its hooks drop events.
- A binary fix deploys to every live hook by atomically replacing the cached binary: build beside it, then `mv -f` onto it.
- A `hooks.json` change also needs the plugin copy and the plugin cache refreshed, then `/reload-plugins`.
- Refresh the marketplace with `claude plugin marketplace update professor` exactly as written: a `CLAUDE_CONFIG_DIR` override pointing at `~/.claude` makes `claude` write `.claude.json` and `backups/` into the shared store.

# On demand

- Before writing Go under `cmd/callmeter/` or `internal/`: read `.claude/rules/logging.md`.
- Before adding or changing a hook, a subcommand, a report topic or the wrapper: read `.claude/rules/outcomes.md`.
- Before changing a report topic, a doctor check or a skill's recipe: read `.claude/rules/reading.md`.

# Rules

## Sacred ground

- **Standalone:** NEVER require any other tool: the plugin, binary, tests and gates run for anyone with Claude Code and nothing else installed; other tools read the store, callmeter never calls them, and data it takes from one is optional.
- **Privacy:** NEVER store prompt, message or file content; the store keeps only its `{name}_bytes` count. The one exception is `agents.verdict`: one word of a fixed list, read off the first or last line of a sub-agent's last message, never other text of it. A stored shell command loses its heredoc bodies, commit messages and text echoed into a file; key-shaped text is cut from every column and an email address from every one but a command's or a path's, which are otherwise stored as typed. Every write passes `storedText` (`internal/callmeter/door.go`), every log line `pluginlog.Fit`: the rules `redact --check` looks by, NEVER a second set.
- **Publication:** every commit on `develop` or a work branch is pushed at once, unasked; NEVER tag or release without the user's explicit ask in the current turn.
- **Nothing identifying** ships in a tracked file: no machine-absolute path (`/Users/…`, `/home/…`), no private term; the leak gate is the backstop.
- **The live store:** a probe or test NEVER opens `~/.local/state/callmeter/callmeter.db`; it reads a snapshot copy of the db and its `-wal`. `callmeter report` is the store's own writer: it fills the command-parse cache, its `weekly-limit` topic the `unhooked_*` tables instead.

## Git

- Git writes go through the `gitter` agent.
- Work lands on `develop`; `develop` is protected by the ruleset `develop keeps its history`: never force-push or delete it.
- `main` is protected by `main is release-only`: it moves only by merging the `develop` -> `main` pull request with a merge commit, after `ci` passes; never a direct push, never an admin override.
- Every pull request merged into `main` publishes: its version moves past main's, and a pre-release version (`-dev.N`) is bumped to the real release version in that pull request.
- Before opening it: `git fetch origin main`, then `make release-check` passes.
- After the merge, the `publish` job tags `v{version}` on the merge commit and creates the GitHub release; nobody pushes a tag by hand.

## Plugin

- `plugins/callmeter/` holds only what installs: manifest, icon, hooks, wrapper, doctor, checksums, skills, README and LICENSE; every other file lives outside it.
- A store change (a table, a column, a unit, a NULL meaning) updates `plugins/callmeter/skills/callmeter/schema.md` and any recipe in its `SKILL.md` that it touches, each recipe re-run against a snapshot.
- An option variable beats `config.json`, which beats the default; unset or blank is absent; it takes the option's own grammar (`retention_days`: one integer 0 to 36500, 0 keeps every row; `hosts`, `unhooked_roots`, `coverage_skip_folders`: a JSON array of strings, ssh names for the first, absolute directories for the others); a bad one is reported by its name (stderr and a `config-env-invalid` error row) and the default applies, while an untrusted `config.json` still stops the report.
- A new option adds its variable and its entry in the README Configuration tables' variable column.
- Text the model reads (the skills, report output, hook output) stays unbranded; Professor's credit lives only in the READMEs and the `author` and `keywords` of the manifest.
