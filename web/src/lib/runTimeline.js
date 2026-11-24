import { recordToolActivity } from './toolActivity.js';

const MAX_TEXT = 4000;
const MAX_ITEMS = 80;

function trimTimeline(items) {
  let chars = items.reduce((n, item) => n + (item.kind === 'text' ? item.text.length : 0), 0);
  while (items.length && (items.length > MAX_ITEMS || chars > MAX_TEXT)) {
    const first = items[0];
    if (items.length <= MAX_ITEMS && first.kind === 'text' && first.text.length > chars - MAX_TEXT) {
      first.text = first.text.slice(chars - MAX_TEXT);
      break;
    }
    if (first.kind === 'text') chars -= first.text.length;
    items.shift();
  }
}

// Keep text and tool calls in the order they arrived, without turning arguments back into text.
export function timelineDelta(run, event) {
  const text = event.kind === 'break' ? '\n' : String(event.text || '');
  if (!text) return;
  const last = run.timeline.at(-1);
  if (last?.kind === 'text') last.text += text;
  else run.timeline.push({ kind: 'text', text });
  trimTimeline(run.timeline);
}
export function timelineTool(run, event) {
  recordToolActivity(run.timeline, event, run);
  trimTimeline(run.timeline);
}
export function timelineNote(run, text) {
  run.timeline.push({ kind: 'note', text });
  trimTimeline(run.timeline);
}
