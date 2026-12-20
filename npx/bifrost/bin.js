#!/usr/bin/env node

import { spawn } from "child_process";
import { createHash } from "crypto";
import {
	chmodSync,
	createWriteStream,
	existsSync,
	fsyncSync,
	lstatSync,
	mkdirSync,
	realpathSync,
	mkdtempSync,
	readdirSync,
	readFileSync,
	renameSync,
	rmSync,
	unlinkSync,
} from "fs";
import { tmpdir } from "os";
import { isAbsolute, join, parse, sep } from "path";
import { Readable } from "stream";

const BASE_URL = "https://downloads.getmaxim.ai";
const REQUEST_TIMEOUT_MS = 30_000; // checksum fetch

// First release whose binaries ship with a .sha256 file. Older releases were
// published without one, so a missing checksum is only tolerated below this.
const CHECKSUM_REQUIRED_SINCE = "v2.3.3";

function isTransportVersionFlag(arg) {
	const eq = arg.indexOf("=");
	return (eq === -1 ? arg : arg.slice(0, eq)) === "--transport-version";
}

// Keep in sync with transports/bifrost-http/main.go (flag.StringVar names).
const BIFROST_HTTP_KNOWN_FLAGS = new Set(["app-dir", "host", "log-level", "log-style", "port"]);

// Go's flag package registers -help / -h (and commonly -version); not declared in main.go.
const GO_FLAG_PACKAGE_ALIASES = new Set(["help", "h", "version"]);

function bifrostHttpFlagToken(arg) {
	if (!arg.startsWith("-") || arg === "-") {
		return null;
	}
	const stripped = arg.replace(/^-+/, "");
	if (!stripped) {
		return null;
	}
	const eq = stripped.indexOf("=");
	return eq === -1 ? stripped : stripped.slice(0, eq);
}

function validateRemainingArgsForBifrostHttp(args) {
	let afterDoubleDash = false;
	for (const arg of args) {
		if (arg === "--") {
			afterDoubleDash = true;
			continue;
		}
		if (afterDoubleDash) {
			continue;
		}
		if (!arg.startsWith("-")) {
			continue;
		}
		const token = bifrostHttpFlagToken(arg);
		if (!token) {
			continue;
		}
		if (BIFROST_HTTP_KNOWN_FLAGS.has(token)) {
			continue;
		}
		if (GO_FLAG_PACKAGE_ALIASES.has(token)) {
			continue;
		}
		// Some builds link test helpers that register extra flags (e.g. -testify.m).
		if (token.startsWith("testify.")) {
			continue;
		}
		// Hyphenated names are treated as likely real bifrost-http flags even before this wrapper is updated.
		if (token.includes("-")) {
			continue;
		}
		// Linked Go test/runtime flags use -name=value; the token is only the name part, so inspect `arg`.
		if (arg.includes("=")) {
			continue;
		}
		// Numeric-only token avoids mis-parsing odd argv like -123 as a bogus flag name.
		if (/^\d+$/.test(token)) {
			continue;
		}
		console.error(`❌ Unknown argument: ${arg}`);
		const knownList = [...BIFROST_HTTP_KNOWN_FLAGS].sort().map((f) => `-${f}`).join(" ");
		console.error(`Known bifrost-http flags: ${knownList}`);
		console.error(`Use --help or -h for gateway usage.`);
		console.error(
			`Pin a release from this wrapper with: --transport-version <tag> (see https://docs.getbifrost.ai/changelogs).`,
		);
		process.exit(1);
	}
}

// Parse transport version from command line arguments
function parseTransportVersion() {
	const args = process.argv.slice(2);
	// Some runners invoke the bin as `node bin.js bifrost ...`; strip one prefix so flags parse reliably.
	if (args.length > 0 && args[0] === "bifrost") {
		args.shift();
	}

	let transportVersion = "latest"; // Default to latest
	const envOverride = process.env.BIFROST_TRANSPORT_VERSION?.trim();

	// Only wrapper-owned flags before "--"; everything after "--" is forwarded to bifrost-http verbatim.
	const passthroughIdx = args.indexOf("--");
	const argsForTransportFlag = passthroughIdx === -1 ? args : args.slice(0, passthroughIdx);
	const versionArgIndex = argsForTransportFlag.findIndex(isTransportVersionFlag);

	if (versionArgIndex !== -1) {
		const versionArg = args[versionArgIndex];

		if (versionArg.includes("=")) {
			// Format: --transport-version=v1.2.3
			transportVersion = versionArg.split("=")[1] ?? "";
			if (!transportVersion) {
				console.error("--transport-version requires a value");
				process.exit(1);
			}
		} else if (versionArgIndex + 1 < args.length) {
			// Format: --transport-version v1.2.3
			const next = args[versionArgIndex + 1];
			if (next.startsWith("-")) {
				console.error("--transport-version requires a value");
				process.exit(1);
			}
			transportVersion = next;
		} else {
			console.error("--transport-version requires a value");
			process.exit(1);
		}

		// Remove the transport-version arguments from args array so they don't get passed to the binary
		if (versionArg.includes("=")) {
			args.splice(versionArgIndex, 1);
		} else {
			args.splice(versionArgIndex, 2);
		}
	} else if (envOverride) {
		// Fallback when flags are not forwarded to the script (some npx / CI wrappers)
		transportVersion = envOverride;
	}

	return { version: validateTransportVersion(transportVersion), remainingArgs: args };
}

// Validate transport version format
function validateTransportVersion(version) {
	if (version === "latest") {
		return version;
	}

	// Check if version matches v{x.x.x} format
	const versionRegex = /^v\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?$/;
	if (versionRegex.test(version)) {
		return version;
	}

	console.error(`Invalid transport version format: ${version}`);
	console.error(`Transport version must be either "latest", "v1.2.3", or "v1.2.3-prerelease1"`);
	process.exit(1);
}

const { version: VERSION, remainingArgs } = parseTransportVersion();
validateRemainingArgsForBifrostHttp(remainingArgs);

async function getPlatformArchAndBinary() {
	const platform = process.platform;
	const arch = process.arch;

	let platformDir;
	let archDir;
	let binaryName;

	if (platform === "darwin") {
		platformDir = "darwin";
		if (arch === "arm64") archDir = "arm64";
		else archDir = "amd64";
		binaryName = "bifrost-http";
	} else if (platform === "linux") {
		platformDir = "linux";
		if (arch === "x64") archDir = "amd64";
		else if (arch === "ia32") archDir = "386";
		else archDir = arch; // fallback
		binaryName = "bifrost-http";
	} else if (platform === "win32") {
		platformDir = "windows";
		if (arch === "x64") archDir = "amd64";
		else if (arch === "ia32") archDir = "386";
		else archDir = arch; // fallback
		binaryName = "bifrost-http.exe";
	} else {
		console.error(`Unsupported platform/arch: ${platform}/${arch}`);
		process.exit(1);
	}

	return { platformDir, archDir, binaryName };
}

async function downloadBinary(url, dest) {
	// console.log(`🔄 Downloading binary from ${url}...`);

	const res = await fetch(url);

	if (!res.ok) {
		console.error(`❌ Download failed: ${res.status} ${res.statusText}`);
		process.exit(1);
	}

	const contentLength = res.headers.get("content-length");
	const totalSize = contentLength ? parseInt(contentLength, 10) : null;
	let downloadedSize = 0;

	// The promise settles only once the stream has closed its file descriptor: a file
	// that is still open for writing cannot be executed (ETXTBSY) or reliably renamed.
	// On an error the stream is destroyed and the rejection waits for that close too,
	// so the caller can remove the partial file at once.
	const fileStream = createWriteStream(dest, { flags: "w" });
	await new Promise((resolve, reject) => {
		let failure = null;
		const fail = (error) => {
			if (failure) {
				return;
			}
			failure = error;
			fileStream.destroy();
		};
		fileStream.on("close", () => {
			if (failure) {
				reject(failure);
			} else if (fileStream.writableFinished) {
				resolve();
			} else {
				reject(new Error(`download of ${url} closed before it finished`));
			}
		});
		try {
			// Convert the fetch response body to a Node.js readable stream
			const nodeStream = Readable.fromWeb(res.body);

			// Add progress tracking
			nodeStream.on("data", (chunk) => {
				downloadedSize += chunk.length;
				if (totalSize) {
					const progress = ((downloadedSize / totalSize) * 100).toFixed(1);
					process.stdout.write(`\r⏱️ Downloading Binary: ${progress}% (${formatBytes(downloadedSize)}/${formatBytes(totalSize)})`);
				} else {
					process.stdout.write(`\r⏱️ Downloaded: ${formatBytes(downloadedSize)}`);
				}
			});

			nodeStream.pipe(fileStream);
			fileStream.on("finish", () => {
				process.stdout.write("\n");

				// Ensure file is fully written to disk
				try {
					fsyncSync(fileStream.fd);
				} catch (syncError) {
					// fsync might fail on some systems, ignore
				}
				// The stream closes its descriptor after "finish"; the "close" handler resolves.
			});
			fileStream.on("error", fail);
			nodeStream.on("error", fail);
		} catch (error) {
			fail(error);
		}
	});

	chmodSync(dest, 0o755);
}

// Parses "v1.2.3" / "v1.2.3-pre" into [major, minor, patch]; null when unparseable.
function parseCoreVersion(version) {
	const match = /^v(\d+)\.(\d+)\.(\d+)(?:-[0-9A-Za-z.-]+)?$/.exec(version || "");
	return match ? match.slice(1, 4).map(Number) : null;
}

// A checksum is mandatory for unresolved versions ("latest") and for any release
// at or above CHECKSUM_REQUIRED_SINCE, prereleases of that line included.
function isChecksumRequired(version) {
	const current = parseCoreVersion(version);
	if (!current) {
		return true;
	}
	const since = parseCoreVersion(CHECKSUM_REQUIRED_SINCE);
	for (let i = 0; i < 3; i++) {
		if (current[i] !== since[i]) {
			return current[i] > since[i];
		}
	}
	return true;
}

function refuseBinary(binaryPath, ...messages) {
	try {
		unlinkSync(binaryPath);
	} catch {
		// already gone
	}
	for (const message of messages) {
		console.error(message);
	}
	process.exit(1);
}

// parseChecksumRecord returns the lower-case digest of a checksum file that holds
// exactly one shasum record, or null. The record is the first line: a 64-digit hex
// digest, optionally followed by whitespace and one file name (a leading "*" marks
// binary mode); every later line must be blank. A second digest, a second record
// or any other text makes the file malformed.
function parseChecksumRecord(text) {
	const lines = String(text).split(/\r?\n/);
	const match = /^([0-9a-fA-F]{64})(?:[ \t]+\*?([^\s*]+))?[ \t]*$/.exec(lines[0] || "");
	if (!match || (match[2] && /^[0-9a-fA-F]{64}$/.test(match[2]))) {
		return null;
	}
	if (lines.slice(1).some((line) => line.trim() !== "")) {
		return null;
	}
	return match[1].toLowerCase();
}

// Checks binaryPath against its published SHA-256 checksum. Returns null when it may run (verified, or
// an older release published without one), otherwise { messages, rejected }. rejected is true when the
// file itself failed (wrong hash, or gone), false when no usable checksum was fetched to compare it with.
async function checksumProblem(binaryPath, checksumUrl, version) {
	const unchecked = (message) => ({ messages: [message], rejected: false });
	let res;
	try {
		res = await fetch(checksumUrl, { signal: AbortSignal.timeout(REQUEST_TIMEOUT_MS) });
	} catch (error) {
		return unchecked(`❌ Could not fetch checksum file: ${error.message}. Refusing to run an unverified binary.`);
	}

	if (res.status === 404 && !isChecksumRequired(version)) {
		console.warn(`⚠️ Release ${version} was published without a checksum file; skipping verification.`);
		return null;
	}
	if (!res.ok) {
		return unchecked(`❌ Checksum file not available (${res.status}). Refusing to run an unverified binary.`);
	}

	// Format: "<hash>  <filename>" (shasum output)
	let body;
	try {
		body = await res.text();
	} catch (error) {
		return unchecked(`❌ Could not read checksum file: ${error.message}. Refusing to run an unverified binary.`);
	}
	const expectedHash = parseChecksumRecord(body);
	if (!expectedHash) {
		return unchecked("❌ Could not parse checksum file. Refusing to run an unverified binary.");
	}

	let contents;
	try {
		contents = readFileSync(binaryPath);
	} catch (error) {
		// Another launcher removed it while this one was fetching the checksum.
		if (error.code === "ENOENT") {
			return { messages: [`❌ ${binaryPath} disappeared before it could be verified.`], rejected: true };
		}
		throw error;
	}
	const actualHash = createHash("sha256").update(contents).digest("hex");
	if (actualHash !== expectedHash) {
		return {
			messages: [
				"❌ Checksum verification failed!",
				`   Expected: ${expectedHash}`,
				`   Got:      ${actualHash}`,
				"   The downloaded binary has been deleted for safety.",
			],
			rejected: true,
		};
	}
	return null;
}

function processAlive(pid) {
	try {
		process.kill(pid, 0);
		return true;
	} catch (error) {
		return error.code === "EPERM";
	}
}

// Removes temp downloads (see the download loop) left in dir by launchers that were interrupted:
// Ctrl+C, a kill or a crash. The pid in the name keeps a concurrent launcher's download in progress.
function removeAbandonedDownloads(dir, binaryName) {
	let names;
	try {
		names = readdirSync(dir);
	} catch {
		return;
	}
	for (const name of names) {
		const match = /\.download-(\d+)-\d+$/.exec(name);
		if (!match || !name.startsWith(`${binaryName}-`)) {
			continue;
		}
		const pid = Number(match[1]);
		// pid 0 would signal this process group, so only a positive pid is checked.
		if (!(pid > 0) || processAlive(pid)) {
			continue;
		}
		try {
			unlinkSync(join(dir, name));
		} catch {
			// another launcher removed it first
		}
	}
}

// Verify the downloaded binary against its published SHA-256 checksum, deleting it and exiting if it fails
async function verifyChecksum(binaryPath, checksumUrl, version) {
	const problem = await checksumProblem(binaryPath, checksumUrl, version);
	if (problem) {
		refuseBinary(binaryPath, ...problem.messages);
	}
}

// A cached binary is only verified and run when nobody but the caller can change
// it between the check and the exec. On POSIX systems the launcher checks, before
// it cleans up, verifies or runs anything in the cache:
//   - the cache base is absolute; it is resolved once (a symlink in it is followed
//     here and never again) and every directory from the filesystem root down to
//     the base is owned by root or the caller and writable by nobody else, unless
//     it carries the sticky bit, which stops others from renaming the caller's
//     entries in it, and the entry below it belongs to the caller;
//   - the directories it owns (bifrost, <version>, bin) are real directories owned
//     by the caller that neither group nor others can write; it creates them 0700
//     and tightens an existing one that nobody else can write (0755) to 0700;
//   - an existing cached binary is a regular file owned by the caller that
//     neither group nor others can write.
// A cache that fails is not used: the binary is downloaded into a fresh private
// temporary directory, verified there and run from there. On Windows the cache
// lives in the per-user profile directory, which must be an absolute path; the
// POSIX ownership and mode checks do not apply there.

// trustProblem describes why path cannot hold the cache, or returns null. st is
// its lstat; it must be a directory, or a regular file when wantFile, owned by
// the caller and writable by neither group nor others. For one others can write,
// the description advises removing cacheDir, the cache's top directory, which the
// launcher re-creates private: a mode change would leave whatever another user
// already holds open, while a fresh directory and fresh files shut them out.
function trustProblem(path, st, wantFile, cacheDir) {
	if (st.isSymbolicLink()) {
		return `${path} is a symlink`;
	}
	if (wantFile ? !st.isFile() : !st.isDirectory()) {
		return `${path} is not a ${wantFile ? "regular file" : "directory"}`;
	}
	if (st.uid !== process.getuid()) {
		return `${path} is owned by another user`;
	}
	if (st.mode & 0o022) {
		return `${path} can be written by other users (to use the cache again, remove it: rm -rf '${cacheDir}'; the launcher re-creates it private)`;
	}
	return null;
}

// chainProblem checks every directory from the filesystem root down to base, a
// path with no symlink in it, and returns a description of the first one that
// lets another user replace the entry below it, or null. A directory owned by
// root or the caller and writable by nobody else passes; one others can write
// passes only with the sticky bit and when the entry below it is the caller's
// (for base itself, the bifrost directory, which openCache checks).
function chainProblem(base) {
	const uid = process.getuid();
	const root = parse(base).root;
	const paths = [root];
	for (const part of base.slice(root.length).split(sep).filter(Boolean)) {
		paths.push(join(paths[paths.length - 1], part));
	}
	const stats = paths.map((path) => lstatSync(path));
	for (let i = 0; i < paths.length; i++) {
		const st = stats[i];
		if (!st.isDirectory()) {
			return `${paths[i]} is not a directory`;
		}
		if (st.uid !== 0 && st.uid !== uid) {
			return `${paths[i]} is owned by another user`;
		}
		if (st.mode & 0o022) {
			const below = stats[i + 1];
			if (!(st.mode & 0o1000) || (below && below.uid !== uid)) {
				return `${paths[i]} can be written by other users`;
			}
		}
	}
	return null;
}

// openCache prepares <base>/bifrost/<version>/bin for use and returns
// { dir } when it can be trusted, or { problem } when it cannot. binaryNames are
// the cached files the launcher may run from it.
function openCache(base, version, binaryNames) {
	if (!base || !isAbsolute(base)) {
		return { problem: `the cache path ${base || "(unset)"} is not absolute` };
	}
	if (process.platform === "win32") {
		const dir = join(base, "bifrost", version, "bin");
		mkdirSync(dir, { recursive: true });
		return { dir };
	}
	mkdirSync(base, { recursive: true, mode: 0o700 });
	const realBase = realpathSync(base);
	const chained = chainProblem(realBase);
	if (chained) {
		return { problem: chained };
	}
	const cacheDir = join(realBase, "bifrost");
	let owned = realBase;
	for (const part of ["bifrost", version, "bin"]) {
		owned = join(owned, part);
		try {
			mkdirSync(owned, { mode: 0o700 });
		} catch (error) {
			if (error.code !== "EEXIST") {
				throw error;
			}
		}
		const st = lstatSync(owned);
		const problem = trustProblem(owned, st, false, cacheDir);
		if (problem) {
			return { problem };
		}
		// Created 0700 (the umask can only narrow it); an older cache may be 0755.
		if (st.mode & 0o077) {
			chmodSync(owned, 0o700);
		}
	}
	for (const name of binaryNames) {
		const path = join(owned, name);
		let st;
		try {
			st = lstatSync(path);
		} catch (error) {
			if (error.code === "ENOENT") {
				continue;
			}
			throw error;
		}
		const problem = trustProblem(path, st, true, cacheDir);
		if (problem) {
			return { problem };
		}
	}
	return { dir: owned };
}

// makePrivateDir creates the private download directory (mode 0700) in the
// temporary directory. The temporary directory is resolved once and checked like
// the cache base (chainProblem): every directory above the new one must keep
// other users from replacing it, which a sticky shared directory such as /tmp
// does. A temporary directory that fails stops the launcher, naming TMPDIR.
function makePrivateDir() {
	if (process.platform === "win32") {
		return mkdtempSync(join(tmpdir(), "bifrost-npx-"));
	}
	let base;
	let problem;
	try {
		base = realpathSync(tmpdir());
		problem = chainProblem(base);
	} catch (error) {
		problem = `it cannot be read (${error.message})`;
	}
	if (problem) {
		console.error(`❌ The temporary directory ${tmpdir()} is not safe for the download: ${problem}.`);
		console.error("   Set TMPDIR to a directory only you can write to (or a sticky one such as /tmp), or repair the binary cache so it can be used.");
		process.exit(1);
	}
	return mkdtempSync(join(base, "bifrost-npx-"));
}

// Returns the os cache directory path for storing binaries
// Linux: $XDG_CACHE_HOME or ~/.cache
// macOS: ~/Library/Caches
// Windows: %LOCALAPPDATA% or %USERPROFILE%\AppData\Local
function cacheDir() {
	if (process.platform === "linux") {
		return process.env.XDG_CACHE_HOME || join(process.env.HOME || "", ".cache");
	}
	if (process.platform === "darwin") {
		return join(process.env.HOME || "", "Library", "Caches");
	}
	if (process.platform === "win32") {
		// openCache refuses a path that is not absolute (a relative or unset profile variable).
		if (process.env.LOCALAPPDATA) {
			return process.env.LOCALAPPDATA;
		}
		return process.env.USERPROFILE ? join(process.env.USERPROFILE, "AppData", "Local") : "";
	}
	console.error(`Unsupported platform/arch: ${process.platform}/${process.arch}`);
	process.exit(1);
}

// gets the latest version number for transport
// Returns the latest release tag, or null when it cannot be resolved. The tag becomes a cache path
// segment and a URL segment, so anything that is not a release tag ("v1.2.3", "v1.2.3-pre") is
// treated as unresolved.
async function getLatestVersion() {
	const releaseUrl = "https://getbifrost.ai/latest-release";
	const res = await fetch(releaseUrl);
	if (!res.ok) {
		return null;
	}
	let data;
	try {
		data = await res.json();
	} catch {
		return null;
	}
	const name = data && data.name;
	return typeof name === "string" && parseCoreVersion(name) ? name : null;
}

// Check if a specific version exists on the download server
async function checkVersionExists(version, platformDir, archDir, binaryName) {
	const url = `${BASE_URL}/bifrost/${version}/${platformDir}/${archDir}/${binaryName}`;
	const res = await fetch(url, { method: "HEAD" });
	return res.ok;
}

function formatBytes(bytes) {
	if (bytes === 0) return "0 B";
	const k = 1024;
	const sizes = ["B", "KB", "MB", "GB"];
	const i = Math.floor(Math.log(bytes) / Math.log(k));
	return parseFloat((bytes / Math.pow(k, i)).toFixed(1)) + " " + sizes[i];
}

// The private temporary download directory of this run, when there is one. It is
// removed when the launcher exits, and when a signal ends it.
let privateDir = null;
// The running gateway process, while there is one.
let runningChild = null;

// removePrivateDir removes the private temporary download directory, if any.
function removePrivateDir() {
	if (!privateDir) {
		return;
	}
	try {
		rmSync(privateDir, { recursive: true, force: true });
	} catch {
		// best-effort cleanup of the ephemeral download dir
	}
	privateDir = null;
}

process.on("exit", removePrivateDir);
// While the gateway runs, SIGINT, SIGTERM and SIGHUP are passed on to it and the
// launcher exits once it ends, removing the private directory; a signal sent to
// the launcher alone (by a supervisor, or kill) stops the gateway the same way as
// one from the terminal. With no gateway running, the signal ends the launcher
// after the cleanup, with the conventional 128 + signal number status.
for (const [signal, number] of [["SIGINT", 2], ["SIGTERM", 15], ["SIGHUP", 1]]) {
	process.on(signal, () => {
		if (runningChild) {
			runningChild.kill(signal);
			return;
		}
		removePrivateDir();
		process.exit(128 + number);
	});
}

// runBinary runs path with args and the launcher's stdio and resolves when it
// exits with status 0. It rejects with the spawn error (code ENOENT, EACCES, ...)
// when it cannot start, and with an error carrying status and signal otherwise.
function runBinary(path, args) {
	return new Promise((resolve, reject) => {
		let settled = false;
		const child = spawn(path, args, { stdio: "inherit" });
		runningChild = child;
		child.once("error", (error) => {
			if (settled) return;
			settled = true;
			runningChild = null;
			reject(error);
		});
		child.once("exit", (status, signal) => {
			if (settled) return;
			settled = true;
			runningChild = null;
			if (status === 0) {
				resolve();
				return;
			}
			const error = new Error(`Command failed: ${path}`);
			error.status = status;
			error.signal = signal;
			reject(error);
		});
	});
}

(async () => {
	const platformInfo = await getPlatformArchAndBinary();
	const { platformDir, archDir, binaryName } = platformInfo;

	let namedVersion;

	if (VERSION === "latest") {
		// For "latest", fetch the latest version from the API
		namedVersion = await getLatestVersion();
	} else {
		// For explicitly specified versions, verify it exists on the server
		const versionExists = await checkVersionExists(VERSION, platformDir, archDir, binaryName);
		if (!versionExists) {
			console.error(`❌ Transport version '${VERSION}' not found.`);
			console.error(`See https://docs.getbifrost.ai/changelogs for release versions you can pass to --transport-version.`);
			process.exit(1);
		}
		namedVersion = VERSION;
	}

	// Check if we got a valid version for namedVersion
	// If namedVersion is null, there is no way to get the latest version
	// In that case, we proceed without caching
	const namedVersionFound = !!namedVersion;

	// For future use when we want to add multiple fallback binaries
	const downloadUrls = [];

	// Use the same path segment as the on-disk cache dir (resolved tag), not the synthetic "latest"
	// string. Otherwise the cached file and URL can disagree and version switches look "stuck".
	const urlVersion = namedVersionFound ? namedVersion : VERSION;
	downloadUrls.push(`${BASE_URL}/bifrost/${urlVersion}/${platformDir}/${archDir}/${binaryName}`);

	let lastError = null;
	let binaryWorking = false;

	// Only a version the user pinned may fall under the legacy no-checksum exception; a
	// resolved "latest" always needs one, whatever tag the resolver answered with.
	const checksumVersion = VERSION === "latest" ? VERSION : urlVersion;
	const binaryNames = downloadUrls.map((_, i) => `${binaryName}-${i}`);

	// A release that may run without a checksum is never taken from the cache: nothing
	// could tell a cached copy from a replaced one, so it is always downloaded afresh.
	let useCache = namedVersionFound && isChecksumRequired(checksumVersion);
	let bifrostBinDir = null;
	if (useCache) {
		let opened;
		try {
			opened = openCache(cacheDir(), namedVersion, binaryNames);
		} catch (cacheError) {
			opened = { problem: `the cache could not be prepared (${cacheError.message})` };
		}
		if (opened.dir) {
			bifrostBinDir = opened.dir;
		} else {
			console.warn(`⚠️ Not using the binary cache: ${opened.problem}. Downloading to a private temporary directory.`);
			useCache = false;
		}
	}

	if (!useCache) {
		bifrostBinDir = makePrivateDir();
		privateDir = bifrostBinDir;
	}
	if (useCache) {
		removeAbandonedDownloads(bifrostBinDir, binaryName);
	}

	for (let i = 0; i < downloadUrls.length; i++) {
		const binaryPath = join(bifrostBinDir, binaryNames[i]);
		const checksumUrl = `${downloadUrls[i]}.sha256`;

		// A cached binary is held to the same checksum policy as a fresh download: launcher versions
		// before checksums cached whatever they downloaded. One that fails is downloaded again; one
		// whose checksum cannot be fetched is kept but not run. A concurrent launcher may remove the
		// file at any point here, which is a cache miss.
		let cached = useCache && existsSync(binaryPath);
		const problem = cached ? await checksumProblem(binaryPath, checksumUrl, checksumVersion) : null;
		if (problem && !problem.rejected) {
			for (const message of problem.messages) {
				console.error(message);
			}
			console.error(`   The cached binary was kept: ${binaryPath}`);
			process.exit(1);
		}
		if (problem) {
			console.warn(`⚠️ Cached binary ${binaryPath} could not be verified; downloading it again.`);
			try {
				unlinkSync(binaryPath);
			} catch (unlinkError) {
				if (unlinkError.code !== "ENOENT") {
					console.error(`❌ Failed to remove unverified cached binary ${binaryPath}:`, unlinkError.message);
					process.exit(1);
				}
			}
			cached = false;
		}

		if (!cached) {
			// Download next to the final path and only move it into place once verified,
			// so an interrupted or rejected download never lands in the cache.
			const tempBinaryPath = `${binaryPath}.download-${process.pid}-${Date.now()}`;
			try {
				await downloadBinary(downloadUrls[i], tempBinaryPath);
				await verifyChecksum(tempBinaryPath, checksumUrl, checksumVersion);
				renameSync(tempBinaryPath, binaryPath);
			} catch (err) {
				try {
					unlinkSync(tempBinaryPath);
				} catch {
					// already gone
				}
				throw err;
			}
			console.log(`✅ Downloaded binary to ${binaryPath}`);
		}

		// Test if the binary can execute
		try {
			await runBinary(binaryPath, remainingArgs);
			binaryWorking = true;
			break;
		} catch (execError) {
			// A private temporary directory on a filesystem mounted noexec cannot run the binary.
			if (!useCache && execError.code === "EACCES") {
				console.error(`❌ Cannot run ${binaryPath}: the temporary directory ${bifrostBinDir} does not allow execution (mounted noexec?).`);
				console.error("   Set TMPDIR to a directory you own that allows execution, or fix the binary cache so it can be used.");
				process.exit(1);
			}
			// If execution fails (ENOENT, ETXTBSY, etc.), try next binary
			lastError = execError;
			continue;
			// Continue to next URL silently
		}
	}

	if (!binaryWorking) {
		console.error(`❌ Failed to start Bifrost. Error:`, lastError.message);

		// Show critical error details for troubleshooting
		if (lastError.code) {
			console.error(`Error code: ${lastError.code}`);
		}
		if (lastError.errno) {
			console.error(`System error: ${lastError.errno}`);
		}
		if (lastError.signal) {
			console.error(`Signal: ${lastError.signal}`);
		}

		// For specific Linux issues, show diagnostic info
		if (process.platform === "linux" && (lastError.code === "ENOENT" || lastError.code === "ETXTBSY")) {
			console.error(`\n💡 This appears to be a Linux compatibility issue.`);
			console.error(`   The binary may be incompatible with your Linux distribution.`);
		}

		process.exit(lastError.status || 1);
	}
})();
