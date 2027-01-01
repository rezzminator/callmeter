// callmeter's recorder for omp (Oh My Pi) 19.9.0 and later. `callmeter omp install` writes it as
// {omp home}/extensions/callmeter.ts; edit the source in callmeter's repository
// (internal/omp/extension/callmeter.ts), never the copy.
//
// omp's session file is the record. This file only tells the callmeter binary that a session file
// moved, and passes on what that file does not hold: limit headers, approvals, starts, stops, the end.
// It registers no tool and no prompt text and sends no message, so nothing here reaches a model.
//
// An ingest starts with the first news and reads its input until that ends: when its time is up, or when omp is
// gone, however it went. Only then does it open the store and the session file, so what omp had said is never
// lost, and a busy chat costs one short run a minute. A chat without a file (--no-session) gives its entries too.
//
// omp runs a chat and its sub-agents in one process and loads this file once for each, so what they
// share lives on globalThis: one queue per chat, whose sub-agents' files lie in the folder beside its own.
import { type ChildProcess, execFile, spawn } from "node:child_process";
import { accessSync, appendFileSync, constants, existsSync, mkdirSync } from "node:fs";
import { readdir } from "node:fs/promises";
import { homedir } from "node:os";
import { basename, dirname, isAbsolute, join, resolve } from "node:path";

/** The callmeter settings `callmeter omp install` ran with, which omp's own environment may lack; one it has wins. */
const INSTALLED_ENV: Record<string, string> = {};

// The parts of omp's extension API used here. omp ships no types an installed file can import.
type Header = { id: string; timestamp?: string; parentSession?: string; forkTrigger?: string };
type Entry = { type: string; message?: object };
type Session = { getSessionFile(): string | undefined; getSessionId(): string; getHeader(): Header | null; getEntries(): Entry[] };
type Account = { credentialId?: number; accountId?: string };
type Ctx = {
	mode: string;
	hasUI: boolean;
	cwd: string;
	agent: { kind: "main" | "sub"; id: string };
	model?: { id: string; provider: string };
	sessionManager: Session;
	modelRegistry?: { authStorage?: { oauth?: { accounts?(provider: string): Account[] } } };
	getApprovalMode(): string | undefined;
	ui: { notify(text: string, type: "info" | "warning" | "error"): void };
};
type Events = {
	session_start: object;
	session_before_switch: object;
	session_before_branch: object;
	session_switch: { reason: string; previousSessionFile?: string };
	session_branch: { previousSessionFile?: string };
	session_clear: object;
	session_shutdown: { reason?: string };
	session_compact: object;
	session_tree: object;
	auto_compaction_end: object;
	message_end: object;
	tool_execution_start: object;
	tool_execution_end: object;
	turn_start: object;
	agent_end: { willContinue?: boolean; awaitingAsyncWork?: boolean };
	auto_retry_start: { attempt: number; delayMs: number; errorId?: number };
	after_provider_response: { status: number; headers: Record<string, string>; requestId?: string | null; credentialId?: number };
	tool_approval_requested: { toolCallId: string; toolName: string };
	tool_approval_resolved: { toolCallId: string; toolName: string; approved: boolean; by: string };
};
type Api = {
	on<E extends keyof Events>(event: E, handler: (event: Events[E], ctx: Ctx) => unknown): void;
	registerCommand(name: string, options: { description: string; handler(args: string, ctx: Ctx): Promise<void> }): void;
	logger: { warn(text: string): void };
	pi: { getAgentDir(): string; VERSION?: string };
};

/** The entries of a chat, or of a sub-agent, that keeps no file. */
type Held = {
	name: string | null;
	session: Session;
	header: Header;
	/** Its entries as they were when omp went on to another chat, which the session object is then about. */
	left?: Entry[];
};
/** One ingest: a process reading its input. */
type Run = {
	child: ChildProcess;
	/** The events it was given, for the next one should it fail. */
	events: string[];
	/** How many entries it was given, by Held. */
	given: Map<Held, number>;
	bytes: number;
	done: Promise<void>;
};
type Chat = {
	/** The main session file; absent under --no-session. */
	file?: string;
	session: string;
	held: Held[];
	/** Events no ingest has been given yet. */
	events: string[];
	/** The ingest whose input is open. */
	run?: Run;
	/** The ingest that has all its input and works; `run` waits for it. */
	working?: Run;
	/** The end of `run`'s input, or the next try after a failure. */
	timer?: NodeJS.Timeout;
	/** Failed ingests in a row, and the time before which no other is tried. */
	failures: number;
	notBefore: number;
	/** The size of the last ingest's input. */
	bytes: number;
	/** The approval mode last sent. */
	mode?: string;
	/** Set while omp runs no main agent in the chat: it moved to another one, or only a sub-agent's file is known. */
	left?: boolean;
	/** Set once omp closed the chat: the input stays open until omp is gone. */
	closed?: boolean;
};
/** `found` once a binary was there: with none from the start nobody asked for a record, and nothing is missed. */
type Shared = { chats: Map<string, Chat>; main?: Chat; binary?: Promise<string | undefined>; path?: string; found?: boolean; exitHook?: boolean };

const PACE_MS = 60_000; // from the first news to the ingest, one run for all that happens meanwhile
const PACE_BYTES = 4 << 20; // a chat without a file is given whole each time: past this size its pace slows in step
const PIECE_BYTES = 1 << 20; // of those entries written at once, so omp's screen never waits on a long chat
const CLOSED_MS = 30_000; // how long a closed chat's input waits for omp to be gone, where omp runs on
const REPORT_WAIT_MS = 5_000; // for this chat's own ingest before a report
const REPORT_TIMEOUT_MS = 600_000; // a first weekly-limit report reads every home the hooks do not cover
const LIMIT_HEADER = /^(anthropic-ratelimit-[a-z0-9_-]+|retry-after(-ms)?|x-codex-([a-z0-9_-]+-)?(percent|minutes|seconds|at|type|limit|limit-name|balance|unlimited|has-credits))$/;

const env: Record<string, string | undefined> = { ...INSTALLED_ENV, ...process.env };
const shared = ((globalThis as Record<symbol, unknown>)[Symbol.for("callmeter.omp")] ??= { chats: new Map() }) as Shared;

function missedLog(): string {
	return join(env.PLUGIN_LOG_DIR ? join(env.PLUGIN_LOG_DIR, "callmeter") : join(homedir(), ".local/state/callmeter/logs"), "missed.log");
}

/** What a line may name a chat by: an id, and none shaped as a key or token (`secret` in internal/pluginlog/redact.go). */
const ID = /^(?!.*\b(sk-|gh[pousr]_|xox[a-z]-|AKIA|eyJ)[\w.-]{8})[\w.-]+$/;

/** Leaves one line for the next callmeter run to count. */
function missed(reason: string, session: string): void {
	const log = missedLog();
	mkdirSync(dirname(log), { recursive: true, mode: 0o700 });
	appendFileSync(log, `${Math.floor(Date.now() / 1000)}\tomp\t${reason} (pid ${process.pid})\t${ID.test(session) ? session : ""}\n`, { mode: 0o600 });
}

// ── the binary ──────────────────────────────────────────────────────────────

function runnable(path: string): boolean {
	try {
		accessSync(path, constants.X_OK);
		return true;
	} catch {
		return false;
	}
}

function knowsOmp(path: string): Promise<boolean> {
	const { promise, resolve: done } = Promise.withResolvers<boolean>();
	execFile(path, ["help"], { env, timeout: 5_000 }, (error, stdout) => done(!error && /\bomp\b/.test(stdout)));
	return promise;
}

/** `$CALLMETER_BIN`, else the newest installed version that knows `omp`. */
async function findBinary(): Promise<string | undefined> {
	if (env.CALLMETER_BIN && runnable(env.CALLMETER_BIN)) return env.CALLMETER_BIN;
	const state = env.XDG_STATE_HOME && isAbsolute(env.XDG_STATE_HOME) ? env.XDG_STATE_HOME : join(homedir(), ".local/state");
	const bin = join(env.CALLMETER_HOME || join(state, "callmeter"), "bin");
	const versions = (await readdir(bin).catch(() => [] as string[])).filter(name => /^\d+\.\d+\.\d+(-[\w.]+)?$/.test(name));
	for (const version of versions.sort((a, b) => Bun.semver.order(b, a))) {
		const path = join(bin, version, "callmeter");
		if (runnable(path) && (await knowsOmp(path))) return path;
	}
	return undefined;
}

function binary(): Promise<string | undefined> {
	return (shared.binary ??= findBinary().then(path => {
		shared.path = path;
		shared.found ||= path !== undefined;
		return path;
	}));
}

/** The binary went away, as an update removes an old version: the next look starts anew. */
function forget(): void {
	shared.path = undefined;
	shared.binary = undefined;
}

// ── chats ───────────────────────────────────────────────────────────────────

/** The chat a session file belongs to: a sub-agent's file lies in `{chat's file without .jsonl}/`. */
function mainFile(file: string): string {
	for (let path = resolve(file); ; ) {
		const parent = `${dirname(path)}.jsonl`;
		if (!existsSync(parent)) return path;
		path = parent;
	}
}

function newChat(file: string | undefined, session: string): Chat {
	const chat: Chat = { file, session, held: [], events: [], failures: 0, notBefore: 0, bytes: 0, left: true };
	shared.chats.set(file ?? session, chat);
	return chat;
}

/** The chat an event is about, and the sub-agent's name in it. */
function place(ctx: Ctx): { chat: Chat; agent: string | null } {
	const own = ctx.sessionManager.getSessionFile();
	const file = own && (ctx.agent.kind === "sub" ? mainFile(own) : resolve(own));
	let agent = own && file !== resolve(own) ? basename(own, ".jsonl") : null;
	let chat: Chat | undefined;
	if (ctx.agent.kind === "sub" && !agent && shared.main && !shared.main.file) {
		// Under --no-session a sub-agent has a file in a temporary folder, with no chat's above it, or none.
		chat = shared.main;
		agent = own ? basename(own, ".jsonl") : ctx.agent.id;
	} else {
		const session = ctx.sessionManager.getSessionId();
		// A chat's file is named {time}_{session id}.jsonl.
		chat = shared.chats.get(file ?? session) ?? newChat(file, agent && file ? basename(file, ".jsonl").replace(/^.*_/, "") : session);
	}
	if (!chat.file && !chat.held.some(held => held.name === agent)) {
		const header = ctx.sessionManager.getHeader();
		if (header) chat.held.push({ name: agent, session: ctx.sessionManager, header });
	}
	return { chat, agent };
}

// ── the ingest ──────────────────────────────────────────────────────────────

function send(home: string, chat: Chat, agent: string | null, type: string, fields: object = {}): void {
	give(chat, JSON.stringify({ type, at: Date.now(), session: chat.session, agent, ...fields }));
	news(home, chat);
}

function give(chat: Chat, event: string): void {
	if (!chat.run) {
		chat.events.push(event);
		return;
	}
	chat.run.events.push(event);
	chat.run.child.stdin?.write(`${event}\n`);
}

/** Something happened in the chat: an ingest is to read it. */
function news(home: string, chat: Chat): void {
	if (chat.run) return giveEntries(chat);
	if (Date.now() < chat.notBefore) return;
	if (shared.path) return start(home, chat, shared.path);
	void binary().then(path => {
		if (path) return news(home, chat);
		if (!shared.found) {
			chat.events = [];
			return;
		}
		forget();
		retry(home, chat);
	});
}

function start(home: string, chat: Chat, path: string): void {
	const child = spawn(path, ["omp", "ingest", "--home", home, ...(chat.file ? [chat.file] : [])], {
		cwd: home, env, detached: true, stdio: ["pipe", "ignore", "ignore"],
	});
	child.on("error", () => {}); // an ingest that did not start has no pid, one that failed an exit code
	if (child.pid === undefined) {
		forget();
		return retry(home, chat);
	}
	const { promise: done, resolve: ended } = Promise.withResolvers<void>();
	const run: Run = { child, events: [], given: new Map(), bytes: 0, done };
	child.stdin?.on("error", () => {}); // a reader that is gone: its exit tells
	child.once("exit", code => {
		over(home, chat, run, code === 0);
		ended();
	});
	child.unref();
	(child.stdin as { unref?(): void } | null)?.unref?.();
	const events = chat.events;
	chat.events = [];
	chat.run = run;
	for (const event of events) give(chat, event);
	giveEntries(chat);
	wait(chat, pace(chat), () => finish(home, chat));
}

function pace(chat: Chat): number {
	return PACE_MS * Math.max(1, chat.bytes / PACE_BYTES) * 2 ** Math.min(chat.failures, 4);
}

function wait(chat: Chat, ms: number, then: () => void): void {
	clearTimeout(chat.timer);
	chat.timer = setTimeout(then, ms);
	chat.timer.unref();
}

/** Gives the open ingest the entries of a chat without a file that it has not got: a piece, or all of them. */
function giveEntries(chat: Chat, all = false): void {
	const run = chat.run;
	if (!run) return;
	const until = all ? Number.POSITIVE_INFINITY : run.bytes + PIECE_BYTES;
	for (const held of chat.held) {
		const entries = held.session.getHeader()?.id === held.header.id ? held.session.getEntries() : (held.left ?? []);
		let given = run.given.get(held);
		if (given === undefined) {
			giveEntry(run, held.name, held.header);
			given = 0;
		}
		while (given < entries.length && run.bytes < until) giveEntry(run, held.name, entries[given++]);
		run.given.set(held, given);
		if (given < entries.length) {
			setImmediate(() => chat.run === run && giveEntries(chat));
			return;
		}
	}
}

function giveEntry(run: Run, file: string | null, entry: Entry | Header): void {
	let line: string;
	try {
		line = JSON.stringify({ type: "entry", file, entry });
	} catch {
		// A tool's details can hold an object that does not serialize; omp's own file goes without it too.
		line = JSON.stringify({ type: "entry", file, entry: { ...entry, message: { ...(entry as Entry).message, details: undefined } } });
	}
	run.bytes += line.length;
	run.child.stdin?.write(`${line}\n`);
}

/** Ends the open ingest's input, which sets it to work, one at a time in a chat. */
function finish(home: string, chat: Chat): void {
	const run = chat.run;
	if (!run) return;
	// omp creates the file with the first answer; what is known before waits for it.
	if (chat.file && !chat.closed && !existsSync(chat.file)) return wait(chat, PACE_MS, () => finish(home, chat));
	if (chat.working) {
		void chat.working.done.then(() => finish(home, chat));
		return;
	}
	giveEntries(chat, true);
	clearTimeout(chat.timer);
	chat.run = undefined;
	chat.working = run;
	chat.bytes = run.bytes;
	run.child.stdin?.end();
}

function over(home: string, chat: Chat, run: Run, ok: boolean): void {
	if (chat.working === run) chat.working = undefined;
	if (chat.run === run) {
		chat.run = undefined;
		clearTimeout(chat.timer);
	}
	if (ok) {
		chat.failures = 0;
		if (chat.left && !chat.file && !chat.run) shared.chats.delete(chat.session);
		return;
	}
	// What a failed ingest was given goes to the next one, which takes a repeat as nothing new.
	for (const event of run.events) give(chat, event);
	retry(home, chat);
}

/** An ingest failed, or none could start: the next one waits longer each time. */
function retry(home: string, chat: Chat): void {
	if (Date.now() < chat.notBefore) return;
	chat.failures++;
	if (chat.run) return;
	chat.notBefore = Date.now() + pace(chat);
	wait(chat, pace(chat), () => news(home, chat));
}

/** Leaves the chat's last ingest with its input open: omp's end ends it, so what omp writes while it closes is in. */
async function close(home: string, chat: Chat): Promise<void> {
	if (!(await binary()) && shared.found) {
		forget();
		await binary();
	}
	chat.closed = true;
	chat.notBefore = 0;
	news(home, chat);
	if (chat.run) wait(chat, CLOSED_MS, () => finish(home, chat));
	else if (shared.found) missed("binary not run", chat.session);
}

// ── what the session file does not hold ─────────────────────────────────────

/** Why omp opened this chat, which `session_start` does not say. */
function startReason(header: Header | null): string {
	if (!header?.timestamp || Date.parse(header.timestamp) < performance.timeOrigin) return "resume";
	return header.parentSession && header.forkTrigger !== "linked" ? "fork" : "startup";
}

/** The login that signed a response; undefined for an API key, whose limits are no subscription's. */
function login(ctx: Ctx, provider: string, credential: number | undefined): Account | undefined {
	if (credential === undefined) return undefined; // a key of the environment or the settings has no row
	return ctx.modelRegistry?.authStorage?.oauth?.accounts?.(provider).find(entry => entry.credentialId === credential);
}

type Answer = { code: number; stdout: string; stderr: string };

/** Runs the binary with the settings the ingests run with, which omp's own `exec` cannot be given. */
function run(path: string, args: string[], cwd: string): Promise<Answer> {
	const { promise, resolve: done } = Promise.withResolvers<Answer>();
	execFile(path, args, { cwd, env, timeout: REPORT_TIMEOUT_MS, maxBuffer: 64 << 20 }, (error, stdout, stderr) =>
		done({ code: !error ? 0 : typeof error.code === "number" ? error.code : -1, stdout, stderr }));
	return promise;
}

/** `text` as a shell splits plain words and quotes. */
export function words(text: string): string[] {
	return Array.from(text.matchAll(/"([^"]*)"|'([^']*)'|(\S+)/g), match => match[1] ?? match[2] ?? match[3]);
}

function reportHelp(args: string[]): boolean {
	if (args[0] === "help") return true;
	for (let i = 0; i < args.length; i++) {
		if (args[i] === "--") break;
		if (/^--?h(elp)?$/.test(args[i])) return true;
		if (/^--?(since|project|agent-type|session|limit|view|op|from)$/.test(args[i])) i++;
	}
	return false;
}

export default function (pi: Api) {
	const home = pi.pi.getAgentDir();
	void binary();
	if (!shared.exitHook) {
		shared.exitHook = true;
		// The entries a chat without a file gained while omp closed.
		process.on("exit", () => {
			for (const chat of shared.chats.values()) giveEntries(chat, true);
		});
	}

	/** Handlers never throw into omp: a failure is a warning in its log and a line in callmeter's. */
	const on = <E extends keyof Events>(name: E, handler: (event: Events[E], ctx: Ctx) => unknown) =>
		pi.on(name, async (event, ctx) => {
			try {
				await handler(event, ctx);
			} catch (error) {
				pi.logger.warn(`callmeter: ${name}: ${error instanceof Error ? error.name : "failed"}`);
				try {
					missed("failed: omp-extension", ctx.sessionManager.getSessionId());
				} catch {
					// The log directory cannot be written either; omp's log has the warning.
				}
			}
		});

	const mode = (ctx: Ctx, chat: Chat) => {
		const now = ctx.getApprovalMode();
		if (!now || chat.mode === now) return;
		chat.mode = now;
		send(home, chat, null, "mode", { approval_mode: now });
	};
	const begin = (ctx: Ctx, chat: Chat, reason: string) => {
		shared.main = chat;
		chat.left = false;
		send(home, chat, null, "start", {
			reason, attended: ctx.hasUI, mode: ctx.mode, cwd: ctx.cwd, version: pi.pi.VERSION ?? null, model: ctx.model?.id ?? null,
		});
		mode(ctx, chat);
	};
	/** omp went from the chat of `previous` to the one `ctx` is in now. */
	const change = (ctx: Ctx, previous: string | undefined, reason: string) => {
		const before = previous ? shared.chats.get(resolve(previous)) : shared.main;
		const { chat } = place(ctx);
		if (chat === before) return begin(ctx, chat, "reload");
		if (before) {
			before.left = true;
			send(home, before, null, "end", { reason });
		}
		begin(ctx, chat, reason);
	};
	/** Keeps the entries of a chat without a file before omp leaves it. */
	const leave = (ctx: Ctx) => {
		const { chat } = place(ctx);
		for (const held of chat.held) if (held.session === ctx.sessionManager) held.left = held.session.getEntries();
	};

	on("session_start", (_event, ctx) => {
		const { chat } = place(ctx);
		if (ctx.agent.kind === "sub") return news(home, chat);
		if (chat.closed) {
			// This process closed the chat and opened it again.
			chat.closed = false;
			finish(home, chat);
			return begin(ctx, chat, "resume");
		}
		// An extension that starts in a chat already known was reloaded.
		begin(ctx, chat, shared.main === chat ? "reload" : startReason(ctx.sessionManager.getHeader()));
	});
	on("session_before_switch", (_event, ctx) => leave(ctx));
	on("session_before_branch", (_event, ctx) => leave(ctx));
	on("session_switch", (event, ctx) => change(ctx, event.previousSessionFile, event.reason));
	on("session_branch", (event, ctx) => change(ctx, event.previousSessionFile, "fork"));
	on("session_clear", (_event, ctx) => begin(ctx, place(ctx).chat, "clear"));
	on("session_shutdown", async (event, ctx) => {
		const { chat } = place(ctx);
		if (event.reason === "reload") return;
		if (ctx.agent.kind === "sub") return news(home, chat);
		send(home, chat, null, "end", { reason: "shutdown" });
		await close(home, chat);
		for (const other of shared.chats.values()) if (other.left && other.events.length > 0) await close(home, other);
	});

	for (const name of ["session_compact", "session_tree", "auto_compaction_end", "message_end", "tool_execution_start", "tool_execution_end"] as const) {
		on(name, (_event, ctx) => news(home, place(ctx).chat));
	}
	on("turn_start", (_event, ctx) => {
		if (ctx.agent.kind === "main") mode(ctx, place(ctx).chat);
	});
	on("agent_end", (event, ctx) => {
		const { chat } = place(ctx);
		if (ctx.agent.kind === "main" && ctx.hasUI && !event.willContinue && !event.awaitingAsyncWork) send(home, chat, null, "waiting");
		else news(home, chat);
	});
	on("auto_retry_start", (event, ctx) => {
		const { chat, agent } = place(ctx);
		send(home, chat, agent, "retry", { attempt: event.attempt, delay_ms: event.delayMs, error_id: event.errorId ?? null });
	});
	on("after_provider_response", (event, ctx) => {
		const headers = Object.fromEntries(
			Object.entries(event.headers).map(([name, value]) => [name.toLowerCase(), value]).filter(([name]) => LIMIT_HEADER.test(name)),
		);
		const provider = ctx.model?.provider;
		if (!provider || Object.keys(headers).length === 0) return;
		const account = login(ctx, provider, event.credentialId);
		if (!account) return;
		const { chat, agent } = place(ctx);
		send(home, chat, agent, "limits", {
			provider, account: account.accountId ?? null, credential: event.credentialId,
			model: ctx.model?.id, status: event.status, request: event.requestId ?? null, headers,
		});
	});
	on("tool_approval_requested", (event, ctx) => {
		const { chat, agent } = place(ctx);
		send(home, chat, agent, "approval", { state: "requested", tool: event.toolName, call: event.toolCallId, by: null });
	});
	on("tool_approval_resolved", (event, ctx) => {
		const { chat, agent } = place(ctx);
		send(home, chat, agent, "approval", { state: event.approved ? "allowed" : "denied", tool: event.toolName, call: event.toolCallId, by: event.by });
	});

	/** Runs a report and shows it as a notice on screen: no entry of the chat, so no part of what a model reads. */
	const report = (topic: string[]) => async (args: string, ctx: Ctx) => {
		const show = (text: string, type: "info" | "error") => {
			if (ctx.hasUI) ctx.ui.notify(text, type);
			else (type === "info" && ctx.mode !== "json" ? process.stdout : process.stderr).write(`${text}\n`);
		};
		const bin = await binary();
		if (!bin) return show("callmeter: no installed version of callmeter knows omp", "error");
		const argv = [...topic, ...words(args)];
		// A real report needs this chat up to date; help must not trigger an ingest.
		if (!reportHelp(argv)) {
			const chat = place(ctx).chat;
			const last = chat.run ?? chat.working;
			finish(home, chat);
			if (last) {
				const { promise, resolve } = Promise.withResolvers<void>();
				const timer = setTimeout(resolve, REPORT_WAIT_MS).unref();
				await Promise.race([last.done, promise]);
				clearTimeout(timer);
			}
		}
		const result = await run(bin, ["report", ...argv], ctx.cwd);
		if (result.code === 0) show(result.stdout.trimEnd(), "info");
		else show(result.stderr.trimEnd() || `callmeter report ended with ${result.code}`, "error");
	};
	pi.registerCommand("callmeter", { description: "Show a callmeter report: {topic} [flags]", handler: report([]) });
	pi.registerCommand("weekly-limit", { description: "Show what the weekly limits are worth in dollars: [HOST ...] [flags]", handler: report(["weekly-limit"]) });
}
