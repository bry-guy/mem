import { execFile, spawn } from "node:child_process";
import { existsSync } from "node:fs";
import { basename, dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { promisify } from "node:util";
import { StringEnum, Type } from "@earendil-works/pi-ai";
import type { ExtensionAPI, ExtensionContext } from "@earendil-works/pi-coding-agent";

const execFileAsync = promisify(execFile);

const PKG_ROOT = dirname(dirname(fileURLToPath(import.meta.url)));

function resolveMemBin(): string {
	if (process.env.MEM_BIN) return process.env.MEM_BIN;
	const localBin = join(PKG_ROOT, "bin", "mem");
	if (existsSync(localBin)) return localBin;
	return "mem";
}

async function runMem(
	args: string[],
	opts: { cwd?: string; signal?: AbortSignal; timeoutMs?: number; stdin?: string } = {},
): Promise<{ stdout: string; stderr: string }> {
	const bin = resolveMemBin();
	if (opts.stdin !== undefined) {
		return new Promise((resolve, reject) => {
			const child = spawn(bin, args, {
				cwd: opts.cwd,
				stdio: ["pipe", "pipe", "pipe"],
			});
			let stdout = "";
			let stderr = "";
			const timer = opts.timeoutMs
				? setTimeout(() => {
						child.kill("SIGKILL");
					}, opts.timeoutMs)
				: undefined;
			const onAbort = () => child.kill("SIGTERM");
			opts.signal?.addEventListener("abort", onAbort, { once: true });

			child.stdout.on("data", (d) => {
				stdout += String(d);
			});
			child.stderr.on("data", (d) => {
				stderr += String(d);
			});
			child.on("error", (err) => {
				if (timer) clearTimeout(timer);
				opts.signal?.removeEventListener("abort", onAbort);
				reject(err);
			});
			child.on("close", (code) => {
				if (timer) clearTimeout(timer);
				opts.signal?.removeEventListener("abort", onAbort);
				if (code === 0) resolve({ stdout, stderr });
				else reject(new Error(stderr.trim() || `mem exited with code ${code}`));
			});
			child.stdin.write(opts.stdin);
			child.stdin.end();
		});
	}
	return execFileAsync(bin, args, {
		cwd: opts.cwd,
		signal: opts.signal,
		timeout: opts.timeoutMs ?? 15_000,
		maxBuffer: 4 * 1024 * 1024,
	});
}

// spawnDetached runs script in sh without waiting on it, with $0 set to the mem binary and $1, $2… to args.
function spawnDetached(script: string, args: string[], cwd?: string): void {
	try {
		const child = spawn("/bin/sh", ["-c", script, resolveMemBin(), ...args], {
			cwd,
			detached: true,
			stdio: "ignore",
		});
		child.unref();
	} catch {
		// Async background sync must never interrupt the agent loop.
	}
}

function getSessionMeta(ctx: ExtensionContext): { sessionId?: string; sessionFile?: string; repo?: string } {
	const sm = ctx.sessionManager;
	const sessionId = typeof sm?.getSessionId === "function" ? sm.getSessionId() : undefined;
	const sessionFile = typeof sm?.getSessionFile === "function" ? sm.getSessionFile() : undefined;
	const repo = ctx.cwd ? basename(ctx.cwd) : undefined;
	return { sessionId, sessionFile, repo };
}

export default function (pi: ExtensionAPI) {
	pi.registerTool({
		name: "mem_brief",
		label: "mem brief",
		description:
			"Read the current Manifest briefing (Contract + Anchors) and key judgment turn coordinates for a session, or list recent active sessions.",
		promptSnippet: "Inspect current Manifest tip and key Ledger turn coordinates before hydrating raw turns",
		promptGuidelines: [
			"Use mem_brief before mem_show when coordinating or inspecting another session so context stays lean.",
		],
		parameters: Type.Object({
			session_id: Type.Optional(Type.String({ description: "Specific session ID to brief; omit to list active/recent sessions." })),
			repo: Type.Optional(Type.String({ description: "Optional repo filter." })),
			limit: Type.Optional(Type.Number({ description: "Max sessions to list (default 15)." })),
		}),
		async execute(_id, params, signal, _onUpdate, ctx) {
			const args = ["brief", "--json"];
			if (params.repo) args.push("--repo", params.repo);
			if (params.limit) args.push("--limit", String(params.limit));
			if (params.session_id) args.push(params.session_id);
			else args.push("--active");
			const { stdout } = await runMem(args, { cwd: ctx.cwd, signal });
			return { content: [{ type: "text", text: stdout.trim() }], details: {} };
		},
	});

	pi.registerTool({
		name: "mem_search",
		label: "mem search",
		description:
			"Search historical Ledger turns using hybrid FTS5 BM25 + file-path overlap + prose sqlite-vec RRF + judgment & supersession weighting.",
		promptSnippet: "Search prior decisions, redirects, risks, and file history across sessions",
		promptGuidelines: [
			"Use mem_search to look up prior architectural decisions, user redirects, or dead ends before proposing new designs.",
		],
		parameters: Type.Object({
			query: Type.String({ description: "Search query text." }),
			repo: Type.Optional(Type.String({ description: "Filter to one repository name." })),
			file: Type.Optional(Type.String({ description: "Boost/filter turns touching this file path substring." })),
			mode: Type.Optional(StringEnum(["fts", "fts+vec", "fts+vec+judge"] as const)),
			limit: Type.Optional(Type.Number({ description: "Maximum results (default 10)." })),
		}),
		async execute(_id, params, signal, _onUpdate, ctx) {
			const args = ["search", "--json"];
			if (params.repo) args.push("--repo", params.repo);
			if (params.file) args.push("--file", params.file);
			if (params.mode) args.push("--mode", params.mode);
			if (params.limit) args.push("--limit", String(params.limit));
			args.push(params.query);
			const { stdout } = await runMem(args, { cwd: ctx.cwd, signal });
			return { content: [{ type: "text", text: stdout.trim() }], details: {} };
		},
	});

	pi.registerTool({
		name: "mem_show",
		label: "mem show",
		description: "Hydrate a verbatim Ledger turn (and optional surrounding window). Logs hydration telemetry.",
		promptSnippet: "Hydrate one specific Ledger turn by turn_id when mem_brief/mem_search pointers are not enough",
		promptGuidelines: [
			"Call mem_show only on specific turn_ids returned by mem_brief or mem_search; avoid hydrating whole transcripts.",
		],
		parameters: Type.Object({
			turn_id: Type.String({ description: "Exact turn_id from mem_brief or mem_search." }),
			window: Type.Optional(Type.Number({ description: "Surrounding turns before and after (default 0)." })),
		}),
		async execute(_id, params, signal, _onUpdate, ctx) {
			const args = ["show", "--json"];
			if (params.window !== undefined) args.push("--window", String(params.window));
			args.push(params.turn_id);
			const { stdout } = await runMem(args, { cwd: ctx.cwd, signal });
			return { content: [{ type: "text", text: stdout.trim() }], details: {} };
		},
	});

	pi.registerTool({
		name: "mem_report",
		label: "mem report",
		description:
			"Publish a versioned Manifest revision (Contract & Architecture + auto-populated deterministic git Execution Anchors) at kickoff, done, park, or block.",
		promptSnippet: "Publish a terse versioned Manifest handoff at milestone/done/park/block boundaries",
		promptGuidelines: [
			"Call mem_report at task completion, park, or block with explicit scope, decisions, assumptions, evidence paths, and any dead ends.",
		],
		parameters: Type.Object({
			status: StringEnum(["DONE", "DONE_ASSUMPTIONS", "PARTIAL", "PARKED", "STOPPED", "NEEDS_YOU", "ACTIVE"] as const),
			goal: Type.String({ description: "Concise goal of this unit of work." }),
			summary: Type.Optional(Type.String({ description: "Terse outcome summary." })),
			scope_in: Type.Optional(Type.Array(Type.String())),
			scope_out: Type.Optional(Type.Array(Type.String())),
			interfaces: Type.Optional(Type.Array(Type.String({ description: "UI flows, APIs, or schemas affected." }))),
			arch_decisions: Type.Optional(Type.Array(Type.String())),
			assumptions: Type.Optional(Type.Array(Type.String())),
			evidence_paths: Type.Optional(Type.Array(Type.String({ description: "Screenshots, logs, benchmark paths, or test commands." }))),
			question: Type.Optional(Type.String({ description: "Specific question if status is NEEDS_YOU." })),
			key_symbols: Type.Optional(Type.Array(Type.String({ description: "Key symbols/entrypoints for downstream agents." }))),
			dead_ends: Type.Optional(Type.Array(Type.String({ description: "Approaches tried that failed." }))),
		}),
		async execute(_id, params, signal, _onUpdate, ctx) {
			const meta = getSessionMeta(ctx);
			const payload = {
				session_id: meta.sessionId ?? "",
				status: params.status,
				contract: {
					goal: params.goal,
					summary: params.summary ?? "",
					scope_in: params.scope_in ?? [],
					scope_out: params.scope_out ?? [],
					interfaces: params.interfaces ?? [],
					arch_decisions: params.arch_decisions ?? [],
					assumptions: params.assumptions ?? [],
					evidence_paths: params.evidence_paths ?? [],
					question: params.question ?? "",
				},
				anchors: {
					key_symbols: params.key_symbols ?? [],
					dead_ends: params.dead_ends ?? [],
				},
			};
			const { stdout } = await runMem(["report", "--stdin", "--cwd", ctx.cwd, "--json"], {
				cwd: ctx.cwd,
				signal,
				stdin: JSON.stringify(payload),
			});
			return { content: [{ type: "text", text: stdout.trim() }], details: {} };
		},
	});

	// When a run settles, ingest the session, then embed its new turns and, under MEM_AUTO_JUDGE=1, judge them: one
	// detached shell, so each step sees what the step before it wrote and the agent loop never waits.
	pi.on("agent_settled", async (_event, ctx) => {
		const meta = getSessionMeta(ctx);
		if (!meta.sessionFile || !existsSync(meta.sessionFile)) return;
		let script = '"$0" ingest --file "$1" --no-git';
		if (meta.sessionId) {
			script += '; "$0" embed --session "$2"';
			if (process.env.MEM_AUTO_JUDGE === "1") script += '; "$0" judge --session "$2"';
		}
		spawnDetached(script, [meta.sessionFile, meta.sessionId ?? ""], ctx.cwd);
	});

	// Phase 3 Auto-Radar: opt-in via MEM_RADAR=1, strictly non-blocking (250ms cap), silent below abstention threshold.
	pi.on("before_agent_start", async (event, ctx) => {
		if (process.env.MEM_RADAR !== "1") return;
		if (event.messageType !== "user" || !event.prompt || event.prompt.trim().length < 12) return;
		const meta = getSessionMeta(ctx);
		const args = ["radar"];
		if (meta.repo) args.push("--repo", meta.repo);
		args.push(event.prompt.slice(0, 400));
		try {
			const { stdout } = await runMem(args, { cwd: ctx.cwd, timeoutMs: 250 });
			const lines = stdout.trim();
			if (!lines) return;
			return {
				message: {
					customType: "mem-radar",
					content: `<mem_radar>\nRelevant prior Ledger pointers (use mem_show only if needed):\n${lines}\n</mem_radar>`,
					display: false,
				},
			};
		} catch {
			return;
		}
	});
}
