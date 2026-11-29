import test from 'node:test';
import assert from 'node:assert/strict';
import { toolArguments, toolSummary, recordToolActivity } from './toolActivity.js';

test('formats structured parameters and old truncated previews', () => {
  const e = { args_view: { query: 'search here', count: 2, options: ['one', 'two'] }, args_truncated: true };
  assert.deepEqual(toolArguments(e).values.options, ['one', 'two']);
  assert.match(toolSummary(e), /query: search here/);
  assert.equal(toolArguments({ args: '{"query": "cut…' }).fallback, '{"query": "cut…');
  assert.deepEqual(toolArguments({ args: '{"limit":3}' }).values, { limit: 3 });
});

test('matches concurrent calls by id and replays without duplication', () => {
  const activity = [], run = { kind: '', chat: 'c2' };
  const start = { run: 1, call_id: 1, tool: 'search', phase: 'start', args_view: { query: 'a' } };
  recordToolActivity(activity, start, run, 10);
  recordToolActivity(activity, { ...start, call_id: 2, args_view: { query: 'b' } }, run, 11);
  recordToolActivity(activity, { ...start, phase: 'end', ok: false, error: 'failed', ms: 42 }, run, 12);
  recordToolActivity(activity, start, run, 13);
  assert.equal(activity.length, 2);
  assert.equal(activity[0].status, 'failed');
  assert.equal(activity[0].error, 'failed');
  assert.equal(activity[1].status, 'running');
  assert.equal(activity[0].chat, 'c2');
});


test('keeps the result preview with the matching tool call', () => {
  const activity = [], run = { kind: '', chat: '' };
  recordToolActivity(activity, { run: 5, call_id: 9, tool: 'search', phase: 'start' }, run);
  recordToolActivity(activity, { run: 5, call_id: 9, tool: 'search', phase: 'end', ok: true, result_preview: 'Two results found' }, run);
  assert.equal(activity[0].result, 'Two results found');
});
