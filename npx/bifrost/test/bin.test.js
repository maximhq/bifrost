import assert from "node:assert/strict";
import { spawn, spawnSync } from "node:child_process";
import { chmodSync, existsSync, mkdirSync, mkdtempSync, readdirSync, readFileSync, realpathSync, rmSync, statSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { test } from "node:test";
import { fileURLToPath } from "node:url";

const here = dirname(fileURLToPath(import.meta.url));
const binJs = join(here, "..", "bin.js");
const preload = join(here, "mockfetch.cjs");
const MARKER = /BIFROST_TEST_BINARY_RAN/;
// What mockfetch.cjs serves as the release binary.
const GENUINE = "#!/bin/sh\necho BIFROST_TEST_BINARY_RAN\n";
const TAMPERED = "#!/bin/sh\necho BIFROST_TEST_TAMPERED_RAN\n";

// Throwaway paths, removed when the test process exits (t.after needs Node 18.13; engines allows 18.0).
const cleanup = [];
process.on("exit", () => {
	for (const path of cleanup) {
		rmSync(path, { recursive: true, force: true });
	}
});

// Runs bin.js against the mocked download server with a throwaway cache dir. seed, when given,
// is { version, contents }: a binary already in the cache for that version before the run.
function run(scenario, args = [], seed = null) {
	const cache = mkdtempSync(join(tmpdir(), "bifrost-npx-test-"));
	cleanup.push(cache);
	// bin.js picks its cache root per platform (see cacheDir); point every one of them at the
	// throwaway dir so a run never reads or writes the real user cache.
	const cacheEnv = { XDG_CACHE_HOME: cache, HOME: cache, LOCALAPPDATA: cache, USERPROFILE: cache };
	const cacheRoot = process.platform === "darwin" ? join(cache, "Library", "Caches") : cache;
	if (seed) {
		const dir = join(cacheRoot, "bifrost", seed.version, "bin");
		mkdirSync(dir, { recursive: true });
		// The modes a launcher left under a umask of 022: not writable by anyone else.
		for (const d of [join(cacheRoot, "bifrost"), join(cacheRoot, "bifrost", seed.version), dir]) {
			chmodSync(d, 0o755);
		}
		writeFileSync(join(dir, "bifrost-http-0"), seed.contents);
		chmodSync(join(dir, "bifrost-http-0"), 0o755);
		for (const [name, contents] of Object.entries(seed.extraFiles || {})) {
			writeFileSync(join(dir, name), contents);
		}
		scenario = { ...scenario, cachedPath: join(dir, "bifrost-http-0") };
	}
	const result = spawnSync(process.execPath, ["--require", preload, binJs, ...args], {
		encoding: "utf8",
		env: { ...process.env, ...cacheEnv, BIFROST_TEST_SCENARIO: JSON.stringify(scenario), BIFROST_TRANSPORT_VERSION: "" },
	});
	const cachedFiles = (version) => {
		const dir = join(cacheRoot, "bifrost", version, "bin");
		return existsSync(dir) ? readdirSync(dir) : [];
	};
	const cachedBinary = (version) => {
		const path = join(cacheRoot, "bifrost", version, "bin", "bifrost-http-0");
		return existsSync(path) ? readFileSync(path, "utf8") : null;
	};
	return { ...result, cachedFiles, cachedBinary };
}

const skip = process.platform === "win32" ? "the stub binary is a shell script" : false;

// Runs bin.js like run(), without blocking, so several launchers can download at once.
function runAsync(scenario, args = []) {
	const cache = mkdtempSync(join(tmpdir(), "bifrost-npx-test-"));
	cleanup.push(cache);
	const cacheEnv = { XDG_CACHE_HOME: cache, HOME: cache, LOCALAPPDATA: cache, USERPROFILE: cache };
	return new Promise((resolve) => {
		const child = spawn(process.execPath, ["--require", preload, binJs, ...args], {
			env: { ...process.env, ...cacheEnv, BIFROST_TEST_SCENARIO: JSON.stringify(scenario), BIFROST_TRANSPORT_VERSION: "" },
		});
		let output = "";
		child.stdout.on("data", (d) => (output += d));
		child.stderr.on("data", (d) => (output += d));
		child.on("close", (status) => resolve({ status, output }));
	});
}

// A binary the launcher has just downloaded is run once its file is closed, so a fresh
// download starts on the first try for every launcher, also while many run at once:
// the latest release with a checksum and a pinned older one without.
test("runs a freshly downloaded binary on the first try while many launchers download at once", { skip }, async () => {
	const runs = [];
	for (let i = 0; i < 16; i++) {
		runs.push(runAsync({ latest: "v2.4.0", checksum: "match" }));
		runs.push(runAsync({ checksum: "missing" }, ["--transport-version", "v2.3.2"]));
	}
	for (const r of await Promise.all(runs)) {
		assert.equal(r.status, 0, r.output);
		assert.match(r.output, MARKER);
	}
});

test("runs the binary when the checksum matches", { skip }, () => {
	const r = run({ latest: "v2.4.0", checksum: "match" });
	assert.equal(r.status, 0, r.stderr);
	assert.match(r.stdout, MARKER);
	assert.deepEqual(r.cachedFiles("v2.4.0"), ["bifrost-http-0"]);
});

test("refuses a binary whose checksum does not match", { skip }, () => {
	const r = run({ latest: "v2.4.0", checksum: "mismatch" });
	assert.equal(r.status, 1, r.stdout + r.stderr);
	assert.doesNotMatch(r.stdout, MARKER);
	assert.match(r.stderr, /Checksum verification failed/);
	assert.deepEqual(r.cachedFiles("v2.4.0"), [], "rejected download must not stay in the cache");
});

test("refuses a malformed checksum file", { skip }, () => {
	const r = run({ latest: "v2.4.0", checksum: "malformed" });
	assert.equal(r.status, 1, r.stdout + r.stderr);
	assert.doesNotMatch(r.stdout, MARKER);
	assert.match(r.stderr, /Could not parse checksum file/);
});

test("refuses a missing checksum for a release that must have one", { skip }, () => {
	for (const version of ["v2.4.0", "v2.3.3", "v2.3.3-prerelease1"]) {
		const r = run({ checksum: "missing" }, ["--transport-version", version]);
		assert.equal(r.status, 1, `${version}: ${r.stdout}${r.stderr}`);
		assert.doesNotMatch(r.stdout, MARKER, version);
		assert.match(r.stderr, /Checksum file not available/, version);
		assert.deepEqual(r.cachedFiles(version), [], version);
	}
});

test("refuses a missing checksum when the latest version cannot be resolved", { skip }, () => {
	const r = run({ checksum: "missing" });
	assert.equal(r.status, 1, r.stdout + r.stderr);
	assert.doesNotMatch(r.stdout, MARKER);
	assert.match(r.stderr, /Checksum file not available/);
});

test("refuses a missing checksum when latest resolves to a release older than the checksum cutoff", { skip }, () => {
	// Only a version the user pinned may skip verification; a resolver answer is not a pin.
	const r = run({ latest: "v2.3.2", checksum: "missing" });
	assert.equal(r.status, 1, r.stdout + r.stderr);
	assert.doesNotMatch(r.stdout, MARKER);
	assert.match(r.stderr, /Checksum file not available/);
	assert.deepEqual(r.cachedFiles("v2.3.2"), []);
});

test("ignores a latest version that is not a release tag", { skip }, () => {
	// The resolved tag becomes a cache path segment, so one that climbs out of the cache is not used.
	const escape = `bifrost-npx-escape-${process.pid}-${Date.now()}`;
	cleanup.push(join(tmpdir(), escape));
	const r = run({ latest: `../../${escape}`, checksum: "match" });
	assert.equal(r.status, 0, r.stderr);
	assert.match(r.stdout, MARKER);
	assert.equal(existsSync(join(tmpdir(), escape)), false, "the download escaped the cache directory");
});

test("runs older releases published without a checksum, with a warning", { skip }, () => {
	const r = run({ checksum: "missing" }, ["--transport-version", "v2.3.2"]);
	assert.equal(r.status, 0, r.stderr);
	assert.match(r.stdout, MARKER);
	assert.match(r.stderr, /published without a checksum file/);
});

test("runs a cached binary that still matches its published checksum", { skip }, () => {
	const r = run({ latest: "v2.4.0", checksum: "match" }, [], { version: "v2.4.0", contents: GENUINE });
	assert.equal(r.status, 0, r.stderr);
	assert.match(r.stdout, MARKER);
	assert.doesNotMatch(r.stdout, /Downloaded binary/, "a verified cache hit must not download again");
});

test("replaces a cached binary that does not match its published checksum", { skip }, () => {
	// Covers binaries cached by launcher versions that did not verify downloads.
	const r = run({ latest: "v2.4.0", checksum: "match" }, [], { version: "v2.4.0", contents: TAMPERED });
	assert.equal(r.status, 0, r.stderr);
	assert.doesNotMatch(r.stdout, /BIFROST_TEST_TAMPERED_RAN/, "the unverified cached binary ran");
	assert.match(r.stdout, MARKER);
	assert.equal(r.cachedBinary("v2.4.0"), GENUINE);
});

test("refuses a cached binary when the published checksum does not match the release either", { skip }, () => {
	const r = run({ latest: "v2.4.0", checksum: "mismatch" }, [], { version: "v2.4.0", contents: GENUINE });
	assert.equal(r.status, 1, r.stdout + r.stderr);
	assert.doesNotMatch(r.stdout, MARKER);
	assert.match(r.stderr, /Checksum verification failed/);
	assert.deepEqual(r.cachedFiles("v2.4.0"), []);
});

test("refuses a cached binary when latest resolves to a release older than the checksum cutoff", { skip }, () => {
	const r = run({ latest: "v2.3.2", checksum: "missing" }, [], { version: "v2.3.2", contents: GENUINE });
	assert.equal(r.status, 1, r.stdout + r.stderr);
	assert.doesNotMatch(r.stdout, MARKER);
	assert.match(r.stderr, /Checksum file not available/);
	assert.equal(r.cachedBinary("v2.3.2"), GENUINE, "an unchecked cached binary is kept, not deleted");
});

test("runs a cached pinned older release published without a checksum, with a warning", { skip }, () => {
	const r = run({ checksum: "missing" }, ["--transport-version", "v2.3.2"], { version: "v2.3.2", contents: GENUINE });
	assert.equal(r.status, 0, r.stderr);
	assert.match(r.stdout, MARKER);
	assert.match(r.stderr, /published without a checksum file/);
});

test("keeps a cached binary without running it when its checksum cannot be checked", { skip }, () => {
	// The binary was never compared, so it is not deleted; it runs once its checksum can be verified.
	for (const [checksum, reason] of [
		["unreachable", /Could not fetch checksum file/],
		["unavailable", /Checksum file not available \(503\)/],
		["malformed", /Could not parse checksum file/],
		["body-error", /Could not read checksum file: socket hang up/],
	]) {
		const r = run({ latest: "v2.4.0", checksum }, [], { version: "v2.4.0", contents: GENUINE });
		assert.equal(r.status, 1, `${checksum}: ${r.stdout}${r.stderr}`);
		assert.doesNotMatch(r.stdout, MARKER, checksum);
		assert.match(r.stderr, reason, checksum);
		assert.match(r.stderr, /cached binary was kept/, checksum);
		assert.doesNotMatch(r.stdout, /Downloaded binary/, checksum);
		assert.equal(r.cachedBinary("v2.4.0"), GENUINE, checksum);
	}
});

test("downloads again when another launcher removes the cached binary during the check", { skip }, () => {
	// before-read: gone before it is hashed; after-read: hashed, then gone before this launcher removes it.
	for (const removeCached of ["before-read", "after-read"]) {
		const r = run({ latest: "v2.4.0", checksum: "match", removeCached }, [], { version: "v2.4.0", contents: TAMPERED });
		assert.equal(r.status, 0, `${removeCached}: ${r.stdout}${r.stderr}`);
		assert.doesNotMatch(r.stdout, /BIFROST_TEST_TAMPERED_RAN/, removeCached);
		assert.match(r.stdout, MARKER, removeCached);
		assert.equal(r.cachedBinary("v2.4.0"), GENUINE, removeCached);
	}
});

test("removes downloads abandoned by launchers that are gone, not ones still running", { skip }, () => {
	// A finished child's pid is a launcher that was interrupted mid-download; this process stands in
	// for a concurrent launcher whose download is still in progress.
	const deadPid = spawnSync(process.execPath, ["-e", ""]).pid;
	const abandoned = `bifrost-http-0.download-${deadPid}-1`;
	const inProgress = `bifrost-http-0.download-${process.pid}-1`;
	const r = run({ latest: "v2.4.0", checksum: "match" }, [], {
		version: "v2.4.0",
		contents: GENUINE,
		extraFiles: { [abandoned]: "partial", [inProgress]: "partial" },
	});
	assert.equal(r.status, 0, r.stderr);
	assert.match(r.stdout, MARKER);
	assert.deepEqual(r.cachedFiles("v2.4.0").sort(), ["bifrost-http-0", inProgress].sort());
});


// The binary the mocked server serves when the scenario sets echoPath; it also prints its own path.
const GENUINE_ECHO = '#!/bin/sh\necho BIFROST_TEST_BINARY_RAN\necho "BIFROST_TEST_RAN_FROM=$0"\n';

// Runs bin.js like run(), but lets prepare(cacheRoot, env) lay out the cache by hand and returns
// where the binary was started from. env may be extended (for example with TMPDIR).
function runPrepared(scenario, args, prepare) {
	const cache = mkdtempSync(join(tmpdir(), "bifrost-npx-test-"));
	cleanup.push(cache);
	const env = { XDG_CACHE_HOME: cache, HOME: cache, LOCALAPPDATA: cache, USERPROFILE: cache };
	const cacheRoot = process.platform === "darwin" ? join(cache, "Library", "Caches") : cache;
	mkdirSync(cacheRoot, { recursive: true });
	const extra = prepare ? prepare(cacheRoot, env) || {} : {};
	const result = spawnSync(process.execPath, ["--require", preload, binJs, ...args], {
		encoding: "utf8",
		env: {
			...process.env,
			...env,
			BIFROST_TEST_SCENARIO: JSON.stringify({ echoPath: true, ...scenario, ...extra }),
			BIFROST_TRANSPORT_VERSION: "",
		},
	});
	const ran = /BIFROST_TEST_RAN_FROM=(.*)/.exec(result.stdout || "");
	return { ...result, cacheRoot, ranFrom: ran ? ran[1].trim() : null };
}

// seedVersion writes a cached binary for version under root with the given modes.
function seedVersion(root, version, contents, { dirMode = 0o700, fileMode = 0o700 } = {}) {
	const dir = join(root, "bifrost", version, "bin");
	mkdirSync(dir, { recursive: true });
	const path = join(dir, "bifrost-http-0");
	writeFileSync(path, contents);
	chmodSync(path, fileMode);
	for (const d of [join(root, "bifrost"), join(root, "bifrost", version), dir]) {
		chmodSync(d, dirMode);
	}
	return path;
}

const mode = (path) => (statSync(path).mode & 0o777).toString(8);
const posixOnly = process.platform === "win32" ? "POSIX ownership and modes do not apply on Windows" : false;

test("creates the cache directories private to the caller", { skip: posixOnly }, () => {
	const r = runPrepared({ latest: "v2.4.0", checksum: "match" }, []);
	assert.equal(r.status, 0, r.stderr);
	for (const d of [join(r.cacheRoot, "bifrost"), join(r.cacheRoot, "bifrost", "v2.4.0"), join(r.cacheRoot, "bifrost", "v2.4.0", "bin")]) {
		assert.equal(mode(d), "700", d);
	}
});

test("tightens an older 0755 cache owned by the caller and still reuses it", { skip: posixOnly }, () => {
	const r = runPrepared({ latest: "v2.4.0", checksum: "match" }, [], (root) => {
		seedVersion(root, "v2.4.0", GENUINE_ECHO, { dirMode: 0o755, fileMode: 0o755 });
	});
	assert.equal(r.status, 0, r.stderr);
	assert.doesNotMatch(r.stdout, /Downloaded binary/, "a trusted cache hit must not download again");
	for (const d of [join(r.cacheRoot, "bifrost"), join(r.cacheRoot, "bifrost", "v2.4.0"), join(r.cacheRoot, "bifrost", "v2.4.0", "bin")]) {
		assert.equal(mode(d), "700", d);
	}
});

test("does not run from a cache directory others can write to", { skip: posixOnly }, () => {
	let cached;
	const r = runPrepared({ latest: "v2.4.0", checksum: "match" }, [], (root) => {
		cached = seedVersion(root, "v2.4.0", GENUINE_ECHO, { dirMode: 0o777 });
	});
	assert.equal(r.status, 0, r.stdout + r.stderr);
	assert.match(r.stdout, MARKER);
	assert.ok(r.ranFrom, r.stdout);
	assert.notEqual(r.ranFrom, cached, "ran the binary from a group/world-writable cache");
	assert.ok(!r.ranFrom.startsWith(r.cacheRoot), `ran from inside the untrusted cache: ${r.ranFrom}`);
});

test("does not run a cached binary others can write to", { skip: posixOnly }, () => {
	let cached;
	const r = runPrepared({ latest: "v2.4.0", checksum: "match" }, [], (root) => {
		cached = seedVersion(root, "v2.4.0", GENUINE_ECHO, { fileMode: 0o777 });
	});
	assert.equal(r.status, 0, r.stdout + r.stderr);
	assert.match(r.stdout, MARKER);
	assert.notEqual(r.ranFrom, cached, "ran a group/world-writable cached binary");
});

test("does not follow a symlinked directory inside the cache", { skip: posixOnly }, () => {
	const elsewhere = mkdtempSync(join(tmpdir(), "bifrost-npx-elsewhere-"));
	cleanup.push(elsewhere);
	const r = runPrepared({ latest: "v2.4.0", checksum: "match" }, [], (root) => {
		mkdirSync(join(elsewhere, "bin"), { mode: 0o700 });
		writeFileSync(join(elsewhere, "bin", "bifrost-http-0"), GENUINE_ECHO, { mode: 0o700 });
		mkdirSync(join(root, "bifrost"), { mode: 0o700 });
		symlinkSync(elsewhere, join(root, "bifrost", "v2.4.0"));
	});
	assert.equal(r.status, 0, r.stdout + r.stderr);
	assert.match(r.stdout, MARKER);
	assert.ok(r.ranFrom, r.stdout);
	// A private temporary directory is removed when the launcher exits; a path through the
	// symlink would still exist.
	const ran = existsSync(r.ranFrom) ? realpathSync(r.ranFrom) : r.ranFrom;
	assert.ok(!ran.startsWith(realpathSync(elsewhere)), `ran through a symlinked cache dir: ${r.ranFrom}`);
	assert.ok(!r.ranFrom.startsWith(r.cacheRoot), `ran from inside the cache: ${r.ranFrom}`);
});

test("always downloads a pinned release that has no checksum instead of running the cached copy", { skip: posixOnly }, () => {
	let cached;
	const r = runPrepared({ checksum: "missing" }, ["--transport-version", "v2.3.2"], (root) => {
		cached = seedVersion(root, "v2.3.2", TAMPERED);
	});
	assert.equal(r.status, 0, r.stdout + r.stderr);
	assert.doesNotMatch(r.stdout, /BIFROST_TEST_TAMPERED_RAN/, "an unverifiable cached binary ran");
	assert.match(r.stdout, MARKER);
	assert.notEqual(r.ranFrom, cached);
});

// A writable tmpfs mounted noexec, when the machine has one; the check is skipped otherwise.
function noexecDir() {
	if (process.platform !== "linux") return null;
	let mounts = "";
	try {
		mounts = readFileSync("/proc/mounts", "utf8");
	} catch {
		return null;
	}
	for (const line of mounts.split("\n")) {
		const [, mountPoint, fsType, options] = line.split(" ");
		if (fsType !== "tmpfs" || !options || !options.split(",").includes("noexec")) continue;
		try {
			const dir = mkdtempSync(join(mountPoint, "bifrost-npx-noexec-"));
			cleanup.push(dir);
			return dir;
		} catch {
			// not writable by this user
		}
	}
	return null;
}

const noexec = noexecDir();

test("names TMPDIR when the private download directory cannot execute", { skip: posixOnly || (!noexec && "no writable noexec tmpfs") }, () => {
	const r = runPrepared({ latest: "v2.4.0", checksum: "match" }, [], (root, env) => {
		seedVersion(root, "v2.4.0", GENUINE_ECHO, { dirMode: 0o777 });
		env.TMPDIR = noexec;
	});
	assert.notEqual(r.status, 0, r.stdout + r.stderr);
	assert.match(r.stderr, /TMPDIR/);
});

test("names TMPDIR when an unresolved latest is downloaded to a noexec temp dir", { skip: posixOnly || (!noexec && "no writable noexec tmpfs") }, () => {
	const r = runPrepared({ checksum: "match" }, [], (root, env) => {
		env.TMPDIR = noexec;
	});
	assert.notEqual(r.status, 0, r.stdout + r.stderr);
	assert.match(r.stderr, /TMPDIR/);
});

// Regression: a cache the caller owns and nobody else can write is still reused in place.
test("reuses a trusted cache in place without downloading", { skip: posixOnly }, () => {
	let cached;
	const r = runPrepared({ latest: "v2.4.0", checksum: "match" }, [], (root) => {
		cached = seedVersion(root, "v2.4.0", GENUINE_ECHO);
	});
	assert.equal(r.status, 0, r.stderr);
	assert.equal(r.ranFrom, cached);
	assert.doesNotMatch(r.stdout, /Downloaded binary/);
});

// The cache base belongs to whoever can rename entries in it: a base others can write
// to, without the sticky bit, lets them swap the cache tree after the checks.
test("does not use a cache under a base others can write to", { skip: posixOnly }, () => {
	let cached;
	const r = runPrepared({ latest: "v2.4.0", checksum: "match" }, [], (root) => {
		cached = seedVersion(root, "v2.4.0", GENUINE_ECHO);
		chmodSync(root, 0o777);
	});
	assert.equal(r.status, 0, r.stdout + r.stderr);
	assert.match(r.stdout, MARKER);
	assert.notEqual(r.ranFrom, cached, "ran from a cache whose base others can write to");
	assert.ok(r.ranFrom && !r.ranFrom.startsWith(r.cacheRoot), `ran from inside the cache: ${r.ranFrom}`);
});

// A sticky shared directory refuses to let others rename the caller's entries.
test("uses a cache under a sticky base when the entries below are the caller's", { skip: posixOnly }, () => {
	let cached;
	const r = runPrepared({ latest: "v2.4.0", checksum: "match" }, [], (root) => {
		cached = seedVersion(root, "v2.4.0", GENUINE_ECHO);
		chmodSync(root, 0o1777);
	});
	assert.equal(r.status, 0, r.stdout + r.stderr);
	assert.equal(r.ranFrom, cached);
});

// A cache directory others could write to may already hold their entries; it is not reused.
test("bypasses a group-writable cache directory instead of tightening it", { skip: posixOnly }, () => {
	let cached;
	const r = runPrepared({ latest: "v2.4.0", checksum: "match" }, [], (root) => {
		cached = seedVersion(root, "v2.4.0", GENUINE_ECHO, { dirMode: 0o775 });
	});
	assert.equal(r.status, 0, r.stdout + r.stderr);
	assert.match(r.stdout, MARKER);
	assert.notEqual(r.ranFrom, cached, "ran from a group-writable cache");
	assert.equal(mode(join(r.cacheRoot, "bifrost")), "775", "the group-writable directory was changed");
});

// A cache base reached through a symlink the caller owns is resolved once and checked
// where it really is.
test("uses a cache base reached through a symlink the caller owns", { skip: posixOnly }, () => {
	const real = mkdtempSync(join(tmpdir(), "bifrost-npx-real-"));
	cleanup.push(real);
	let cached;
	const r = runPrepared({ latest: "v2.4.0", checksum: "match" }, [], (root, env) => {
		cached = seedVersion(real, "v2.4.0", GENUINE_ECHO);
		const link = join(root, "cache-link");
		symlinkSync(real, link);
		env.XDG_CACHE_HOME = link;
		if (process.platform === "darwin") return null;
	});
	if (process.platform === "darwin") return;
	assert.equal(r.status, 0, r.stdout + r.stderr);
	assert.equal(r.ranFrom && realpathSync(r.ranFrom), realpathSync(cached));
});

// The private download directory goes away however the launcher ends, a signal included.
for (const signal of ["SIGTERM", "SIGINT", "SIGHUP"]) test(`removes the private download directory when the launcher gets ${signal}`, { skip: posixOnly }, async () => {
	const cache = mkdtempSync(join(tmpdir(), "bifrost-npx-test-"));
	cleanup.push(cache);
	const tmp = mkdtempSync(join(tmpdir(), "bifrost-npx-tmp-"));
	cleanup.push(tmp);
	const child = spawn(process.execPath, ["--require", preload, binJs], {
		env: {
			...process.env,
			XDG_CACHE_HOME: cache,
			HOME: cache,
			TMPDIR: tmp,
			BIFROST_TRANSPORT_VERSION: "",
			// No resolvable latest: the binary is downloaded into a private temporary directory.
			BIFROST_TEST_SCENARIO: JSON.stringify({ checksum: "match", echoPath: true, sleep: 30 }),
		},
		stdio: ["ignore", "pipe", "pipe"],
	});
	let out = "";
	child.stdout.on("data", (d) => (out += d));
	child.stderr.on("data", (d) => (out += d));
	const deadline = Date.now() + 15000;
	while (!/BIFROST_TEST_RAN_FROM=/.test(out) && Date.now() < deadline) {
		await new Promise((resolve) => setTimeout(resolve, 50));
	}
	assert.match(out, /BIFROST_TEST_RAN_FROM=/, "the binary never started");
	assert.notDeepEqual(readdirSync(tmp), [], "no private download directory was made");
	const closed = new Promise((resolve) => child.once("close", resolve));
	child.kill(signal);
	const timer = setTimeout(() => child.kill("SIGKILL"), 10000);
	await closed;
	clearTimeout(timer);
	assert.deepEqual(readdirSync(tmp), [], "the private download directory was left behind");
});

// The private download directory is only as safe as the directories above it: a
// TMPDIR others can write to, without the sticky bit, lets them swap the directory.
test("refuses a TMPDIR others can write to and names it", { skip: posixOnly }, () => {
	const shared = mkdtempSync(join(tmpdir(), "bifrost-npx-shared-"));
	cleanup.push(shared);
	chmodSync(shared, 0o777);
	const r = runPrepared({ checksum: "match" }, [], (root, env) => {
		env.TMPDIR = shared;
	});
	assert.notEqual(r.status, 0, r.stdout + r.stderr);
	assert.match(r.stderr, /TMPDIR/);
	assert.doesNotMatch(r.stdout, MARKER, "the binary ran from an untrusted temporary directory");
});

// A sticky shared temporary directory keeps the caller's private child safe.
test("downloads into a sticky shared TMPDIR", { skip: posixOnly }, () => {
	const shared = mkdtempSync(join(tmpdir(), "bifrost-npx-sticky-"));
	cleanup.push(shared);
	chmodSync(shared, 0o1777);
	const r = runPrepared({ checksum: "match" }, [], (root, env) => {
		env.TMPDIR = shared;
	});
	assert.equal(r.status, 0, r.stdout + r.stderr);
	assert.match(r.stdout, MARKER);
});

// The warning for a cache that cannot be used advises removing the cache directory,
// which the launcher re-creates private, never a mode change: a file or directory
// another user could write may already be held open by them, and only a fresh one
// shuts them out.
for (const [label, modes] of [
	["a writable cache directory", { dirMode: 0o775 }],
	["a writable cached binary", { fileMode: 0o777 }],
]) {
	test(`the bypass warning for ${label} advises removing the cache directory`, { skip: posixOnly }, () => {
		const r = runPrepared({ latest: "v2.4.0", checksum: "match" }, [], (root) => {
			seedVersion(root, "v2.4.0", GENUINE_ECHO, modes);
		});
		assert.equal(r.status, 0, r.stdout + r.stderr);
		const cacheDir = join(realpathSync(r.cacheRoot), "bifrost").replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
		assert.match(r.stderr, new RegExp(`rm -rf '${cacheDir}'`), r.stderr);
		assert.doesNotMatch(r.stderr, /chmod/, r.stderr);
	});
}

// One digest record and nothing else: a checksum file with a second record is refused.
test("refuses a checksum file with a second record", { skip }, () => {
	const r = run({ latest: "v2.4.0", checksum: "trailing-record" });
	assert.notEqual(r.status, 0, r.stdout + r.stderr);
	assert.doesNotMatch(r.stdout, MARKER);
});
