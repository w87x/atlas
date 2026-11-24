import test from 'node:test';
import assert from 'node:assert/strict';
import { timelineDelta, timelineTool, timelineNote } from './runTimeline.js';

const event = (phase, id, more = {}) => ({ run: 42, call_id: id, agent: 'Atlas', tool: 'web_search', phase, ...more });

test('preserves streaming text and structured tool events in order', () => {
  const run = { timeline: [], kind: '', chat: '' };
  timelineDelta(run, { kind: 'thinking', text: 'Looking ' });
  timelineDelta(run, { kind: 'thinking', text: 'now' });
  timelineTool(run, event('start', 1, { args_view: { query: 'orchids', limit: 5 } }));
  timelineDelta(run, { kind: 'content', text: 'Found it.' });
  timelineTool(run, event('end', 1, { ok: true, ms: 250 }));
  timelineNote(run, '⟲ context compacted');
  assert.deepEqual(run.timeline.map((x) => x.kind), ['text', 'tool', 'text', 'note']);
  assert.equal(run.timeline[0].text, 'Looking now');
  assert.equal(run.timeline[1].values.query, 'orchids');
  assert.equal(run.timeline[1].status, 'done');
  assert.equal(run.timeline[1].ms, 250);
  assert.equal(run.timeline[2].text, 'Found it.');
});

test('matches parallel calls and bounds old activity', () => {
  const run = { timeline: [], kind: '', chat: '' };
  timelineTool(run, event('start', 1, { args_view: { query: 'one' } }));
  timelineTool(run, event('start', 2, { args_view: { query: 'two' } }));
  timelineTool(run, event('end', 1, { ok: false, error: 'failed' }));
  assert.equal(run.timeline[0].status, 'failed');
  assert.equal(run.timeline[1].status, 'running');
  for (let i = 0; i < 100; i++) timelineNote(run, `note ${i}`);
  assert.ok(run.timeline.length <= 80);
  timelineDelta(run, { text: 'x'.repeat(5000) });
  assert.equal(run.timeline.at(-1).text.length, 4000);
});
