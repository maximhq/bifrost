// Unit tests for logs-db.mjs. Run directly: `node --test logs-db.test.mjs`. The Postgres refresh is
// driven through a stub client that records its queries; the SQLite path opens a real temp file.
// CI and `make test-harness-runner-lib` run the Node pinned in .nvmrc, which has node:sqlite. On an
// older Node the SQLite fixture is written with better-sqlite3 when it is installed, the same
// fallback logs-db.mjs reads through, and the SQLite test is skipped with a reason when neither can load.
import assert from "node:assert";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { createRequire } from "node:module";
import { test } from "node:test";
import { openLogsDb, refreshPgViews } from "./logs-db.mjs";

// unusableAddon reports whether err means better-sqlite3 cannot run here: the package is not
// installed, its native addon was never built, or it was built for another Node ABI.
function unusableAddon(err) {
	if (err && (err.code === "MODULE_NOT_FOUND" || err.code === "ERR_DLOPEN_FAILED")) return true;
	return /Could not locate the bindings file|NODE_MODULE_VERSION|was compiled against a different Node\.js version/.test(String(err && err.message));
}

// sqliteWriter returns { Database, skip }: a constructor for a writable SQLite database
// (node:sqlite, else better-sqlite3, proven by opening and closing an in-memory database), or a
// skip reason when this Node can use neither. Any other error is thrown so the file fails.
async function sqliteWriter() {
	try {
		return { Database: (await import("node:sqlite")).DatabaseSync, skip: false };
	} catch (err) {
		if (err.code !== "ERR_UNKNOWN_BUILTIN_MODULE") throw err;
	}
	try {
		const Database = createRequire(import.meta.url)("better-sqlite3");
		new Database(":memory:").close();
		return { Database, skip: false };
	} catch (err) {
		if (!unusableAddon(err)) throw err;
		return {
			Database: null,
			skip: `node:sqlite is missing from Node ${process.version} and better-sqlite3 cannot load (${String(err.message).split("\n")[0]}); run the Node in .nvmrc (nvm use), or npm install / npm rebuild better-sqlite3 in tests/e2e/api`,
		};
	}
}

const { Database: SqliteDatabase, skip: sqliteSkip } = await sqliteWriter();

// stubClient answers the readiness query with ready[view] and records every statement it is sent.
function stubClient(ready) {
	const sent = [];
	return {
		sent,
		async query(sql, params = []) {
			sent.push(sql.trim().split(/\s+/).slice(0, 4).join(" "));
			if (/^SELECT EXISTS/.test(sql.trim())) return { rows: [{ ready: !!ready[params[0]] }] };
			return { rows: [] };
		},
	};
}

const refreshes = (client) => client.sent.filter((s) => s.startsWith("REFRESH"));

test("a view with a valid unique index is refreshed concurrently", async () => {
	const client = stubClient({ mv_filter_virtual_keys: true });
	await refreshPgViews(client, ["mv_filter_virtual_keys"]);
	assert.deepStrictEqual(refreshes(client), ["REFRESH MATERIALIZED VIEW CONCURRENTLY"]);
});

test("a view that does not exist, or has no valid unique index yet, is skipped without a refresh", async () => {
	const client = stubClient({});
	await refreshPgViews(client, ["mv_filter_virtual_keys"]);
	assert.strictEqual(client.sent.length, 1, "only the readiness check should run");
	assert.deepStrictEqual(refreshes(client), []);
});

test("only the ready views in a list are refreshed", async () => {
	const client = stubClient({ mv_ready: true });
	await refreshPgViews(client, ["mv_missing", "mv_ready", "mv_building"]);
	assert.strictEqual(refreshes(client).length, 1);
	assert.strictEqual(client.sent.length, 4, "three readiness checks and one refresh");
});

test("an invalid view name is rejected before any statement is sent", async () => {
	const client = stubClient({});
	await assert.rejects(refreshPgViews(client, ["mv_ok; DROP TABLE logs"]), /bad view name/);
	assert.deepStrictEqual(client.sent, []);
});

test("refreshViews is a no-op on a SQLite logs database", { skip: sqliteSkip }, async () => {
	const dir = mkdtempSync(join(tmpdir(), "logs-db-test-"));
	const saved = process.env.BIFROST_LOGS_DB_URL;
	try {
		const file = join(dir, "logs.db");
		const seed = new SqliteDatabase(file);
		seed.exec("CREATE TABLE logs (id TEXT PRIMARY KEY)");
		seed.close();
		process.env.BIFROST_LOGS_DB_URL = `sqlite://${file}`;
		const db = await openLogsDb();
		try {
			await db.refreshViews(["mv_filter_virtual_keys"]);
		} finally {
			await db.close();
		}
	} finally {
		if (saved === undefined) delete process.env.BIFROST_LOGS_DB_URL;
		else process.env.BIFROST_LOGS_DB_URL = saved;
		rmSync(dir, { recursive: true, force: true });
	}
});
