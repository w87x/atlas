// Structured previews are deliberately bounded by the server. Old servers only send args,
// which may already have been truncated in the middle of JSON.
export function toolArguments(event) {
  if (event.args_view && typeof event.args_view === 'object' && !Array.isArray(event.args_view)) return { values: event.args_view, fallback: '', truncated: !!event.args_truncated };
  const raw = String(event.args || '').trim();
  if (!raw) return { values: {}, fallback: '', truncated: false };
  try {
    const values = JSON.parse(raw);
    if (values && typeof values === 'object' && !Array.isArray(values)) return { values, fallback: '', truncated: false };
  } catch { /* old, truncated previews remain readable */ }
  return { values: null, fallback: raw, truncated: true };
}
export function displayValue(value) {
  if (typeof value === 'string') return value || '“”';
  if (value === null) return 'null';
  if (typeof value === 'object') return JSON.stringify(value, null, 2);
  return String(value);
}
export function toolSummary(event) {
  const { values, fallback, truncated } = toolArguments(event);
  if (!values) return fallback;
  const entries = Object.entries(values);
  const summary = entries.slice(0, 3).map(([k, v]) => `${k}: ${displayValue(v).replace(/\s+/g, ' ')}`).join(' · ');
  return summary + (entries.length > 3 || truncated ? ' …' : '');
}

// call_id distinguishes concurrent invocations of the same tool. For an older server, fall
// back to the most recent still-running call so it can at least show an outcome.
export function recordToolActivity(activity, event, run, now = Date.now()) {
  const id = event.call_id;
  let item = id != null ? activity.find((a) => a.kind === 'tool' && a.run === event.run && a.callId === id) : null;
  if (!item && id == null && event.phase !== 'start') item = [...activity].reverse().find((a) => a.kind === 'tool' && a.run === event.run && a.tool === event.tool && a.status === 'running');
  if (!item) {
    item = { kind: 'tool', agent: event.agent, run: event.run, runKind: run.kind || '', chat: run.chat, tool: event.tool, callId: id, ts: now, status: 'running', ...toolArguments(event) };
    activity.push(item);
    if (activity.length > 300) activity.splice(0, activity.length - 300);
  } else if (event.phase === 'start') Object.assign(item, toolArguments(event));
  if (event.phase === 'end') { item.status = event.ok === false ? 'failed' : 'done'; item.error = event.error || ''; item.result = event.result_preview || ''; item.ms = event.ms; }
  if (event.phase === 'denied' || event.phase === 'skipped') { item.status = event.phase; item.error = event.error || ''; }
  if (event.repaired) item.repaired = true;
  return item;
}
