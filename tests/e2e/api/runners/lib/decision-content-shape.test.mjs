import assert from 'node:assert/strict';
import fs from 'node:fs';
import test from 'node:test';

const collection = JSON.parse(fs.readFileSync(new URL('../../collections/provider-harness.json', import.meta.url), 'utf8'));
const collectionScript = collection.event.find(event => event.listen === 'test').script.exec.join('\n');
// __rn (the request name) is defined above the slice, from pm.info as the collection does.
const contentScript = "var __rn = (pm.info && pm.info.requestName) || '';\n" + collectionScript.slice(
  collectionScript.indexOf('// Only register the content-shape test'),
  collectionScript.indexOf('// Routed-identity response headers'),
);

function contentFailures(body, requestName = 'ordinary request') {
  const failures = [];
  new Function('pm', contentScript)({
    info: { requestName },
    request: { url: { toString: () => 'http://localhost:8080/v1/decisions' } },
    response: {
      code: 200,
      headers: { get: () => 'application/json' },
      json: () => body,
    },
    test: (_name, fn) => { try { fn(); } catch (error) { failures.push(error); } },
    expect: (value) => ({ to: {
      equal: (expected) => assert.equal(value, expected),
      be: { get true() { assert.equal(value, true); } },
    } }),
  });
  return failures;
}

test('decision answers count as response content', () => {
  assert.equal(contentFailures({ answers: { category: { kind: 'choice', value: 'billing' } } }).length, 0);
});

test('empty decision answers still fail the content check', () => {
  assert.equal(contentFailures({ answers: {} }).length, 1);
});

test('an MCP tool result in Responses spelling counts as response content', () => {
  const output = { type: 'function_call_output', call_id: 'call_archive', output: [{ type: 'input_text', text: 'archive below' }] };
  assert.equal(contentFailures(output).length, 0);
  assert.equal(contentFailures({ type: 'function_call_output', call_id: 'c', output: 'ok' }).length, 0);
  assert.equal(contentFailures({ type: 'function_call_output', call_id: 'c', output: [] }).length, 1);
});

test('a live session create counts as response content', () => {
  assert.equal(contentFailures({ session: { id: 'live_1' }, transport: { type: 'webrtc', sdp: 'v=0' } }).length, 0);
  assert.equal(contentFailures({ session: { id: '' }, transport: { type: 'webrtc', sdp: 'v=0' } }).length, 1);
});

test('an explicit no-content row keeps its exemption', () => {
  assert.equal(contentFailures({ answers: {} }, '[NO-CONTENT] refusal').length, 0);
});
