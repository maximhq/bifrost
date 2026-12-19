// JavaScript copies of the MCP harness's Starlark code mode steps.
//
// A folder whose steps run Starlark code mode (a script, a .pyi stub, a python fence) gets the same steps again in
// JavaScript: twinFolder clones them after the Starlark ones, with each Starlark source swapped for its JavaScript
// translation and each Starlark expectation for JavaScript's, between the steps that switch the language to
// "javascript" (and prove it took) and back. A cloned step that still holds Starlark fails the build, so a Starlark
// step cannot be added to a twinned folder without its JavaScript copy; JS_ABSENT names the steps and folders with no
// copy and why. The harness check (mcp-harness.test.mjs) fails on a folder with Starlark steps and neither.

// LANGS is how each language spells what a Starlark step asserts.
export const LANGS = {
  starlark: { name: "starlark", stub: ".pyi", source: ".py", fence: "python", comment: "#", line: "code.star:" },
  javascript: { name: "javascript", stub: ".d.ts", source: ".ts", fence: "typescript", comment: "//", line: "code.js:" },
};

// STARLARK_MARKERS match text only a Starlark step holds: a Starlark script, a .pyi stub path, a python fence, a
// Starlark stub's def line or comment header, a Starlark position or message.
export const STARLARK_MARKERS = [
  /(^|\\n|")result = /,
  /\bdef \w+\(/,
  /hasattr\(/,
  /(^|\\n|")fail\(/,
  /\.pyi\b/,
  /```python/,
  /code\.star:/,
  /# (Total lines|Lines \d|Documentation for|\w[\w.]* (tool|server tools))/,
  /Variable '\w+' is not defined/,
  /undefined: \w/,
];

// STUB_REWRITES turn a Starlark stub or reply expectation into JavaScript's, in order.
export const STUB_REWRITES = [
  [/\.pyi\b/g, ".d.ts"],
  [/\.py\b/g, ".ts"],
  [/```python/g, "```typescript"],
  [/code\.star:/g, "code.js:"],
  [/\bdef (\w+)\(/g, "$1(args:"],
  [/# (Total lines|Lines \d|Documentation for|\w[\w.]* (tool|server tools))/g, "// $1"],
  [/Variable '(\w+)' is not defined\./g, "$1 is not defined."],
  [/undefined: (\w+)/g, "$1 is not defined"],
];

// JS_ABSENT names what has no JavaScript copy and why: a step by "<folder ID> <title>", with a reason that names the
// JavaScript step pinning the nearest behavior; a folder by its ID, as { steps, reason }, where steps lists the title
// of each Starlark step the folder holds, so a step added, removed or replaced there later fails the check instead
// of hiding under the folder's reason. A reason that says "not twinned yet" ends with "nearest: <JavaScript step>", a step the harness holds.
export const JS_ABSENT = {
  "INF-53 result = 1 // 0": "integer division by zero is Infinity in JavaScript, not an error; nearest: INF-53 javascript: a runtime error ends the run with the footer",
  "GO-37": { steps: [], reason: "no script runs: it lists and calls tools directly under load, so the code mode language cannot change its outcome" },
};


// encodings returns s as it reads after n rounds of JSON string escaping, for n from 0 to 4, deepest first: a script
// sent from a pre-request script sits four rounds deep (its request body, the script's string literal, the step and the
// step as text).
function encodings(s) {
  const out = [s];
  for (let i = 0; i < 4; i++) out.push(JSON.stringify(out[out.length - 1]).slice(1, -1));
  return out.reverse();
}

// replaceAll swaps every occurrence of from for to in text, at every depth of JSON escaping.
function replaceEverywhere(text, from, to) {
  const froms = encodings(from);
  const tos = encodings(to);
  for (let i = 0; i < froms.length; i++) text = text.split(froms[i]).join(tos[i]);
  return text;
}

// TWIN_OF opens the description of a JavaScript copy, followed by the name of the Starlark step it twins.
export const TWIN_OF = "twin of: ";

// hasStarlark reports whether text holds a Starlark marker.
export const hasStarlark = (text) => STARLARK_MARKERS.some((re) => re.test(text));

// twinFolder appends the JavaScript copy of f's steps. Steps between the leading "setup:" steps (or the first keepSetup
// steps, or every step before the one titled from, when given) and the trailing "teardown:" steps are cloned (only the ones holding Starlark when only is
// "starlark", plus the steps alsoCopy names by title: the reads of what reached the upstream, which the language
// decides), renamed "<ID> javascript: <title>", with every source in code (a list of [starlark, javascript] pairs)
// and every pair in text swapped, then STUB_REWRITES applied. The trailing teardown steps that delete nothing (a config
// restore, a fault clear) also run before the copies, so the copies start from the state the Starlark steps did. on and
// off are the steps that switch the language to JavaScript and back, off last; reset the steps that reset counters the
// copies count again; extra the JavaScript-only steps that pin what JS_ABSENT names.
export function twinFolder(f, { id, on, off, code = [], text = [], reset = [], extra = [], only = "all", alsoCopy = [], keepSetup, from }) {
  const items = f.item;
  let start = 0;
  if (from !== undefined) {
    start = items.findIndex((item) => item.name === `${id} ${from}`);
    if (start < 0) throw new Error(`${id}: twinFolder found no step "${from}" to copy from`);
  } else if (keepSetup !== undefined) start = keepSetup;
  else while (start < items.length && items[start].name.startsWith(`${id} setup:`)) start++;
  let end = items.length;
  while (end > start && items[end - 1].name.startsWith(`${id} teardown:`)) end--;
  const clones = [];
  for (const item of items.slice(start, end)) {
    const title = item.name.slice(id.length + 1);
    if (JS_ABSENT[`${id} ${title}`]) continue;
    let s = JSON.stringify(item);
    if (only === "starlark" && !hasStarlark(s) && !alsoCopy.includes(title)) continue;
    s = replaceEverywhere(s, `${id} ${title}`, `${id} javascript: ${title}`);
    for (const [from, to] of [...code, ...text]) s = replaceEverywhere(s, from, to);
    for (const [re, to] of STUB_REWRITES) s = s.replace(re, to);
    if (hasStarlark(s)) {
      throw new Error(`${item.name}: its JavaScript copy still holds Starlark; translate it in twinFolder's code or text, or name it in JS_ABSENT`);
    }
    // The copy names the step it twins, so the harness check matches the two however the title was translated.
    clones.push({ ...JSON.parse(s), description: `${TWIN_OF}${item.name}` });
  }
  const tail = items.slice(end);
  const restores = tail.filter((item) => item.request.method !== "DELETE");
  // A folder that copies only its Starlark steps says which steps run in one language only, so a reader of its
  // description learns what the JavaScript half leaves out.
  let description = f.description;
  if (only === "starlark") {
    const once = items.slice(start, end).filter((item) => !clones.some((c) => c.description === `${TWIN_OF}${item.name}`)).map((item) => item.name.slice(id.length + 1));
    if (once.length > 0) description += ` JavaScript repeats only the steps that run Starlark and the reads of what reached the upstream; these run once, since the code mode language does not change them: ${once.join("; ")}.`;
  }
  return { ...f, description, item: [...items.slice(0, end), ...restores, ...on, ...reset, ...clones, ...extra, ...tail, off] };
}
