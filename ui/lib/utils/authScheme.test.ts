import { describe, expect, it } from "vitest";
import {
	applyAuthScheme,
	authValueFromToken,
	detectAuthScheme,
	isAuthorizationHeader,
	resolveAuthScheme,
	stripAuthScheme,
} from "./authScheme";

describe("detectAuthScheme", () => {
	it("recognises each scheme regardless of case", () => {
		expect(detectAuthScheme("Bearer abc")).toBe("Bearer");
		expect(detectAuthScheme("bearer abc")).toBe("Bearer");
		expect(detectAuthScheme("BASIC dXNlcjpwYXNz")).toBe("Basic");
	});

	it("treats a token with no scheme as Raw", () => {
		expect(detectAuthScheme("abc123")).toBe("none");
		expect(detectAuthScheme("")).toBe("none");
	});

	it("needs whitespace after the scheme, so a token that merely starts with the word is Raw", () => {
		expect(detectAuthScheme("Bearerabc")).toBe("none");
		expect(detectAuthScheme("Bearer")).toBe("none");
	});
});

describe("stripAuthScheme", () => {
	it("removes the scheme and every space after it", () => {
		expect(stripAuthScheme("Bearer abc")).toBe("abc");
		expect(stripAuthScheme("bearer   abc")).toBe("abc");
		expect(stripAuthScheme("Basic \tdXNlcjpwYXNz")).toBe("dXNlcjpwYXNz");
	});

	it("leaves a token with no scheme untouched", () => {
		expect(stripAuthScheme("abc123")).toBe("abc123");
		expect(stripAuthScheme("Bearerabc")).toBe("Bearerabc");
	});

	it("strips a scheme-only value to empty", () => {
		expect(stripAuthScheme("Bearer ")).toBe("");
	});
});

describe("applyAuthScheme", () => {
	it("prefixes the token", () => {
		expect(applyAuthScheme("Bearer", "abc")).toBe("Bearer abc");
	});

	it("stores nothing for an empty token, so a bare scheme is never sent", () => {
		expect(applyAuthScheme("Bearer", "")).toBe("");
		expect(applyAuthScheme("Basic", "  ")).toBe("  ");
	});

	it("leaves Raw values untouched", () => {
		expect(applyAuthScheme("none", "Bearer abc")).toBe("Bearer abc");
	});
});

describe("resolveAuthScheme", () => {
	it("detects the scheme until the user picks one", () => {
		expect(resolveAuthScheme("Bearer abc", undefined)).toBe("Bearer");
	});

	it("keeps Raw while the user types a value that starts with a scheme", () => {
		expect(resolveAuthScheme("Bearer ", "none")).toBe("none");
		expect(resolveAuthScheme("Bearer a", "none")).toBe("none");
	});

	it("keeps a picked scheme while no token has been typed yet", () => {
		expect(resolveAuthScheme("", "Basic")).toBe("Basic");
	});

	it("follows the value when it is replaced with one that contradicts the pick", () => {
		expect(resolveAuthScheme("Basic xyz", "Bearer")).toBe("Basic");
		expect(resolveAuthScheme("xyz", "Bearer")).toBe("none");
	});
});

describe("authValueFromToken", () => {
	it("prefixes a typed token with the shown scheme", () => {
		expect(authValueFromToken("Bearer", "abc")).toEqual({ scheme: "Bearer", value: "Bearer abc" });
	});

	it("adopts the scheme of a pasted full value instead of doubling it", () => {
		expect(authValueFromToken("Bearer", "Basic xyz")).toEqual({ scheme: "Basic", value: "Basic xyz" });
		expect(authValueFromToken("Bearer", "bearer xyz")).toEqual({ scheme: "Bearer", value: "Bearer xyz" });
	});

	it("never re-detects in Raw mode", () => {
		expect(authValueFromToken("none", "Bearer ")).toEqual({ scheme: "none", value: "Bearer " });
	});

	it("clears the value when the token is erased", () => {
		expect(authValueFromToken("Bearer", "")).toEqual({ scheme: "Bearer", value: "" });
	});
});

describe("isAuthorizationHeader", () => {
	it("matches the header name case-insensitively and ignores surrounding spaces", () => {
		expect(isAuthorizationHeader(" authorization ")).toBe(true);
		expect(isAuthorizationHeader("Authorization")).toBe(true);
		expect(isAuthorizationHeader("X-Authorization")).toBe(false);
	});
});