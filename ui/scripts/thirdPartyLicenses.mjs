#!/usr/bin/env node
// Writes the license inventory for the UI packages that can end up in the built dashboard.
//
// Usage: node scripts/thirdPartyLicenses.mjs <out-file>
//
// The set is every non-dev package in package-lock.json, plus the dev packages named in
// BUNDLED_DEV_PACKAGES. That is wider than what the bundler keeps after tree-shaking, which
// is the safe side for attribution. Each package is listed
// with its version and the license files it ships in node_modules, so run this after `npm ci`.
// The output is appended to THIRD_PARTY_LICENSES.txt by transports/third-party-licenses.sh.
//
// THIRD_PARTY_LICENSES_ROOT points the script at another UI root (used by the tests).

import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

const ROOT = process.env.THIRD_PARTY_LICENSES_ROOT || path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
// License texts under any name that says so (LICENSE, LICENSE-MIT, APACHE-LICENSE-2.0,
// UNLICENSE), COPYING, NOTICE, COPYRIGHT, PATENTS, CREDITS and third-party notice files
// (ThirdPartyNotices.txt, THIRD_PARTY_NOTICES.md).
const LICENSE_FILE = /licen[sc]e|^(copying|notice|copyright|patents|credits)|^third[-_ ]?party[-_ ]?notice/i;
// Source and data files are never license files, whatever their name (license.js).
const SOURCE_FILE = /\.(c?js|mjs|jsx|c?ts|mts|tsx|json|map|css|flow)$/i;
// Dev dependencies whose output is still part of the built dashboard. tailwindcss is imported
// by app/globals.css, so its base styles are in the shipped stylesheet.
const BUNDLED_DEV_PACKAGES = new Set(["node_modules/tailwindcss"]);
const RULE = "-".repeat(80);

function fail(message) {
	console.error(`thirdPartyLicenses: ${message}`);
	process.exit(1);
}

const outFile = process.argv[2];
if (!outFile) {
	fail("usage: node scripts/thirdPartyLicenses.mjs <out-file>");
}

const lockPath = path.join(ROOT, "package-lock.json");
if (!fs.existsSync(lockPath)) {
	fail(`${lockPath} not found`);
}
const lock = JSON.parse(fs.readFileSync(lockPath, "utf8"));
if (!lock.packages) {
	fail("package-lock.json has no packages map (lockfileVersion 2 or later is required)");
}

function describe(value) {
	if (!value) return "";
	if (typeof value === "string") return value;
	return value.name || value.type || value.url || "";
}

// License files of a package, relative to its directory. A matching directory (LICENSES/)
// contributes the files directly inside it.
function licenseFiles(dir) {
	const files = [];
	for (const item of fs.readdirSync(dir, { withFileTypes: true })) {
		if (!LICENSE_FILE.test(item.name) || SOURCE_FILE.test(item.name)) continue;
		if (item.isFile()) {
			files.push(item.name);
		} else if (item.isDirectory()) {
			for (const inner of fs.readdirSync(path.join(dir, item.name), { withFileTypes: true })) {
				if (inner.isFile() && !SOURCE_FILE.test(inner.name)) files.push(`${item.name}/${inner.name}`);
			}
		}
	}
	return files.sort();
}

const seen = new Map();
const problems = [];

for (const [location, entry] of Object.entries(lock.packages)) {
	// "" is the UI itself, dev packages never reach the build output, links are workspace symlinks.
	if (location === "" || entry.link) continue;
	if (entry.dev && !BUNDLED_DEV_PACKAGES.has(location)) continue;

	const dir = path.join(ROOT, location);
	const manifestPath = path.join(dir, "package.json");
	if (!fs.existsSync(manifestPath)) {
		// Optional and peer packages are skipped by npm when they do not apply to this platform.
		if (entry.optional || entry.devOptional || entry.peer) continue;
		problems.push(`${location} is in package-lock.json but not installed; run npm ci first`);
		continue;
	}

	const manifest = JSON.parse(fs.readFileSync(manifestPath, "utf8"));
	const name = manifest.name || location.slice(location.lastIndexOf("node_modules/") + "node_modules/".length);
	const version = manifest.version || entry.version || "";
	const key = `${name}@${version}`;
	if (seen.has(key)) continue;

	const files = licenseFiles(dir);
	const declared =
		describe(manifest.license) || (Array.isArray(manifest.licenses) ? manifest.licenses.map(describe).filter(Boolean).join(" OR ") : "");
	if (files.length === 0 && !declared) {
		problems.push(`${key} has no license file and no license field in package.json`);
		continue;
	}

	seen.set(key, { name, version, dir, files, declared, author: describe(manifest.author), repository: describe(manifest.repository) });
}

if (problems.length > 0) {
	fail(`cannot build the UI license inventory:\n  ${problems.join("\n  ")}`);
}

const packages = [...seen.values()].sort((a, b) => (a.name === b.name ? (a.version < b.version ? -1 : 1) : a.name < b.name ? -1 : 1));

const out = [];
out.push("=".repeat(80));
out.push("npm packages bundled into the dashboard UI");
out.push("=".repeat(80));
out.push("");
out.push(`${packages.length} packages, taken from the production dependency tree in ui/package-lock.json.`);
out.push("");

for (const pkg of packages) {
	out.push(RULE);
	out.push(`${pkg.name} ${pkg.version}`);
	out.push(RULE);
	if (pkg.declared) out.push(`License: ${pkg.declared}`);
	if (pkg.files.length === 0) {
		// Nothing to copy, so record what package.json declares.
		if (pkg.author) out.push(`Author: ${pkg.author}`);
		if (pkg.repository) out.push(`Source: ${pkg.repository}`);
		out.push("The package ships no license file.");
		out.push("");
		continue;
	}
	out.push("");
	for (const file of pkg.files) {
		out.push(`[${file}]`);
		out.push(fs.readFileSync(path.join(pkg.dir, file), "utf8").replace(/\r\n/g, "\n").trimEnd());
		out.push("");
	}
}

fs.mkdirSync(path.dirname(path.resolve(outFile)), { recursive: true });
fs.writeFileSync(outFile, `${out.join("\n")}\n`);
console.log(`thirdPartyLicenses: wrote ${packages.length} packages to ${outFile}`);