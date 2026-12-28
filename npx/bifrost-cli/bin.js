#!/usr/bin/env node

import { createHash, randomBytes } from "crypto";
import {
	chmodSync,
	createWriteStream,
	existsSync,
	fsyncSync,
	lstatSync,
	mkdirSync,
	mkdtempSync,
	readdirSync,
	readFileSync,
	realpathSync,
	appendFileSync,
	renameSync,
	rmdirSync,
	rmSync,
	unlinkSync,
	writeFileSync,
} from "fs";
import { homedir } from "os";
import { dirname, join, parse, sep } from "path";
import { Readable } from "stream";
import { createInterface } from "readline";

const BASE_URL = "https://downloads.getmaxim.ai";

// Parse CLI version from command line arguments
function parseCliVersion() {
	const args = process.argv.slice(2);
	let cliVersion = "latest"; // Default to latest

	// Find --cli-version argument
	const versionArgIndex = args.findIndex((arg) => arg.startsWith("--cli-version"));

	if (versionArgIndex !== -1) {
		const versionArg = args[versionArgIndex];

		if (versionArg.includes("=")) {
			// Format: --cli-version=v1.2.3
			cliVersion = versionArg.split("=")[1];
			if (!cliVersion) {
				console.error("--cli-version requires a value");
				process.exit(1);
			}
		} else if (versionArgIndex + 1 < args.length) {
			// Format: --cli-version v1.2.3
			cliVersion = args[versionArgIndex + 1];
		} else {
			console.error("--cli-version requires a value");
			process.exit(1);
		}
	}

	return validateCliVersion(cliVersion);
}

// Validate CLI version format
function validateCliVersion(version) {
	if (version === "latest") {
		return version;
	}

	// Check if version matches v{x.x.x} format
	const versionRegex = /^v\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?$/;
	if (versionRegex.test(version)) {
		return version;
	}

	console.error(`Invalid CLI version format: ${version}`);
	console.error(`CLI version must be either "latest", "v1.2.3", or "v1.2.3-prerelease1"`);
	process.exit(1);
}

const VERSION = parseCliVersion();

function getPlatformArchAndBinary() {
	const platform = process.platform;
	const arch = process.arch;

	let platformDir;
	let archDir;
	let binaryName;

	if (platform === "darwin") {
		platformDir = "darwin";
		if (arch === "arm64") archDir = "arm64";
		else archDir = "amd64";
		binaryName = "bifrost";
	} else if (platform === "linux") {
		platformDir = "linux";
		if (arch === "x64") archDir = "amd64";
		else if (arch === "ia32") archDir = "386";
		else archDir = arch; // fallback
		binaryName = "bifrost";
	} else if (platform === "win32") {
		platformDir = "windows";
		if (arch === "x64") archDir = "amd64";
		else if (arch === "ia32") archDir = "386";
		else archDir = arch; // fallback
		binaryName = "bifrost.exe";
	} else {
		console.error(`Unsupported platform/arch: ${platform}/${arch}`);
		process.exit(1);
	}

	return { platformDir, archDir, binaryName };
}

async function downloadBinary(url, dest) {
	const res = await fetch(url);

	// A refused download throws, so the caller's cleanup removes the download
	// directory and the installed binary stays as it was.
	if (!res.ok) {
		throw new Error(`Download failed: ${res.status} ${res.statusText}`);
	}

	const contentLength = res.headers.get("content-length");
	const totalSize = contentLength ? parseInt(contentLength, 10) : null;
	let downloadedSize = 0;

	// "wx" creates the file and fails when anything already has its name, so the
	// download never writes into a file or symlink someone else put there. The
	// promise settles once the stream has closed its file descriptor; on an error
	// the stream is destroyed and the rejection waits for that close too.
	const fileStream = createWriteStream(dest, { flags: "wx", mode: 0o700 });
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

// chainProblem checks every directory from the filesystem root down to base, a
// path with no symlink in it, and returns a description of the first one that
// lets another user replace the entry below it, or null. A directory owned by
// root or the caller and writable by nobody else passes; one others can write
// passes only with the sticky bit and when the entry below it is the caller's
// (for base itself, the .bifrost directory, which openInstallDir checks). The
// gateway launcher (npx/bifrost/bin.js) carries the same function.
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

// installDirProblem returns a description of why a directory of the install path
// (~/.bifrost or ~/.bifrost/bin) cannot be used, from its lstat, or null: it must
// be a real directory, not a symlink, and owned by the caller.
function installDirProblem(path, st) {
	if (st.isSymbolicLink()) {
		return `${path} is a symlink`;
	}
	if (!st.isDirectory()) {
		return `${path} is not a directory`;
	}
	if (st.uid !== process.getuid()) {
		return `${path} is owned by another user`;
	}
	return null;
}

// openInstallDir creates ~/.bifrost/bin when missing (new directories 0700) and
// returns { dir } when every directory from the filesystem root down to it can
// be trusted, or { problem } naming the first that cannot. The home directory is
// resolved once and checked with chainProblem; .bifrost and bin are each checked
// with installDirProblem, so neither may be a symlink. One of them that group or
// others can write to (an umask of 002 gives 0775) has that write access removed
// before anything is downloaded, with a warning naming it, so from then on nobody
// else can add, rename or swap an entry in it; other mode bits are kept. On every
// run, unexpected lists the entries of bin the installer did not put there (see
// unexpectedEntries), so main can withhold the PATH setup. On Windows the
// directory is only created.
function openInstallDir(home, binaryName) {
	if (process.platform === "win32") {
		const dir = join(home, ".bifrost", "bin");
		mkdirSync(dir, { recursive: true });
		return { dir, unexpected: [] };
	}
	const realHome = realpathSync(home);
	const chained = chainProblem(realHome);
	if (chained) {
		return { problem: chained };
	}
	let dir = realHome;
	for (const part of [".bifrost", "bin"]) {
		dir = join(dir, part);
		try {
			mkdirSync(dir, { mode: 0o700 });
		} catch (error) {
			if (error.code !== "EEXIST") {
				throw error;
			}
		}
		const st = lstatSync(dir);
		const problem = installDirProblem(dir, st);
		if (problem) {
			return { problem };
		}
		const shared = (st.mode & 0o022) !== 0;
		if (shared) {
			chmodSync(dir, st.mode & 0o7755);
			console.warn(`⚠️ ${dir} could be written by other users; their write access was removed. Check that it holds only what you put there.`);
		}
		if (part === "bin") {
			return { dir, unexpected: unexpectedEntries(dir, binaryName, shared) };
		}
	}
	return { dir, unexpected: [] };
}

// unexpectedEntries lists, on every run, the entries of the bin directory dir that
// the installer did not put there: every entry not owned by the caller; when the
// directory was writable by others on this run, every entry other than binaryName;
// and every entry an earlier run listed that is still there. Those an earlier run
// listed are kept in ~/.bifrost/.bin-unexpected (a JSON list of names), so a later
// run, which finds the directory private, still withholds PATH until the operator
// removes them (or that file). The record is read only when it is the caller's own
// regular file; anything else under its name (a symlink, a directory, another
// user's file) is replaced, never followed. It is written as a new file created
// exclusively next to it and renamed over it, and removed once none remains.
function unexpectedEntries(dir, binaryName, shared) {
	const parent = dirname(dir);
	const record = join(parent, ".bin-unexpected");
	let held = null;
	try {
		held = lstatSync(record);
	} catch {
		// No record.
	}
	let earlier = [];
	if (held && held.isFile() && held.uid === process.getuid()) {
		try {
			const parsed = JSON.parse(readFileSync(record, "utf8"));
			earlier = Array.isArray(parsed) ? parsed.filter((n) => typeof n === "string") : [];
		} catch {
			// A record that does not parse holds no earlier list.
		}
	}
	const unexpected = readdirSync(dir).filter(
		(name) =>
			lstatSync(join(dir, name)).uid !== process.getuid() ||
			(shared && name !== binaryName) ||
			earlier.includes(name),
	);
	saveUnexpectedRecord(record, unexpected);
	return unexpected;
}

// saveUnexpectedRecord writes names to the unexpected-entry record, or removes the
// record when names is empty. Whatever is under its name is replaced, never
// followed: the list goes to a new file created exclusively next to it and renamed
// over it. rename cannot replace a directory: an empty one is removed first; one
// that holds anything is left as it is, with a warning, and nothing is recorded.
function saveUnexpectedRecord(record, names) {
	let held = null;
	try {
		held = lstatSync(record);
	} catch {
		// No record.
	}
	if (held && held.isDirectory()) {
		try {
			rmdirSync(record);
		} catch {
			console.warn(`⚠️ ${record} is a directory that is not empty; remove it so later runs can keep their list of unexpected entries.`);
			return;
		}
		held = null;
	}
	if (names.length > 0) {
		const fresh = join(dirname(record), `.bin-unexpected.${process.pid}.${randomBytes(6).toString("hex")}`);
		writeFileSync(fresh, JSON.stringify(names), { mode: 0o600, flag: "wx" });
		renameSync(fresh, record);
	} else if (held) {
		unlinkSync(record);
	}
}

// forgetInstalledBinary drops binaryName from unexpected, and from the record,
// once the verified binary was moved into place under that name in dir: the entry
// listed under it (another user's file, or one an earlier run listed) was replaced
// by the caller's own file. Only when that is so, which lstat confirms: the
// caller's own regular file. The other entries stay listed and recorded.
function forgetInstalledBinary(dir, binaryName, unexpected) {
	if (!unexpected.includes(binaryName)) {
		return unexpected;
	}
	const st = lstatSync(join(dir, binaryName));
	if (!st.isFile() || st.uid !== process.getuid()) {
		return unexpected;
	}
	const rest = unexpected.filter((name) => name !== binaryName);
	saveUnexpectedRecord(join(dirname(dir), ".bin-unexpected"), rest);
	return rest;
}

// Check if a specific version exists on the download server
async function checkVersionExists(version, platformDir, archDir, binaryName) {
	const url = `${BASE_URL}/bifrost-cli/${version}/${platformDir}/${archDir}/${binaryName}`;
	const res = await fetch(url, { method: "HEAD" });
	return res.ok;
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

// Verify the downloaded binary against its SHA-256 checksum. Every failure throws,
// so the caller removes the download and keeps any previous install: a checksum
// file that is missing, unreadable, empty or not a SHA-256, and a hash that does
// not match. A binary is never installed unverified.
async function verifyChecksum(binaryPath, checksumUrl) {
	const res = await fetch(checksumUrl);
	if (!res.ok) {
		throw new Error(`checksum file not available (HTTP ${res.status}); the binary was not installed`);
	}

	const expectedHash = parseChecksumRecord(await res.text());
	if (!expectedHash) {
		throw new Error("checksum file does not hold exactly one SHA-256 record; the binary was not installed");
	}

	const fileBuffer = readFileSync(binaryPath);
	const actualHash = createHash("sha256").update(fileBuffer).digest("hex");

	if (actualHash !== expectedHash) {
		console.error(`❌ Checksum verification failed!`);
		console.error(`   Expected: ${expectedHash}`);
		console.error(`   Got:      ${actualHash}`);
		throw new Error("checksum mismatch; the downloaded binary was deleted and nothing was installed");
	}

	console.log("✅ Checksum verified");
}

function formatBytes(bytes) {
	if (bytes === 0) return "0 B";
	const k = 1024;
	const sizes = ["B", "KB", "MB", "GB"];
	const i = Math.floor(Math.log(bytes) / Math.log(k));
	return parseFloat((bytes / Math.pow(k, i)).toFixed(1)) + " " + sizes[i];
}

// Detect the user's shell and return the RC file path and the PATH export line
function getShellConfig() {
	const home = homedir();
	const shell = (process.env.SHELL || "").toLowerCase();

	if (process.platform === "win32") {
		return null; // Windows — manual PATH setup
	}

	if (shell.endsWith("/fish") || shell.endsWith("/fish.exe")) {
		return {
			rcFile: join(home, ".config", "fish", "config.fish"),
			exportLine: "fish_add_path $HOME/.bifrost/bin",
			shellName: "fish",
		};
	}

	if (shell.endsWith("/zsh")) {
		return {
			rcFile: join(home, ".zshrc"),
			exportLine: 'export PATH="$HOME/.bifrost/bin:$PATH"',
			shellName: "zsh",
		};
	}

	if (shell.endsWith("/bash") || shell.endsWith("/bash.exe")) {
		const rcFiles =
			process.platform === "darwin"
				? [join(home, ".bash_profile"), join(home, ".bashrc")]
				: [join(home, ".bashrc")];
		return {
			rcFile: rcFiles[0],
			extraRcFiles: rcFiles.slice(1),
			exportLine: 'export PATH="$HOME/.bifrost/bin:$PATH"',
			shellName: "bash",
		};
	}

	return null;
}

// Check if the PATH export line is already present in the given file
function hasPathLine(filePath) {
	if (!existsSync(filePath)) return false;
	try {
		const content = readFileSync(filePath, "utf-8");
		return content.includes(".bifrost/bin");
	} catch {
		return false;
	}
}

// Prompt the user with a yes/no question
async function promptYesNo(question) {
	if (!process.stdin.isTTY || !process.stdout.isTTY) {
		return false;
	}
	const rl = createInterface({ input: process.stdin, output: process.stdout });
	return new Promise((resolve) => {
		rl.question(question, (answer) => {
			rl.close();
			const normalized = (answer || "").trim().toLowerCase();
			resolve(normalized === "" || normalized === "y" || normalized === "yes");
		});
	});
}

function printStartMessage(message) {
	console.log(`\n${message}`);
	console.log(`Enter 'bifrost' when you're ready to start the CLI.`);
}

async function main() {
	const { platformDir, archDir, binaryName } = getPlatformArchAndBinary();

	let namedVersion;

	if (VERSION === "latest") {
		// For "latest", check if the latest path exists on the server
		const latestExists = await checkVersionExists("latest", platformDir, archDir, binaryName);
		if (latestExists) {
			namedVersion = "latest";
		} else {
			console.error(`❌ Could not find latest CLI version.`);
			console.error(`Please specify a version with --cli-version v1.0.0`);
			process.exit(1);
		}
	} else {
		// For explicitly specified versions, verify it exists on the server
		const versionExists = await checkVersionExists(VERSION, platformDir, archDir, binaryName);
		if (!versionExists) {
			console.error(`❌ CLI version '${VERSION}' not found.`);
			console.error(`Please verify the version exists at: ${BASE_URL}/bifrost-cli/`);
			process.exit(1);
		}
		namedVersion = VERSION;
	}

	const downloadUrl = `${BASE_URL}/bifrost-cli/${namedVersion}/${platformDir}/${archDir}/${binaryName}`;

	// Install to ~/.bifrost/bin/, once every directory on the way is checked.
	const opened = openInstallDir(homedir(), binaryName);
	if (opened.problem) {
		console.error(`❌ Refusing to install into ~/.bifrost/bin: ${opened.problem}.`);
		process.exit(1);
	}
	const installDir = opened.dir;
	const binaryPath = join(installDir, binaryName);

	// Download into a new private directory (0700) of the install directory, verify
	// the file there, then move it into place: same filesystem, so the rename is
	// atomic, and nobody else can reach the file between the checksum and the rename.
	const downloadDir = mkdtempSync(join(installDir, ".download-"));
	try {
		const tempBinaryPath = join(downloadDir, binaryName);
		await downloadBinary(downloadUrl, tempBinaryPath);

		const checksumUrl = `${BASE_URL}/bifrost-cli/${namedVersion}/${platformDir}/${archDir}/${binaryName}.sha256`;
		await verifyChecksum(tempBinaryPath, checksumUrl);
		renameSync(tempBinaryPath, binaryPath);
	} finally {
		rmSync(downloadDir, { recursive: true, force: true });
	}
	console.log(`✅ Installed bifrost to ${binaryPath}`);

	// A bin directory other users could write to may hold entries they put there;
	// with any entry besides this binary, or not owned by the caller, the directory
	// is not offered for PATH until the operator has looked at it. The binary just
	// installed replaced whatever was listed under its own name.
	const unexpected = forgetInstalledBinary(installDir, binaryName, opened.unexpected);
	if (unexpected.length > 0) {
		console.warn(`\n⚠️ ${installDir} could be written by other users and holds entries this installer did not put there:`);
		for (const name of unexpected) {
			console.warn(`  ${join(installDir, name)}`);
		}
		console.warn(`Inspect or remove them before adding ${installDir} to your PATH; PATH setup was skipped.`);
		return;
	}

	// Shell PATH setup
	const shellConfig = getShellConfig();

	if (!shellConfig) {
		// Windows — print manual instructions
		console.log(`\nTo complete installation, add the following directory to your PATH:`);
		console.log(`  ${installDir}`);
		console.log(`\nYou can do this in System Settings > Environment Variables.`);
		printStartMessage("The installer won't start Bifrost automatically.");
		return;
	}

	// Check if PATH is already configured
	const allRcFiles = [shellConfig.rcFile, ...(shellConfig.extraRcFiles || [])];
	const missingRcFiles = allRcFiles.filter((rcFile) => !hasPathLine(rcFile));

	if (missingRcFiles.length === 0) {
		console.log(`\n✅ PATH already configured for bifrost.`);
		printStartMessage("The installer won't start Bifrost automatically.");
		return;
	}

	// Prompt user to add PATH
	const rcDisplayName = shellConfig.rcFile.startsWith(homedir()) ? shellConfig.rcFile.slice(homedir().length + 1) : shellConfig.rcFile.split("/").pop();
	const shouldAdd = await promptYesNo(`\nAdd bifrost to your PATH in ~/${rcDisplayName}? [Y/n] `);

	if (!shouldAdd) {
		console.log(`\nSkipped PATH setup. You can manually add this to your shell config:`);
		console.log(`  ${shellConfig.exportLine}`);
		printStartMessage("After updating your PATH, start Bifrost manually.");
		return;
	}

	// Append the export line to RC file(s)
	for (const rcFile of missingRcFiles) {
		try {
			mkdirSync(dirname(rcFile), { recursive: true });
			appendFileSync(rcFile, `\n# Added by bifrost installer\n${shellConfig.exportLine}\n`);
			console.log(`✅ Added PATH to ${rcFile}`);
		} catch (err) {
			console.error(`⚠️ Failed to update ${rcFile}: ${err.message}`);
		}
	}

	const rcRelative = shellConfig.rcFile.startsWith(homedir()) ? shellConfig.rcFile.slice(homedir().length + 1) : shellConfig.rcFile.split("/").pop();
	printStartMessage(`Run 'source ~/${rcRelative}' or open a new terminal first.`);
}

main().catch((error) => {
	console.error(`❌ Failed to install Bifrost CLI: ${error.message}`);
	process.exit(1);
});
