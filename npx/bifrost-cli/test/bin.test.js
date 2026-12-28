import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { chmodSync, existsSync, lstatSync, mkdirSync, mkdtempSync, readdirSync, readFileSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { test } from "node:test";
import { fileURLToPath } from "node:url";

const here = dirname(fileURLToPath(import.meta.url));
const binJs = join(here, "..", "bin.js");
const preload = join(here, "mockfetch.cjs");
// What mockfetch.cjs serves as the release binary.
const GENUINE = "#!/bin/sh\necho BIFROST_CLI_TEST_BINARY\n";
const PREVIOUS = "#!/bin/sh\necho BIFROST_CLI_PREVIOUS_INSTALL\n";
const binaryName = process.platform === "win32" ? "bifrost.exe" : "bifrost";

const cleanup = [];
process.on("exit", () => {
	for (const path of cleanup) {
		rmSync(path, { recursive: true, force: true });
	}
});

// Runs the installer against the mocked download server with a throwaway home directory.
// previous, when given, is a binary already installed before the run.
// prepare, when given, is called with the home directory before the run; home,
// when given, is used instead of a fresh one; inspect is passed to mockfetch.cjs.
function install(checksum, { previous = null, args = ["--cli-version", "v1.0.1"], prepare = null, home = null, inspect = null, binary = null } = {}) {
	if (!home) {
		home = mkdtempSync(join(tmpdir(), "bifrost-cli-test-"));
		cleanup.push(home);
	}
	const installDir = join(home, ".bifrost", "bin");
	if (previous !== null) {
		mkdirSync(installDir, { recursive: true });
		writeFileSync(join(installDir, binaryName), previous);
	}
	if (prepare) {
		prepare(home);
	}
	const result = spawnSync(process.execPath, ["--require", preload, binJs, ...args], {
		encoding: "utf8",
		input: "",
		env: {
			PATH: process.env.PATH,
			HOME: home,
			USERPROFILE: home,
			// An unknown shell keeps the installer away from rc files and prompts.
			SHELL: "/bin/unknown-shell",
			BIFROST_CLI_TEST_SCENARIO: JSON.stringify({ checksum, inspect, binary }),
		},
	});
	const installed = existsSync(join(installDir, binaryName)) ? readFileSync(join(installDir, binaryName), "utf8") : null;
	const leftovers = existsSync(installDir) ? readdirSync(installDir).filter((n) => n.includes(".download-")) : [];
	return { ...result, home, installed, leftovers };
}

for (const [checksum, label] of [
	["missing", "a missing checksum file"],
	["unavailable", "a checksum file the server cannot serve"],
	["empty", "an empty checksum file"],
	["malformed", "a malformed checksum file"],
	["mismatch", "a checksum that does not match"],
	["trailing-record", "a checksum file with a second record"],
	["two-digests", "a checksum line with a second digest"],
]) {
	test(`refuses to install on ${label}`, () => {
		const r = install(checksum);
		assert.notEqual(r.status, 0, `installed despite ${label}: ${r.stdout}${r.stderr}`);
		assert.equal(r.installed, null, "the binary was moved into place");
		assert.deepEqual(r.leftovers, [], "the rejected download was left behind");
	});

	test(`keeps the previous install on ${label}`, () => {
		const r = install(checksum, { previous: PREVIOUS });
		assert.notEqual(r.status, 0, `installed despite ${label}: ${r.stdout}${r.stderr}`);
		assert.equal(r.installed, PREVIOUS, "the previous binary was replaced by an unverified one");
	});
}

// Regression: a published checksum that matches still installs.
test("installs when the checksum matches", () => {
	const r = install("match");
	assert.equal(r.status, 0, r.stdout + r.stderr);
	assert.equal(r.installed, GENUINE);
	assert.deepEqual(r.leftovers, []);
	assert.match(r.stdout, /Checksum verified/);
});

test("installs latest when the checksum matches", () => {
	const r = install("match", { args: [] });
	assert.equal(r.status, 0, r.stdout + r.stderr);
	assert.equal(r.installed, GENUINE);
});

test("replaces a previous install when the checksum matches", () => {
	const r = install("match", { previous: PREVIOUS });
	assert.equal(r.status, 0, r.stdout + r.stderr);
	assert.equal(r.installed, GENUINE);
});

// A binary download the server refuses fails the install, keeps the previous
// binary and leaves no download directory behind.
test("a refused binary download keeps the previous install and leaves nothing behind", () => {
	const r = install("match", { previous: PREVIOUS, binary: "unavailable" });
	assert.notEqual(r.status, 0, r.stdout + r.stderr);
	assert.match(r.stderr, /Download failed: 503 Service Unavailable/);
	assert.equal(r.installed, PREVIOUS, "the previous binary was replaced");
	assert.deepEqual(r.leftovers, [], "the download directory was left behind");
});

// shasum prints lower case, but a checksum is the same value in either case.
test("accepts a matching checksum written in upper case", () => {
	const r = install("match-upper");
	assert.equal(r.status, 0, r.stdout + r.stderr);
	assert.equal(r.installed, GENUINE);
});

// A digest followed by a binary-mode file name and a trailing blank line is one record.
test("accepts a single record with a binary-mode file name", () => {
	const r = install("star-name");
	assert.equal(r.status, 0, r.stdout + r.stderr);
	assert.equal(r.installed, GENUINE);
});

// The installer's tests run where the package is published, as the launcher's do.
test("the package has a test script that runs these tests", () => {
	const pkg = JSON.parse(readFileSync(join(here, "..", "package.json"), "utf8"));
	assert.match(String(pkg.scripts?.test || ""), /test\/bin\.test\.js/);
});

test("a workflow runs the tests of both npx packages", () => {
	const workflows = join(here, "..", "..", "..", ".github", "workflows");
	const texts = readdirSync(workflows)
		.filter((n) => n.endsWith(".yml"))
		.map((n) => readFileSync(join(workflows, n), "utf8"));
	const runsTests = (dir) =>
		texts.some((t) => new RegExp(`working-directory: ${dir}\\s*\\n(?:.*\\n){0,6}?.*\\bnpm test\\b`).test(t) || t.includes(`${dir}/test/bin.test.js`));
	assert.ok(runsTests("npx/bifrost"), "no workflow runs the npx/bifrost tests");
	assert.ok(runsTests("npx/bifrost-cli"), "no workflow runs the npx/bifrost-cli tests");
});

// The install directory checks need POSIX ownership and modes.
const posixOnly = process.platform === "win32" ? "POSIX file modes" : false;

// otherDir: a directory the run must leave untouched, standing in for one another user controls.
function otherDir() {
	const dir = mkdtempSync(join(tmpdir(), "bifrost-cli-other-"));
	cleanup.push(dir);
	return dir;
}

test("refuses an install directory that is a symlink", { skip: posixOnly }, () => {
	const target = otherDir();
	const r = install("match", {
		prepare: (home) => {
			mkdirSync(join(home, ".bifrost"), { recursive: true });
			symlinkSync(target, join(home, ".bifrost", "bin"));
		},
	});
	assert.notEqual(r.status, 0, r.stdout + r.stderr);
	assert.match(r.stderr, /symlink/);
	assert.deepEqual(readdirSync(target), [], "the installer wrote through the symlink");
});

test("refuses a ~/.bifrost that is a symlink", { skip: posixOnly }, () => {
	const target = otherDir();
	const r = install("match", { prepare: (home) => symlinkSync(target, join(home, ".bifrost")) });
	assert.notEqual(r.status, 0, r.stdout + r.stderr);
	assert.match(r.stderr, /symlink/);
	assert.deepEqual(readdirSync(target), [], "the installer wrote through the symlink");
});

for (const [label, which] of [
	["an install directory", [".bifrost", "bin"]],
	["a ~/.bifrost", [".bifrost"]],
]) {
	// The directory is the caller's own (an umask of 002 creates it 0775), so the
	// installer takes the write access of others away before it downloads anything.
	test(`removes other users' write access to ${label} before downloading`, { skip: posixOnly }, () => {
		const report = join(otherDir(), "inspect.json");
		const r = install("match", {
			inspect: report,
			prepare: (home) => {
				mkdirSync(join(home, ".bifrost", "bin"), { recursive: true });
				chmodSync(join(home, ".bifrost"), 0o755);
				chmodSync(join(home, ".bifrost", "bin"), 0o755);
				chmodSync(join(home, ...which), 0o777);
			},
		});
		assert.equal(r.status, 0, r.stdout + r.stderr);
		assert.match(r.stderr, /could be written by other users; their write access was removed/);
		const { modes } = JSON.parse(readFileSync(report, "utf8"));
		const key = which.length === 2 ? "bin" : "bifrost";
		assert.equal(modes[key], 0o755, `while the download was verified the mode was ${modes[key].toString(8)}`);
		assert.equal(lstatSync(join(r.home, ...which)).mode & 0o7777, 0o755);
		assert.equal(r.installed, GENUINE);
	});
}

// What the installer prints when it offers the directory for PATH (with the
// unknown shell the tests use, the manual instructions).
const PATH_OFFER = /add the following directory to your PATH/;

// sharedBin: a bin directory others could write to, holding the given files.
function sharedBin(files) {
	return (home) => {
		const bin = join(home, ".bifrost", "bin");
		mkdirSync(bin, { recursive: true });
		for (const [name, content] of Object.entries(files)) {
			writeFileSync(join(bin, name), content);
		}
		chmodSync(bin, 0o777);
	};
}

test("does not offer PATH for a previously shared bin directory that holds another entry", { skip: posixOnly }, () => {
	const r = install("match", { prepare: sharedBin({ git: "#!/bin/sh\necho planted\n" }) });
	assert.equal(r.status, 0, r.stdout + r.stderr);
	assert.equal(r.installed, GENUINE, "the verified install did not finish");
	assert.doesNotMatch(r.stdout, PATH_OFFER, "the directory was offered for PATH");
	assert.match(r.stderr, /holds entries this installer did not put there/);
	assert.match(r.stderr, new RegExp(`${join(".bifrost", "bin", "git")}\\n`));
	assert.match(r.stderr, /PATH setup was skipped/);
});

// The first run takes the write access away, so a later run finds the directory
// private; the entry the first run listed still withholds PATH until it is gone.
// The unexpected-entry record lives in ~/.bifrost, which may have been writable by
// others: a symlink planted under its name is replaced, never followed, so the file
// it points at keeps its content, and the warnings still work on later runs.
test("does not follow a planted unexpected-entry record symlink", { skip: posixOnly }, () => {
	const target = join(otherDir(), "caller-file");
	writeFileSync(target, "keep\n");
	const first = install("match", {
		prepare: (home) => {
			sharedBin({ git: "#!/bin/sh\necho planted\n" })(home);
			symlinkSync(target, join(home, ".bifrost", ".bin-unexpected"));
			chmodSync(join(home, ".bifrost"), 0o777);
		},
	});
	assert.equal(first.status, 0, first.stdout + first.stderr);
	assert.equal(readFileSync(target, "utf8"), "keep\n", "the file the planted link points at was overwritten");
	assert.doesNotMatch(first.stdout, PATH_OFFER);
	assert.match(first.stderr, new RegExp(`${join(".bifrost", "bin", "git")}\\n`));
	const record = join(first.home, ".bifrost", ".bin-unexpected");
	assert.ok(lstatSync(record).isFile(), "the record is not a regular file");

	const second = install("match", { home: first.home });
	assert.equal(second.status, 0, second.stdout + second.stderr);
	assert.doesNotMatch(second.stdout, PATH_OFFER, "the repeat run offered PATH with the listed entry still present");
	assert.equal(readFileSync(target, "utf8"), "keep\n");
});

// A record that is not the caller's own regular file is not trusted to clear or
// keep entries: it is replaced, and this run's own listing decides.
test("ignores an unexpected-entry record that is not a regular file", { skip: posixOnly }, () => {
	const r = install("match", {
		prepare: (home) => {
			mkdirSync(join(home, ".bifrost", ".bin-unexpected"), { recursive: true });
		},
	});
	assert.equal(r.status, 0, r.stdout + r.stderr);
	assert.match(r.stdout, PATH_OFFER);
});

// A directory under the record's name that holds files cannot be replaced: the
// install still finishes and this run's own listing still withholds PATH.
test("a non-empty directory under the record's name does not stop the install", { skip: posixOnly }, () => {
	const r = install("match", {
		prepare: (home) => {
			sharedBin({ git: "#!/bin/sh\necho planted\n" })(home);
			mkdirSync(join(home, ".bifrost", ".bin-unexpected"));
			writeFileSync(join(home, ".bifrost", ".bin-unexpected", "x"), "x");
		},
	});
	assert.equal(r.status, 0, r.stdout + r.stderr);
	assert.equal(r.installed, GENUINE);
	assert.doesNotMatch(r.stdout, PATH_OFFER);
	assert.match(r.stderr, /is a directory that is not empty/);
});

test("a repeat run still withholds PATH while an entry an earlier run listed remains", { skip: posixOnly }, () => {
	const first = install("match", { prepare: sharedBin({ git: "#!/bin/sh\necho planted\n" }) });
	assert.equal(first.status, 0, first.stdout + first.stderr);
	assert.doesNotMatch(first.stdout, PATH_OFFER);
	const bin = join(first.home, ".bifrost", "bin");
	assert.equal(lstatSync(bin).mode & 0o022, 0, "the first run left the directory writable by others");

	const second = install("match", { home: first.home });
	assert.equal(second.status, 0, second.stdout + second.stderr);
	assert.doesNotMatch(second.stdout, PATH_OFFER, "the second run offered PATH with the listed entry still present");
	assert.match(second.stderr, new RegExp(`${join(".bifrost", "bin", "git")}\\n`));

	// Once the operator removes it, the next run offers PATH again.
	rmSync(join(bin, "git"));
	const third = install("match", { home: first.home });
	assert.equal(third.status, 0, third.stdout + third.stderr);
	assert.match(third.stdout, PATH_OFFER);
	assert.doesNotMatch(third.stderr, /PATH setup was skipped/);
});

// The verified install replaces whatever was listed under the binary's own name
// (another user's file, or one an earlier run listed), so that name no longer
// withholds PATH, on this run or a later one; other listed entries still do.
// A file owned by another user needs root to create, so the entry is listed by an
// earlier run's record, which takes the same path.
test("offers PATH after replacing a listed CLI binary, and on a repeat run", { skip: posixOnly }, () => {
	const plant = (names) => (home) => {
		const bin = join(home, ".bifrost", "bin");
		mkdirSync(bin, { recursive: true, mode: 0o700 });
		chmodSync(join(home, ".bifrost"), 0o700);
		writeFileSync(join(bin, binaryName), PREVIOUS);
		writeFileSync(join(home, ".bifrost", ".bin-unexpected"), JSON.stringify(names), { mode: 0o600 });
	};
	const first = install("match", { prepare: plant([binaryName]) });
	assert.equal(first.status, 0, first.stdout + first.stderr);
	assert.equal(first.installed, GENUINE);
	assert.match(first.stdout, PATH_OFFER, "PATH was withheld for the binary the run replaced");
	assert.doesNotMatch(first.stderr, /PATH setup was skipped/);
	assert.equal(existsSync(join(first.home, ".bifrost", ".bin-unexpected")), false, "the record still lists the replaced binary");

	const second = install("match", { home: first.home });
	assert.equal(second.status, 0, second.stdout + second.stderr);
	assert.match(second.stdout, PATH_OFFER, "the repeat run withheld PATH");

	// Another listed entry still withholds PATH and stays recorded; the binary does not.
	const mixed = install("match", {
		prepare: (home) => {
			plant([binaryName, "git"])(home);
			writeFileSync(join(home, ".bifrost", "bin", "git"), "#!/bin/sh\necho planted\n");
		},
	});
	assert.equal(mixed.status, 0, mixed.stdout + mixed.stderr);
	assert.doesNotMatch(mixed.stdout, PATH_OFFER);
	assert.match(mixed.stderr, new RegExp(`${join(".bifrost", "bin", "git")}\\n`));
	assert.doesNotMatch(mixed.stderr, new RegExp(`${join(".bifrost", "bin", binaryName)}\\n`));
	assert.deepEqual(JSON.parse(readFileSync(join(mixed.home, ".bifrost", ".bin-unexpected"), "utf8")), ["git"]);
});

for (const [label, files] of [
	["an empty previously shared bin directory", {}],
	["a previously shared bin directory holding only the CLI binary", { [binaryName]: PREVIOUS }],
]) {
	test(`still offers PATH for ${label}`, { skip: posixOnly }, () => {
		const r = install("match", { prepare: sharedBin(files) });
		assert.equal(r.status, 0, r.stdout + r.stderr);
		assert.equal(r.installed, GENUINE);
		assert.match(r.stdout, PATH_OFFER);
		assert.doesNotMatch(r.stderr, /PATH setup was skipped/);
	});
}

// A directory that was never writable by others is not inspected: other files in it are the caller's own.
test("offers PATH for a private bin directory that holds other files", { skip: posixOnly }, () => {
	const r = install("match", {
		prepare: (home) => {
			const bin = join(home, ".bifrost", "bin");
			mkdirSync(bin, { recursive: true });
			writeFileSync(join(bin, "other-tool"), "#!/bin/sh\n");
			chmodSync(join(home, ".bifrost"), 0o755);
			chmodSync(bin, 0o755);
		},
	});
	assert.equal(r.status, 0, r.stdout + r.stderr);
	assert.match(r.stdout, PATH_OFFER);
	assert.doesNotMatch(r.stderr, /PATH setup was skipped/);
});

test("refuses a home directory that other users can replace", { skip: posixOnly }, () => {
	const open = otherDir();
	chmodSync(open, 0o777);
	const home = join(open, "home");
	mkdirSync(home, { mode: 0o700 });
	const r = install("match", { home });
	assert.notEqual(r.status, 0, r.stdout + r.stderr);
	assert.match(r.stderr, /can be written by other users/);
	assert.equal(r.installed, null);
});

// Regression: an existing install directory with the usual 0755 mode still installs.
test("installs into an existing 0755 install directory", { skip: posixOnly }, () => {
	const r = install("match", {
		prepare: (home) => {
			mkdirSync(join(home, ".bifrost", "bin"), { recursive: true });
			chmodSync(join(home, ".bifrost"), 0o755);
			chmodSync(join(home, ".bifrost", "bin"), 0o755);
		},
	});
	assert.equal(r.status, 0, r.stdout + r.stderr);
	assert.equal(r.installed, GENUINE);
	assert.equal(lstatSync(join(r.home, ".bifrost", "bin")).mode & 0o777, 0o755, "the install directory mode was changed");
});

// Between the download and the move into place, the binary sits alone in a
// private directory of the install directory, never as a file other users could
// reach or swap in the install directory itself.
test("verifies the download inside a private directory", { skip: posixOnly }, () => {
	const report = join(otherDir(), "inspect.json");
	const r = install("match", { inspect: report });
	assert.equal(r.status, 0, r.stdout + r.stderr);
	const { entries } = JSON.parse(readFileSync(report, "utf8"));
	const loose = entries.filter((e) => e.file);
	assert.deepEqual(loose.map((e) => e.name), [], "a download file sat directly in the install directory");
	const dirs = entries.filter((e) => e.dir);
	assert.equal(dirs.length, 1, JSON.stringify(entries));
	assert.equal(dirs[0].mode & 0o077, 0, `the download directory mode is ${dirs[0].mode.toString(8)}`);
	assert.equal(dirs[0].children.length, 1, JSON.stringify(dirs[0]));
	assert.ok(dirs[0].children[0].file, JSON.stringify(dirs[0]));
	assert.deepEqual(r.leftovers, [], "the private download directory was left behind");
});

// The installer cannot import the launcher (each package publishes only its own
// bin.js), so it carries the launcher's directory chain check; the two copies stay the same.
test("the installer's directory chain check is the launcher's", () => {
	const fn = (file) => {
		const text = readFileSync(file, "utf8");
		const start = text.indexOf("function chainProblem(");
		assert.notEqual(start, -1, `${file} has no chainProblem`);
		const end = text.indexOf("\n}\n", start);
		return text.slice(start, end + 2);
	};
	assert.equal(fn(binJs), fn(join(here, "..", "..", "bifrost", "bin.js")));
});
