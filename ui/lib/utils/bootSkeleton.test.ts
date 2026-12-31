// @vitest-environment jsdom
import fs from "node:fs";
import path from "node:path";
import { beforeEach, describe, expect, it } from "vitest";
import { BOOT_SKELETON_ID, removeBootSkeletonOnFirstRender } from "./bootSkeleton";

const skeleton = () => document.getElementById(BOOT_SKELETON_ID);
const flushObservers = () => Promise.resolve();

describe("removeBootSkeletonOnFirstRender", () => {
	let root: HTMLElement;

	beforeEach(() => {
		document.body.innerHTML = `<div id="${BOOT_SKELETON_ID}"></div><div id="root"></div>`;
		root = document.getElementById("root")!;
	});

	it("keeps the skeleton while the root renders nothing", async () => {
		removeBootSkeletonOnFirstRender(root);
		root.append(document.createComment("suspended"));
		await flushObservers();
		expect(skeleton()).not.toBeNull();
	});

	it("removes the skeleton once the first element renders", async () => {
		removeBootSkeletonOnFirstRender(root);
		root.append(document.createElement("main"));
		await flushObservers();
		expect(skeleton()).toBeNull();
	});

	it("removes the skeleton at once when the root already has content", () => {
		root.append(document.createElement("main"));
		removeBootSkeletonOnFirstRender(root);
		expect(skeleton()).toBeNull();
	});

	it("does nothing when the page has no skeleton", () => {
		skeleton()!.remove();
		expect(() => removeBootSkeletonOnFirstRender(root)).not.toThrow();
	});
});

describe("index.html", () => {
	it("keeps the skeleton outside the element React mounts into", () => {
		const html = new DOMParser().parseFromString(fs.readFileSync(path.resolve(__dirname, "../../index.html"), "utf8"), "text/html");
		expect(html.getElementById(BOOT_SKELETON_ID)).not.toBeNull();
		expect(html.getElementById("root")!.childElementCount).toBe(0);
	});
});