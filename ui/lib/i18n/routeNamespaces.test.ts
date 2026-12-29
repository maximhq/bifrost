import fs from "node:fs";
import path from "node:path";
import ts from "typescript";
import { describe, expect, it } from "vitest";
import { getAllChunks, getChunkName, resolveSpecsToChunks } from "./catalogChunks";
import { EAGER_NAMESPACES, NAMESPACES } from "./resources";
import { routeNamespaces } from "./routeNamespaces";

const UI_ROOT = path.resolve(__dirname, "../..");
// Same rule as vite.config.mts: the enterprise UI when it is linked in, its fallbacks otherwise.
const ENTERPRISE_ROOT = path.join(
	UI_ROOT,
	fs.existsSync(path.join(UI_ROOT, "app/enterprise")) ? "app/enterprise" : "app/_fallbacks/enterprise",
);
const EAGER_SET = new Set<string>(EAGER_NAMESPACES);
// Dev-only profiler renders untranslated English text and is excluded from production bundles.
const SKIP_DYNAMIC_FILES = new Set(["components/devProfiler.tsx"]);

interface CatalogIndex {
	readonly allKeys: Set<string>;
}

function flattenCatalogKeys(value: unknown, prefix = "", out = new Set<string>()): Set<string> {
	if (value && typeof value === "object" && !Array.isArray(value)) {
		for (const [key, child] of Object.entries(value)) {
			const full = prefix ? `${prefix}.${key}` : key;
			out.add(full);
			flattenCatalogKeys(child, full, out);
		}
	}
	return out;
}

const enCatalogs = new Map<string, CatalogIndex>();
for (const file of fs.readdirSync(path.join(UI_ROOT, "locales/en"))) {
	if (!file.endsWith(".json")) continue;
	const ns = file.slice(0, -5);
	const raw = JSON.parse(fs.readFileSync(path.join(UI_ROOT, "locales/en", file), "utf8")) as Record<string, unknown>;
	enCatalogs.set(ns, { allKeys: flattenCatalogKeys(raw) });
}

function isValidKey(ns: string, candidate: string): boolean {
	const index = enCatalogs.get(ns);
	if (!index || !candidate) return false;
	return index.allKeys.has(candidate) || index.allKeys.has(`${candidate}_other`) || index.allKeys.has(`${candidate}_one`);
}

function resolveImport(fromFile: string, specifier: string): string | null {
	let target: string;
	if (specifier.startsWith("@/")) target = path.join(UI_ROOT, specifier.slice(2));
	else if (specifier.startsWith("@enterprise/")) target = path.join(ENTERPRISE_ROOT, specifier.slice(12));
	else if (specifier.startsWith("@schemas/")) target = path.join(ENTERPRISE_ROOT, "lib/schemas", specifier.slice(9));
	else if (specifier.startsWith(".")) target = path.resolve(path.dirname(fromFile), specifier);
	else return null;

	for (const candidate of [target, `${target}.tsx`, `${target}.ts`, path.join(target, "index.tsx"), path.join(target, "index.ts")]) {
		if (fs.existsSync(candidate) && fs.statSync(candidate).isFile() && /\.(ts|tsx)$/.test(candidate)) return candidate;
	}
	return null;
}

interface DynamicImportEdge {
	readonly target: string;
	readonly declaredSpecs: readonly string[] | null;
}

interface DynamicKeyRef {
	readonly ns: string;
	readonly kind: "keyProp" | "lookupObj" | "localInit" | "fnParam" | "jsxProp" | "unknown";
	readonly target: string;
	readonly idx?: number;
	readonly propName?: string;
	readonly strings?: Set<string>;
	readonly idents?: Set<string>;
	readonly enclosingFnParams?: Array<{ fnName: string; idx: number }>;
	readonly raw: string;
}

interface DeclInfo {
	readonly refs: Set<string>;
	readonly dynamicImports: DynamicImportEdge[];
	readonly used: Map<string, Set<string>>;
	readonly keyProps: Map<string, Set<string>>;
	readonly allStrings: Set<string>;
	readonly callArgs: Map<string, Array<Set<string> | undefined>>;
	readonly jsxProps: Map<string, Map<string, Set<string>>>;
	readonly dynamicRefs: DynamicKeyRef[];
}

interface ParsedModule {
	readonly file: string;
	readonly importBindings: Map<string, { from: string; importedName: string }>;
	readonly exportsMap: Map<string, string | { from: string; importedName: string }>;
	readonly starReExports: string[];
	readonly declInfo: Map<string, DeclInfo>;
	readonly sideEffects: DeclInfo[];
}

const moduleCache = new Map<string, ParsedModule>();

function stringLiteralValue(node: ts.Node | undefined): string | null {
	if (!node) return null;
	if (ts.isStringLiteral(node) || ts.isNoSubstitutionTemplateLiteral(node)) return node.text;
	return null;
}

function unwrapExpr(node: ts.Expression | undefined): ts.Expression | undefined {
	let current = node;
	while (
		current &&
		(ts.isParenthesizedExpression(current) ||
			ts.isAsExpression(current) ||
			ts.isSatisfiesExpression(current) ||
			ts.isNonNullExpression(current))
	) {
		current = current.expression;
	}
	return current;
}

function extractStringArray(expr: ts.Expression | undefined): string[] | null {
	const inner = unwrapExpr(expr);
	if (!inner || !ts.isArrayLiteralExpression(inner)) return null;
	const out: string[] = [];
	for (const el of inner.elements) {
		const val = stringLiteralValue(unwrapExpr(el));
		if (val === null) return null;
		out.push(val);
	}
	return out;
}

function collectStringsAndIdents(root: ts.Node | undefined): { strings: Set<string>; idents: Set<string> } {
	const strings = new Set<string>();
	const idents = new Set<string>();
	const visit = (node: ts.Node) => {
		if (ts.isTypeNode(node)) return;
		if (ts.isStringLiteral(node) || ts.isNoSubstitutionTemplateLiteral(node)) {
			if (node.text) strings.add(node.text);
		} else if (ts.isIdentifier(node)) {
			idents.add(node.text);
		}
		ts.forEachChild(node, visit);
	};
	if (root) visit(root);
	return { strings, idents };
}

function parseModule(file: string): ParsedModule {
	const cached = moduleCache.get(file);
	if (cached) return cached;

	const src = fs.readFileSync(file, "utf8");
	const sf = ts.createSourceFile(file, src, ts.ScriptTarget.Latest, true, file.endsWith(".tsx") ? ts.ScriptKind.TSX : ts.ScriptKind.TS);
	const importBindings = new Map<string, { from: string; importedName: string }>();
	const exportsMap = new Map<string, string | { from: string; importedName: string }>();
	const starReExports: string[] = [];
	const decls = new Map<string, ts.Node[]>();
	const sideEffectStmts: ts.Node[] = [];

	const addDecl = (name: string, node: ts.Node) => {
		let list = decls.get(name);
		if (!list) {
			list = [];
			decls.set(name, list);
		}
		list.push(node);
	};

	for (const stmt of sf.statements) {
		if (ts.isImportDeclaration(stmt) && ts.isStringLiteral(stmt.moduleSpecifier)) {
			if (stmt.importClause?.isTypeOnly) continue;
			const resolved = resolveImport(file, stmt.moduleSpecifier.text);
			if (!resolved) continue;
			const ic = stmt.importClause;
			if (!ic) {
				sideEffectStmts.push(stmt);
			} else {
				if (ic.name) importBindings.set(ic.name.text, { from: resolved, importedName: "default" });
				if (ic.namedBindings) {
					if (ts.isNamespaceImport(ic.namedBindings)) {
						importBindings.set(ic.namedBindings.name.text, { from: resolved, importedName: "*" });
					} else {
						for (const el of ic.namedBindings.elements) {
							if (!el.isTypeOnly) {
								importBindings.set(el.name.text, { from: resolved, importedName: (el.propertyName ?? el.name).text });
							}
						}
					}
				}
			}
			continue;
		}
		if (ts.isExportDeclaration(stmt)) {
			if (stmt.isTypeOnly) continue;
			const resolved =
				stmt.moduleSpecifier && ts.isStringLiteral(stmt.moduleSpecifier) ? resolveImport(file, stmt.moduleSpecifier.text) : null;
			if (resolved) {
				if (!stmt.exportClause) starReExports.push(resolved);
				else if (ts.isNamespaceExport(stmt.exportClause))
					exportsMap.set(stmt.exportClause.name.text, { from: resolved, importedName: "*" });
				else if (ts.isNamedExports(stmt.exportClause)) {
					for (const el of stmt.exportClause.elements) {
						if (!el.isTypeOnly) exportsMap.set(el.name.text, { from: resolved, importedName: (el.propertyName ?? el.name).text });
					}
				}
			} else if (stmt.exportClause && ts.isNamedExports(stmt.exportClause)) {
				for (const el of stmt.exportClause.elements) {
					if (!el.isTypeOnly) exportsMap.set(el.name.text, (el.propertyName ?? el.name).text);
				}
			}
			continue;
		}
		if (ts.isExportAssignment(stmt)) {
			addDecl("__default__", stmt);
			exportsMap.set("default", "__default__");
			continue;
		}
		if (ts.isTypeAliasDeclaration(stmt) || ts.isInterfaceDeclaration(stmt) || ts.isModuleDeclaration(stmt)) continue;

		const mods = ts.canHaveModifiers(stmt) ? ts.getModifiers(stmt) : undefined;
		const isExport = mods?.some((m) => m.kind === ts.SyntaxKind.ExportKeyword);
		const isDefault = mods?.some((m) => m.kind === ts.SyntaxKind.DefaultKeyword);
		if (ts.isFunctionDeclaration(stmt) || ts.isClassDeclaration(stmt) || ts.isEnumDeclaration(stmt)) {
			const name = stmt.name ? stmt.name.text : "__default__";
			addDecl(name, stmt);
			if (isDefault) exportsMap.set("default", name);
			else if (isExport) exportsMap.set(name, name);
		} else if (ts.isVariableStatement(stmt)) {
			for (const d of stmt.declarationList.declarations) {
				const names: string[] = [];
				const collectBinding = (bn: ts.BindingName) => {
					if (ts.isIdentifier(bn)) names.push(bn.text);
					else {
						for (const el of bn.elements) if (ts.isBindingElement(el)) collectBinding(el.name);
					}
				};
				collectBinding(d.name);
				for (const name of names) {
					addDecl(name, d);
					if (isExport) exportsMap.set(name, name);
				}
			}
		} else {
			sideEffectStmts.push(stmt);
		}
	}

	const optionString = (arg: ts.Expression | undefined, key: string): string | null => {
		if (!arg || !ts.isObjectLiteralExpression(arg)) return null;
		for (const p of arg.properties) {
			if (ts.isPropertyAssignment(p) && p.name.getText(sf) === key) return stringLiteralValue(unwrapExpr(p.initializer));
		}
		return null;
	};

	function analyzeSubtree(root: ts.Node, declName: string | null): DeclInfo {
		const refs = new Set<string>();
		const dynamicImports: DynamicImportEdge[] = [];
		const used = new Map<string, Set<string>>();
		const keyProps = new Map<string, Set<string>>();
		const allStrings = new Set<string>();
		const callArgs = new Map<string, Array<Set<string> | undefined>>();
		const jsxProps = new Map<string, Map<string, Set<string>>>();
		const dynamicRefs: DynamicKeyRef[] = [];

		const addUsed = (ns: string, section: string) => {
			if (EAGER_SET.has(ns)) return;
			let set = used.get(ns);
			if (!set) {
				set = new Set();
				used.set(ns, set);
			}
			set.add(section);
		};

		const tScopes: Array<Map<string, { ns: string; keyPrefix: string | null }>> = [new Map()];
		const varScopes: Array<Map<string, { strings: Set<string>; idents: Set<string> }>> = [new Map()];
		const fnStack: Array<{
			name: string | null;
			params: Map<string, { idx: number; propName: string | null }>;
			arrayIter: { strings: Set<string>; idents: Set<string> } | null;
		}> = [];

		const bindT = (name: string, info: { ns: string; keyPrefix: string | null }) => tScopes[tScopes.length - 1].set(name, info);
		const lookupT = (name: string) => {
			for (let i = tScopes.length - 1; i >= 0; i--) {
				const found = tScopes[i].get(name);
				if (found) return found;
			}
			return null;
		};
		const bindVar = (name: string, info: { strings: Set<string>; idents: Set<string> }) => varScopes[varScopes.length - 1].set(name, info);
		const lookupVar = (name: string) => {
			for (let i = varScopes.length - 1; i >= 0; i--) {
				const found = varScopes[i].get(name);
				if (found) return found;
			}
			return null;
		};

		const getParamInfo = (fn: ts.SignatureDeclaration) => {
			const params = new Map<string, { idx: number; propName: string | null }>();
			fn.parameters.forEach((p, idx) => {
				if (ts.isIdentifier(p.name)) params.set(p.name.text, { idx, propName: null });
				else if (ts.isObjectBindingPattern(p.name)) {
					for (const el of p.name.elements) {
						if (ts.isIdentifier(el.name)) {
							params.set(el.name.text, { idx, propName: el.propertyName ? el.propertyName.getText(sf) : el.name.text });
						}
					}
				} else if (ts.isArrayBindingPattern(p.name)) {
					for (const el of p.name.elements) {
						if (ts.isBindingElement(el) && ts.isIdentifier(el.name)) params.set(el.name.text, { idx, propName: null });
					}
				}
			});
			return params;
		};

		// Detect declared sections paired with a dynamic import via loadWithNamespaces(() => import(...), [...])
		// or Promise.all([import(...), ensureNamespaces([...])]).
		const pairedImportSpecs = new Map<ts.CallExpression, readonly string[]>();

		const findDirectImportCall = (node: ts.Node | undefined): ts.CallExpression | null => {
			if (!node) return null;
			let found: ts.CallExpression | null = null;
			const walk = (n: ts.Node) => {
				if (found) return;
				if (ts.isCallExpression(n) && n.expression.kind === ts.SyntaxKind.ImportKeyword) {
					found = n;
					return;
				}
				ts.forEachChild(n, walk);
			};
			walk(node);
			return found;
		};

		const addKeyExpr = (expr: ts.Expression | undefined, ns: string, keyPrefix: string | null) => {
			if (EAGER_SET.has(ns)) return;
			if (keyPrefix) {
				addUsed(ns, keyPrefix.split(".")[0]);
				return;
			}
			const e = unwrapExpr(expr);
			if (!e) {
				addUsed(ns, "*");
				return;
			}
			if (ts.isStringLiteral(e) || ts.isNoSubstitutionTemplateLiteral(e)) {
				if (e.text) addUsed(ns, e.text.split(".")[0]);
				return;
			}
			if (ts.isTemplateExpression(e)) {
				addUsed(ns, e.head.text.includes(".") ? e.head.text.split(".")[0] : "*");
				return;
			}
			if (ts.isConditionalExpression(e)) {
				addKeyExpr(e.whenTrue, ns, keyPrefix);
				addKeyExpr(e.whenFalse, ns, keyPrefix);
				return;
			}
			if (
				ts.isBinaryExpression(e) &&
				(e.operatorToken.kind === ts.SyntaxKind.QuestionQuestionToken || e.operatorToken.kind === ts.SyntaxKind.BarBarToken)
			) {
				addKeyExpr(e.left, ns, keyPrefix);
				addKeyExpr(e.right, ns, keyPrefix);
				return;
			}
			if (ts.isElementAccessExpression(e) || ts.isPropertyAccessExpression(e)) {
				if (ts.isPropertyAccessExpression(e) && /Key$/.test(e.name.text)) {
					dynamicRefs.push({ ns, kind: "keyProp", target: e.name.text, raw: e.getText(sf) });
					return;
				}
				const obj = unwrapExpr(e.expression);
				if (obj && ts.isIdentifier(obj)) {
					dynamicRefs.push({ ns, kind: "lookupObj", target: obj.text, raw: e.getText(sf) });
					return;
				}
			}
			if (ts.isCallExpression(e) && ts.isIdentifier(e.expression)) {
				dynamicRefs.push({ ns, kind: "lookupObj", target: e.expression.text, raw: e.getText(sf) });
				return;
			}
			if (ts.isIdentifier(e)) {
				const resolveEnclosingParams = (idents: Set<string>): Array<{ fnName: string; idx: number }> => {
					const found: Array<{ fnName: string; idx: number }> = [];
					for (const id of idents) {
						for (let j = fnStack.length - 1; j >= 0; j--) {
							const f = fnStack[j];
							const p = f.params.get(id);
							if (p && f.name) {
								found.push({ fnName: f.name, idx: p.idx });
								break;
							}
						}
					}
					return found;
				};
				const local = lookupVar(e.text);
				if (local) {
					dynamicRefs.push({
						ns,
						kind: "localInit",
						target: e.text,
						strings: local.strings,
						idents: local.idents,
						enclosingFnParams: resolveEnclosingParams(local.idents),
						raw: e.getText(sf),
					});
					return;
				}
				for (let i = fnStack.length - 1; i >= 0; i--) {
					const fnInfo = fnStack[i];
					const pInfo = fnInfo.params.get(e.text);
					if (pInfo) {
						if (fnInfo.arrayIter) {
							dynamicRefs.push({
								ns,
								kind: "localInit",
								target: e.text,
								strings: fnInfo.arrayIter.strings,
								idents: fnInfo.arrayIter.idents,
								enclosingFnParams: resolveEnclosingParams(fnInfo.arrayIter.idents),
								raw: e.getText(sf),
							});
							return;
						}
						if (fnInfo.name) {
							dynamicRefs.push({
								ns,
								kind: pInfo.propName ? "jsxProp" : "fnParam",
								target: fnInfo.name,
								idx: pInfo.idx,
								propName: pInfo.propName ?? undefined,
								raw: e.getText(sf),
							});
							return;
						}
					}
				}
				if (/Key$/.test(e.text)) {
					dynamicRefs.push({ ns, kind: "keyProp", target: e.text, raw: e.getText(sf) });
					return;
				}
				dynamicRefs.push({ ns, kind: "lookupObj", target: e.text, raw: e.getText(sf) });
				return;
			}
			dynamicRefs.push({ ns, kind: "unknown", target: "", raw: e.getText(sf) });
		};

		const visit = (node: ts.Node) => {
			if (ts.isTypeNode(node) || ts.isTypeParameterDeclaration(node)) return;
			if (ts.isIdentifier(node)) refs.add(node.text);
			if (ts.isStringLiteral(node) || ts.isNoSubstitutionTemplateLiteral(node)) {
				if (node.text) allStrings.add(node.text);
			}
			if (ts.isPropertyAssignment(node)) {
				const propName = node.name.getText(sf).replace(/["']/g, "");
				if (/Key$/.test(propName)) {
					const val = stringLiteralValue(unwrapExpr(node.initializer));
					if (val) {
						let set = keyProps.get(propName);
						if (!set) {
							set = new Set();
							keyProps.set(propName, set);
						}
						set.add(val);
					}
				}
			}

			// Detect loadWithNamespaces(() => import("..."), [...])
			if (ts.isCallExpression(node) && ts.isIdentifier(node.expression) && node.expression.text === "loadWithNamespaces") {
				const importCall = findDirectImportCall(node.arguments[0]);
				const specs = extractStringArray(node.arguments[1]);
				if (importCall && specs) pairedImportSpecs.set(importCall, specs);
			}
			// Detect Promise.all([import("..."), ensureNamespaces([...])])
			if (
				ts.isCallExpression(node) &&
				node.expression.getText(sf) === "Promise.all" &&
				node.arguments[0] &&
				ts.isArrayLiteralExpression(node.arguments[0])
			) {
				let importCall: ts.CallExpression | null = null;
				let specs: string[] | null = null;
				for (const el of node.arguments[0].elements) {
					if (ts.isCallExpression(el) && el.expression.kind === ts.SyntaxKind.ImportKeyword) importCall = el;
					if (ts.isCallExpression(el) && ts.isIdentifier(el.expression) && el.expression.text === "ensureNamespaces") {
						specs = extractStringArray(el.arguments[0]);
					}
				}
				if (importCall && specs) pairedImportSpecs.set(importCall, specs);
			}

			if (ts.isCallExpression(node) && node.expression.kind === ts.SyntaxKind.ImportKeyword && node.arguments[0]) {
				const spec = stringLiteralValue(node.arguments[0]);
				if (spec) {
					const resolved = resolveImport(file, spec);
					if (resolved) {
						dynamicImports.push({ target: resolved, declaredSpecs: pairedImportSpecs.get(node) ?? null });
					}
				}
			}

			if (ts.isCallExpression(node) && ts.isIdentifier(node.expression)) {
				const cname = node.expression.text;
				node.arguments.forEach((arg, idx) => {
					const a = unwrapExpr(arg);
					const val = stringLiteralValue(a);
					if (val) {
						let arr = callArgs.get(cname);
						if (!arr) {
							arr = [];
							callArgs.set(cname, arr);
						}
						let set = arr[idx];
						if (!set) {
							set = new Set();
							arr[idx] = set;
						}
						set.add(val);
					} else if (a && ts.isIdentifier(a)) {
						let arr = callArgs.get(cname);
						if (!arr) {
							arr = [];
							callArgs.set(cname, arr);
						}
						let set = arr[idx];
						if (!set) {
							set = new Set();
							arr[idx] = set;
						}
						set.add(`__REF__:${a.text}`);
					}
				});
			}

			if (ts.isJsxOpeningElement(node) || ts.isJsxSelfClosingElement(node)) {
				const tag = node.tagName.getText(sf);
				for (const p of node.attributes.properties) {
					if (ts.isJsxAttribute(p) && p.initializer) {
						const propName = p.name.getText(sf);
						const val = ts.isStringLiteral(p.initializer)
							? p.initializer.text
							: ts.isJsxExpression(p.initializer)
								? stringLiteralValue(unwrapExpr(p.initializer.expression))
								: null;
						if (val) {
							let propMap = jsxProps.get(tag);
							if (!propMap) {
								propMap = new Map();
								jsxProps.set(tag, propMap);
							}
							let set = propMap.get(propName);
							if (!set) {
								set = new Set();
								propMap.set(propName, set);
							}
							set.add(val);
						}
					}
				}
			}

			const isFn = ts.isFunctionLike(node);
			const isScope = ts.isBlock(node) || isFn;
			if (isScope) {
				tScopes.push(new Map());
				varScopes.push(new Map());
			}
			if (isFn) {
				let fnName: string | null = null;
				let arrayIter: { strings: Set<string>; idents: Set<string> } | null = null;
				if ((ts.isFunctionDeclaration(node) || ts.isFunctionExpression(node)) && node.name) fnName = node.name.text;
				else if (ts.isVariableDeclaration(node.parent) && ts.isIdentifier(node.parent.name)) fnName = node.parent.name.text;
				else if (node === root && declName) fnName = declName;

				if (
					ts.isCallExpression(node.parent) &&
					ts.isPropertyAccessExpression(node.parent.expression) &&
					["map", "forEach", "filter", "flatMap"].includes(node.parent.expression.name.text)
				) {
					const recv = unwrapExpr(node.parent.expression.expression);
					if (recv && ts.isIdentifier(recv)) {
						arrayIter = lookupVar(recv.text) ?? { strings: new Set(), idents: new Set([recv.text]) };
					} else if (recv && ts.isCallExpression(recv) && ts.isIdentifier(recv.expression)) {
						arrayIter = { strings: new Set(), idents: new Set([recv.expression.text]) };
					} else if (recv && ts.isArrayLiteralExpression(recv)) {
						arrayIter = collectStringsAndIdents(recv);
					}
				}
				fnStack.push({ name: fnName, params: getParamInfo(node), arrayIter });
			}

			if (ts.isVariableDeclaration(node) && node.initializer) {
				if (ts.isCallExpression(node.initializer) && node.initializer.expression.getText(sf) === "useTranslation") {
					const ns = stringLiteralValue(node.initializer.arguments[0]) ?? "common";
					const keyPrefix = optionString(node.initializer.arguments[1], "keyPrefix");
					if (keyPrefix) addUsed(ns, keyPrefix.split(".")[0]);
					if (ts.isObjectBindingPattern(node.name)) {
						for (const el of node.name.elements) {
							const prop = el.propertyName ? el.propertyName.getText(sf) : el.name.getText(sf);
							if (prop === "t" && ts.isIdentifier(el.name)) bindT(el.name.text, { ns, keyPrefix });
						}
					}
				} else if (
					ts.isCallExpression(node.initializer) &&
					node.initializer.expression.getText(sf) === "i18n.t.bind" &&
					ts.isIdentifier(node.name)
				) {
					bindT(node.name.text, { ns: "common", keyPrefix: null });
				} else if (node !== root) {
					const info = collectStringsAndIdents(node.initializer);
					const bindNames = (bn: ts.BindingName) => {
						if (ts.isIdentifier(bn)) bindVar(bn.text, info);
						else for (const el of bn.elements) if (ts.isBindingElement(el)) bindNames(el.name);
					};
					bindNames(node.name);
				}
			}

			if (ts.isCallExpression(node)) {
				const callee = node.expression.getText(sf);
				if (callee === "i18n.t") {
					addKeyExpr(node.arguments[0], optionString(node.arguments[1], "ns") ?? "common", null);
				} else if (callee === "msg") {
					addKeyExpr(node.arguments[0], "common", null);
				} else if (ts.isIdentifier(node.expression)) {
					const info = lookupT(node.expression.text);
					if (info) {
						const nsOpt = optionString(node.arguments[1], "ns");
						addKeyExpr(node.arguments[0], nsOpt ?? info.ns, nsOpt ? null : info.keyPrefix);
					}
				}
			}

			if ((ts.isJsxOpeningElement(node) || ts.isJsxSelfClosingElement(node)) && node.tagName.getText(sf) === "Trans") {
				const attr = (name: string) =>
					node.attributes.properties.find((p): p is ts.JsxAttribute => ts.isJsxAttribute(p) && p.name.getText(sf) === name)?.initializer;
				let ns = "common";
				let keyPrefix: string | null = null;
				const tAttr = attr("t");
				if (tAttr && ts.isJsxExpression(tAttr) && tAttr.expression && ts.isIdentifier(tAttr.expression)) {
					const info = lookupT(tAttr.expression.text);
					if (info) {
						ns = info.ns;
						keyPrefix = info.keyPrefix;
					}
				}
				const nsAttr = attr("ns");
				if (nsAttr) {
					const val = ts.isStringLiteral(nsAttr)
						? nsAttr.text
						: ts.isJsxExpression(nsAttr)
							? stringLiteralValue(unwrapExpr(nsAttr.expression))
							: null;
					if (val) {
						ns = val;
						keyPrefix = null;
					}
				}
				const keyAttr = attr("i18nKey");
				if (keyAttr) {
					const expr = ts.isJsxExpression(keyAttr) ? keyAttr.expression : keyAttr;
					addKeyExpr(expr, ns, keyPrefix);
				}
			}

			ts.forEachChild(node, visit);
			if (isFn) fnStack.pop();
			if (isScope) {
				tScopes.pop();
				varScopes.pop();
			}
		};

		visit(root);
		return { refs, dynamicImports, used, keyProps, allStrings, callArgs, jsxProps, dynamicRefs };
	}

	const declInfo = new Map<string, DeclInfo>();
	for (const [name, nodes] of decls) {
		const combined: DeclInfo = {
			refs: new Set(),
			dynamicImports: [],
			used: new Map(),
			keyProps: new Map(),
			allStrings: new Set(),
			callArgs: new Map(),
			jsxProps: new Map(),
			dynamicRefs: [],
		};
		for (const n of nodes) {
			const analyzed = analyzeSubtree(n, name);
			for (const r of analyzed.refs) combined.refs.add(r);
			combined.dynamicImports.push(...analyzed.dynamicImports);
			for (const s of analyzed.allStrings) combined.allStrings.add(s);
			for (const [ns, secs] of analyzed.used) {
				let set = combined.used.get(ns);
				if (!set) {
					set = new Set();
					combined.used.set(ns, set);
				}
				for (const sec of secs) set.add(sec);
			}
			for (const [prop, vals] of analyzed.keyProps) {
				let set = combined.keyProps.get(prop);
				if (!set) {
					set = new Set();
					combined.keyProps.set(prop, set);
				}
				for (const val of vals) set.add(val);
			}
			for (const [fn, arr] of analyzed.callArgs) {
				let out = combined.callArgs.get(fn);
				if (!out) {
					out = [];
					combined.callArgs.set(fn, out);
				}
				arr.forEach((vals, idx) => {
					if (!vals) return;
					let set = out[idx];
					if (!set) {
						set = new Set();
						out[idx] = set;
					}
					for (const v of vals) set.add(v);
				});
			}
			for (const [tag, map] of analyzed.jsxProps) {
				let out = combined.jsxProps.get(tag);
				if (!out) {
					out = new Map();
					combined.jsxProps.set(tag, out);
				}
				for (const [p, vals] of map) {
					let set = out.get(p);
					if (!set) {
						set = new Set();
						out.set(p, set);
					}
					for (const v of vals) set.add(v);
				}
			}
			combined.dynamicRefs.push(...analyzed.dynamicRefs);
		}
		declInfo.set(name, combined);
	}

	const parsed: ParsedModule = {
		file,
		importBindings,
		exportsMap,
		starReExports,
		declInfo,
		sideEffects: sideEffectStmts.map((stmt) => analyzeSubtree(stmt, null)),
	};
	moduleCache.set(file, parsed);
	return parsed;
}

function collectStringsForDecl(file: string, declName: string, visited = new Set<string>()): Set<string> {
	const key = `${file}#${declName}`;
	if (visited.has(key)) return new Set();
	visited.add(key);
	const mod = parseModule(file);
	const out = new Set<string>();
	const info = mod.declInfo.get(declName);
	if (info) {
		for (const s of info.allStrings) out.add(s);
		for (const ref of info.refs) {
			if (mod.declInfo.has(ref)) {
				for (const s of collectStringsForDecl(file, ref, visited)) out.add(s);
			}
			const imp = mod.importBindings.get(ref);
			if (imp) {
				const targetMod = parseModule(imp.from);
				const exp = targetMod.exportsMap.get(imp.importedName);
				if (typeof exp === "string") {
					for (const s of collectStringsForDecl(imp.from, exp, visited)) out.add(s);
				}
			}
		}
	} else {
		const imp = mod.importBindings.get(declName);
		if (imp) {
			const targetMod = parseModule(imp.from);
			const exp = targetMod.exportsMap.get(imp.importedName);
			if (typeof exp === "string") {
				for (const s of collectStringsForDecl(imp.from, exp, visited)) out.add(s);
			}
		}
	}
	return out;
}

interface LazyBoundary {
	readonly fromFile: string;
	readonly targetFile: string;
	readonly declaredSpecs: readonly string[];
}

interface GraphUsage {
	readonly sectionsByNs: Map<string, Set<string>>;
	readonly lazyBoundaries: LazyBoundary[];
}

function collectGraphUsage(entryFiles: readonly string[]): GraphUsage {
	const visitedDecls = new Set<string>();
	const visitedSideEffects = new Set<string>();
	const visitedInfos: Array<{ file: string; info: DeclInfo }> = [];
	const sectionsByNs = new Map<string, Set<string>>();
	const lazyBoundaries: LazyBoundary[] = [];
	const seenBoundaries = new Set<string>();

	const addUsed = (ns: string, section: string) => {
		if (EAGER_SET.has(ns)) return;
		let set = sectionsByNs.get(ns);
		if (!set) {
			set = new Set();
			sectionsByNs.set(ns, set);
		}
		set.add(section);
	};

	const queue: Array<{ file: string; exportName: string }> = entryFiles.map((file) => ({ file, exportName: "*" }));
	while (queue.length > 0) {
		const next = queue.shift();
		if (!next) break;
		const { file, exportName } = next;
		const mod = parseModule(file);

		const enqueueLocal = (targetFile: string, localName: string) => {
			const key = `${targetFile}#${localName}`;
			if (visitedDecls.has(key)) return;
			visitedDecls.add(key);
			const info = parseModule(targetFile).declInfo.get(localName);
			if (info) processInfo(targetFile, info);
		};

		const processInfo = (ownerFile: string, info: DeclInfo) => {
			visitedInfos.push({ file: ownerFile, info });
			for (const [ns, secs] of info.used) {
				for (const sec of secs) addUsed(ns, sec);
			}
			for (const edge of info.dynamicImports) {
				const relTarget = path.relative(UI_ROOT, edge.target);
				if (SKIP_DYNAMIC_FILES.has(relTarget)) continue;
				if (edge.declaredSpecs) {
					const boundaryKey = `${ownerFile}->${edge.target}`;
					if (!seenBoundaries.has(boundaryKey)) {
						seenBoundaries.add(boundaryKey);
						lazyBoundaries.push({ fromFile: ownerFile, targetFile: edge.target, declaredSpecs: edge.declaredSpecs });
					}
				} else {
					queue.push({ file: edge.target, exportName: "*" });
				}
			}
			const ownerMod = parseModule(ownerFile);
			for (const ref of info.refs) {
				if (ownerMod.declInfo.has(ref)) enqueueLocal(ownerFile, ref);
				const imp = ownerMod.importBindings.get(ref);
				if (imp) queue.push({ file: imp.from, exportName: imp.importedName });
			}
		};

		if (!visitedSideEffects.has(file)) {
			visitedSideEffects.add(file);
			for (const se of mod.sideEffects) processInfo(file, se);
		}

		if (exportName === "*") {
			for (const localName of mod.declInfo.keys()) enqueueLocal(file, localName);
			for (const target of mod.exportsMap.values()) {
				if (typeof target === "object") queue.push({ file: target.from, exportName: target.importedName });
			}
			for (const sr of mod.starReExports) queue.push({ file: sr, exportName: "*" });
		} else if (mod.exportsMap.has(exportName)) {
			const target = mod.exportsMap.get(exportName);
			if (typeof target === "string") enqueueLocal(file, target);
			else if (target) queue.push({ file: target.from, exportName: target.importedName });
		} else {
			for (const sr of mod.starReExports) queue.push({ file: sr, exportName });
		}
	}

	for (const { file, info } of visitedInfos) {
		for (const dr of info.dynamicRefs) {
			const candidates = new Set<string>();
			if (dr.kind === "keyProp") {
				for (const vi of visitedInfos) {
					const vals = vi.info.keyProps.get(dr.target);
					if (vals) for (const v of vals) candidates.add(v);
				}
			} else if (dr.kind === "lookupObj") {
				for (const s of collectStringsForDecl(file, dr.target)) candidates.add(s);
			} else if (dr.kind === "localInit") {
				if (dr.strings) for (const s of dr.strings) candidates.add(s);
				if (dr.idents) {
					for (const id of dr.idents) {
						for (const s of collectStringsForDecl(file, id)) candidates.add(s);
					}
				}
				if (dr.enclosingFnParams) {
					for (const { fnName, idx } of dr.enclosingFnParams) {
						for (const vi of visitedInfos) {
							const vals = vi.info.callArgs.get(fnName)?.[idx];
							if (!vals) continue;
							for (const v of vals) {
								if (v.startsWith("__REF__:")) {
									for (const s of collectStringsForDecl(vi.file, v.slice(8))) candidates.add(s);
								} else {
									candidates.add(v);
								}
							}
						}
					}
				}
			} else if (dr.kind === "fnParam" && dr.idx !== undefined) {
				for (const vi of visitedInfos) {
					const arr = vi.info.callArgs.get(dr.target);
					const vals = arr?.[dr.idx];
					if (vals) {
						for (const v of vals) {
							if (v.startsWith("__REF__:")) {
								for (const s of collectStringsForDecl(vi.file, v.slice(8))) candidates.add(s);
							} else {
								candidates.add(v);
							}
						}
					}
				}
			} else if (dr.kind === "jsxProp" && dr.propName) {
				for (const vi of visitedInfos) {
					const vals = vi.info.jsxProps.get(dr.target)?.get(dr.propName);
					if (vals) for (const v of vals) candidates.add(v);
				}
			}

			let matched = 0;
			for (const candidate of candidates) {
				if (isValidKey(dr.ns, candidate)) {
					addUsed(dr.ns, candidate.split(".")[0]);
					matched++;
				}
			}
			// Conservative fallback: any dynamic key expression that cannot be resolved statically
			// requires the entire namespace.
			if (matched === 0) addUsed(dr.ns, "*");
		}
	}

	return { sectionsByNs, lazyBoundaries };
}

function requiredChunksForUsage(sectionsByNs: Map<string, Set<string>>): Set<string> {
	const chunks = new Set<string>();
	for (const [ns, sections] of sectionsByNs) {
		if (sections.has("*")) {
			for (const chunk of getAllChunks(ns)) chunks.add(`${ns}/${chunk}`);
		} else {
			for (const sec of sections) chunks.add(`${ns}/${getChunkName(ns, sec)}`);
		}
	}
	return chunks;
}

function findRouteLayouts(dir: string, out: string[] = []): string[] {
	for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
		const full = path.join(dir, entry.name);
		if (entry.isDirectory()) {
			if (entry.name === "_fallbacks" || entry.name === "enterprise") continue;
			findRouteLayouts(full, out);
		} else if (entry.name === "layout.tsx") {
			out.push(full);
		}
	}
	return out;
}

describe("routeNamespaces", () => {
	it("maps known routes to section specs and unlisted routes to all namespaces", () => {
		expect(routeNamespaces("/login")).toEqual(["login"]);
		expect(routeNamespaces("/oauth/consent")).toEqual(["login"]);
		expect(routeNamespaces("/workspace/providers/")).toContain("models/providers");
		expect(routeNamespaces("/workspace/providers/")).not.toContain("models/routing");
		expect(routeNamespaces("/workspace/config/mcp-gateway")).toContain("mcp/registry");
		expect(routeNamespaces("/workspace/config/mcp-gateway")).toContain("config/mcpSettings");
		expect(routeNamespaces("/workspace/dashboard")).toContain("observability/dashboard");
		expect(routeNamespaces("/workspace/dashboard")).not.toContain("models/providers");
		expect(routeNamespaces("/workspace/logs")).toContain("observability/logs");
		expect(routeNamespaces("/workspace/plugins")).toEqual(NAMESPACES);
		expect(routeNamespaces("/workspace/home")).toEqual(NAMESPACES);
		expect(routeNamespaces("/workspace/")).toEqual([]);
		expect(routeNamespaces("/pprof")).toEqual([]);
	});

	it("covers every namespace section used by every route and its shared shell, plus lazy-loaded sheets", () => {
		const layouts = findRouteLayouts(path.join(UI_ROOT, "app")).sort();
		expect(layouts.length).toBeGreaterThan(50);

		const clientLayout = path.join(UI_ROOT, "app/clientLayout.tsx");
		const failures: string[] = [];
		const verifiedLazyBoundaries = new Map<string, LazyBoundary>();
		const addBoundaries = (boundaries: readonly LazyBoundary[]) => {
			for (const boundary of boundaries) {
				const key = `${boundary.fromFile}->${boundary.targetFile}`;
				if (!verifiedLazyBoundaries.has(key)) verifiedLazyBoundaries.set(key, boundary);
			}
		};

		for (const layoutFile of layouts) {
			const routePath = `/${path.relative(path.join(UI_ROOT, "app"), path.dirname(layoutFile)).replace(/\\/g, "/")}`;
			if (routePath === "/workspace") continue;

			const entryFiles = routePath.startsWith("/workspace/") ? [layoutFile, clientLayout] : [layoutFile];
			const { sectionsByNs, lazyBoundaries } = collectGraphUsage(entryFiles);
			const required = requiredChunksForUsage(sectionsByNs);
			const covered = new Set(resolveSpecsToChunks(routeNamespaces(routePath)).map((t) => `${t.namespace}/${t.chunk}`));

			const missing = [...required].filter((chunk) => !covered.has(chunk)).sort();
			if (missing.length > 0) {
				failures.push(`${routePath}: missing [${missing.join(", ")}]`);
			}

			addBoundaries(lazyBoundaries);
		}

		// Every lazy component that opts out of the parent route's initial load via loadWithNamespaces
		// or Promise.all([import(...), ensureNamespaces(...)]) must declare every chunk its own graph needs.
		// A Map's iterator also visits entries added while it runs, so lazy components inside lazy components are checked too.
		for (const boundary of verifiedLazyBoundaries.values()) {
			const { sectionsByNs, lazyBoundaries } = collectGraphUsage([boundary.targetFile]);
			addBoundaries(lazyBoundaries);
			const required = requiredChunksForUsage(sectionsByNs);
			const declared = new Set(resolveSpecsToChunks(boundary.declaredSpecs).map((t) => `${t.namespace}/${t.chunk}`));
			const missing = [...required].filter((chunk) => !declared.has(chunk)).sort();
			if (missing.length > 0) {
				failures.push(
					`lazy ${path.relative(UI_ROOT, boundary.targetFile)} (from ${path.relative(UI_ROOT, boundary.fromFile)}): missing [${missing.join(", ")}]`,
				);
			}
		}

		expect(failures).toEqual([]);
	}, 30_000);

	it("conservatively requires every chunk of a namespace when a section cannot be resolved statically", () => {
		const usage = new Map<string, Set<string>>([["models", new Set(["*"])]]);
		const required = requiredChunksForUsage(usage);
		for (const chunk of getAllChunks("models")) {
			expect(required.has(`models/${chunk}`)).toBe(true);
		}
	});
});