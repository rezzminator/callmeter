// The extension under a made-up omp, with a stand-in binary that keeps what it was given.
import { afterEach, beforeEach, expect, test } from "bun:test";
import { existsSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";

const source = readFileSync(join(import.meta.dir, "callmeter.ts"), "utf8");
let dir: string;
let binary: string;

beforeEach(() => {
	dir = mkdtempSync(join(tmpdir(), "callmeter-ext-"));
	binary = join(dir, "callmeter");
	// Each ingest's input is a file of its own; the first fails where `fail` lies.
	writeFileSync(
		binary,
		`#!/bin/sh
if [ "$1" = report ]; then echo "store=$CALLMETER_HOME args=$*"; exit 0; fi
cat > "${dir}/part.$$"
if [ -e "${dir}/fail" ]; then rm "${dir}/fail"; mv "${dir}/part.$$" "${dir}/failed"; exit 1; fi
mv "${dir}/part.$$" "${dir}/in.$$"
`,
		{ mode: 0o755 },
	);
});
afterEach(() => rmSync(dir, { recursive: true, force: true }));

type Handler = (event: object, ctx: object) => Promise<void>;

/** Loads the extension as a fresh omp would, with `edit` made to its text. */
async function load(options: { file?: string; entries?: object[]; edit?: (text: string) => string } = {}) {
	delete (globalThis as Record<symbol, unknown>)[Symbol.for("callmeter.omp")];
	process.env.CALLMETER_BIN = binary;
	process.env.PLUGIN_LOG_DIR = dir;
	process.env.XDG_STATE_HOME = dir; // no installed callmeter is found
	const path = join(dir, "extension.ts");
	writeFileSync(path, options.edit?.(source) ?? source);
	const on: Record<string, Handler> = {};
	const commands: Record<string, (args: string, ctx: object) => Promise<void>> = {};
	const shown: string[] = [];
	const header = { type: "session", id: "chat", timestamp: new Date().toISOString() };
	const ctx = {
		mode: "tui",
		hasUI: true,
		cwd: dir,
		agent: { kind: "main", id: "Main" },
		model: { id: "model", provider: "anthropic" },
		sessionManager: { getSessionFile: () => options.file, getSessionId: () => "chat", getHeader: () => header, getEntries: () => [...(options.entries ?? [])] },
		modelRegistry: { authStorage: { oauth: { accounts: () => [{ credentialId: 1, accountId: "account" }] } } },
		getApprovalMode: () => "yolo",
		ui: { notify: (text: string) => shown.push(text) },
	};
	const { default: extension } = await import(path); // written just now, and read anew by each test
	extension({
		on: (name: string, handler: Handler) => (on[name] = handler),
		registerCommand: (name: string, command: { handler: (args: string, ctx: object) => Promise<void> }) => (commands[name] = command.handler),
		pi: { getAgentDir: () => dir },
		logger: { warn: (text: string) => shown.push(text) },
	});
	return { on, commands, ctx, shown };
}

/** What the ingests that succeeded were given, one list of lines each. */
const given = () =>
	Array.from(new Bun.Glob("in.*").scanSync(dir), name => readFileSync(join(dir, name), "utf8").trimEnd().split("\n").map(line => JSON.parse(line)));

async function until(done: () => boolean): Promise<void> {
	for (let i = 0; i < 500 && !done(); i++) await Bun.sleep(20);
	expect(done()).toBe(true);
}

test("a binary that disappears leaves omp's event loop running", async () => {
	const { on, ctx } = await load();
	rmSync(binary);
	await on.session_start({}, ctx);
	await on.message_end({}, ctx);
	await Bun.sleep(20); // never comes back when the extension spins
	await on.session_shutdown({}, ctx);
	expect(readFileSync(join(dir, "callmeter", "missed.log"), "utf8")).toMatch(/binary not run \(pid \d+\)\tchat\n/);
});

for (const [what, id] of [["an address", "demo@" + "example.test"], ["a token", "gh" + "p_inventedinvented"]]) {
	test(`a lost run is never named by ${what}`, async () => {
		const { on, ctx } = await load();
		rmSync(binary);
		const named = { ...ctx, sessionManager: { ...ctx.sessionManager, getSessionId: () => id } };
		await on.session_start({}, named);
		await on.session_shutdown({}, named);
		expect(readFileSync(join(dir, "callmeter", "missed.log"), "utf8")).toMatch(/^\d+\tomp\tbinary not run \(pid \d+\)\t\n$/);
	});
}

test("limits are a login's, with every window's header and nothing else", async () => {
	const { on, commands, ctx } = await load();
	const headers = {
		"Anthropic-RateLimit-Unified-7d_oi-Utilization": "0.4",
		"anthropic-ratelimit-unified-7d-utilization": "0.5",
		"x-codex-primary-used-percent": "7",
		"x-codex-turn-state": "opaque",
		"request-id": "r",
	};
	await on.after_provider_response({ status: 200, headers, credentialId: 1 }, ctx);
	await on.after_provider_response({ status: 200, headers, credentialId: 2 }, ctx); // a stored API key
	await on.after_provider_response({ status: 200, headers }, ctx); // a key of the environment
	await commands.callmeter("tokens", ctx);
	const limits = given().flat().filter(line => line.type === "limits");
	expect(limits).toHaveLength(1);
	expect(limits[0].account).toBe("account");
	expect(limits[0].headers).toEqual({
		"anthropic-ratelimit-unified-7d_oi-utilization": "0.4",
		"anthropic-ratelimit-unified-7d-utilization": "0.5",
		"x-codex-primary-used-percent": "7",
	});
});

test("report help does not read the open chat to start an ingest", async () => {
	const { commands, ctx, shown } = await load();
	const noChat = { ...ctx, sessionManager: { getSessionFile: () => { throw new Error("unexpected chat read"); } } };
	await commands.callmeter("cost --help", noChat);
	await commands["weekly-limit"]("-h", noChat);
	expect(shown.map(line => line.split("args=")[1])).toEqual(["report cost --help", "report weekly-limit -h"]);
});

test("a report reads the store the ingests write", async () => {
	const before = process.env.CALLMETER_HOME;
	delete process.env.CALLMETER_HOME;
	try {
		const edit = (text: string) => text.replace("INSTALLED_ENV: Record<string, string> = {}", 'INSTALLED_ENV: Record<string, string> = {"CALLMETER_HOME":"/installed"}');
		const { commands, ctx, shown } = await load({ edit });
		await commands["weekly-limit"]('--since 7d "a b"', ctx);
		expect(shown).toEqual(["store=/installed args=report weekly-limit --since 7d a b"]);
	} finally {
		if (before !== undefined) process.env.CALLMETER_HOME = before;
	}
});

test("a chat without a file is given whole, and again after an ingest that failed", async () => {
	const entries: object[] = [{ type: "message", id: "1" }];
	const { on, ctx } = await load({ entries, edit: text => text.replace("PACE_MS = 60_000", "PACE_MS = 200") });
	writeFileSync(join(dir, "fail"), "");
	await on.session_start({}, ctx);
	entries.push({ type: "message", id: "2" });
	await on.message_end({}, ctx);
	await until(() => existsSync(join(dir, "failed")));
	await until(() => given().length === 1);
	const [lines] = given();
	expect(lines.filter(line => line.type === "entry").map(line => line.entry.id)).toEqual(["chat", "1", "2"]);
	expect(lines.filter(line => line.type === "start")).toHaveLength(1);
	expect(readFileSync(join(dir, "failed"), "utf8")).toContain('"start"');
});

test("all that happens within the pace is one ingest", async () => {
	const { on, commands, ctx } = await load();
	await on.session_start({}, ctx);
	for (let i = 0; i < 50; i++) await on.auto_retry_start({ attempt: i, delayMs: 1 }, ctx);
	await commands.callmeter("tokens", ctx);
	expect(given().map(lines => lines.filter(line => line.type === "retry").length)).toEqual([50]);
});
