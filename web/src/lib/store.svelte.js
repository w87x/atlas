// Global reactive state. One WebSocket feeds this; pages read it and call `call()` for RPC.
import { untrack } from 'svelte';
import { FA } from './icons.js';
import { connect, on, onOpen, onConnState, rpc, setRpcGuard, forceReconnect } from './ws.js';
import { mergeChatHistory } from './chatHistory.js';
import { recordToolActivity, toolSummary } from './toolActivity.js';
import { timelineDelta, timelineTool, timelineNote } from './runTimeline.js';

const lsGet = (k, d) => { try { const v = localStorage.getItem(k); return v === null ? d : JSON.parse(v); } catch { return d; } };
const lsSet = (k, v) => { try { localStorage.setItem(k, JSON.stringify(v)); } catch {} };
let chatListRequest = 0;
let projectListRequest = 0;
let chatViewVersion = 0;

export const S = $state({
  conn: 'connecting',
  startup: null, // {state, elapsed_ms, stages:[{name,detail,state,ms}], error} while the backend is starting
  connMeta: {}, // { attempt, nextRetryAt } — see ws.js's onConnState
  lastConn: null, // { addr, at } of the last remote device to connect — see StatusBar's hover tooltip
  status: null,
  page: lsGet('assistant.page', 'today'),
  memoryBank: 0, // set before go('memory') to open the Memory page on that bank
  navOpen: lsGet('assistant.navOpen', true),
  widgetOpen: lsGet('assistant.widgetOpen', true),
  chat: [],
  runs: {}, // run id → live run
  chats: [], // the user's web chats (main first); see loadChats
  projects: [], // project banks with chat visibility and usage counts
  chatTopic: lsGet('assistant.chatTopic', ''), // the chat shown on the Chat page ('' = main)
  chatBusy: {}, // topic -> an Atlas turn is running in that chat
  chatUnread: {}, // topic -> new messages seen while another chat was open
  chatRead: lsGet('assistant.chatRead', {}), // topic -> id of the last message the user has seen
  asks: [], // pending questions/confirmations
  models: null, // {models, lists} for pickers
  toasts: [],
  confirm: null,
  selectedTool: null, // tool name shown in the tools sidebar
  selectedTask: null, // task id to open in the Tasks page's detail modal (set before go('tasks'))
  reader: { open: false, id: null }, // the full-screen briefing reader
  focusAsk: null, // a pending ask id to scroll to when its ref routes to Today (see openRef's "ask:" family)
  briefRev: 0, // bumped when the reader changes a briefing, so other views reload
  narrow: false, // phone layout in use (set by App)
  autonomyTab: null, // tab the Autonomy page should open on (set before go('autonomy'))
  openBriefing: null, // briefing id to open for reading on arrival
  learnFile: null, // inbox file the Memory page should open in its "learn from document" dialog
  selectedFact: null, // memory fact id to open (set before go('memory'), e.g. from the search palette)
  wallOpen: false, // full-screen thinking wall — see ThinkingWall.svelte
  searchOpen: false, // universal search palette (Cmd+K) — see CommandPalette.svelte
  quickChatOpen: false, // send-a-message-from-anywhere overlay (Cmd+J) — see QuickChat.svelte
  shortcutsOpen: false, // keyboard shortcuts cheatsheet (Cmd+/) — see ShortcutsHelp.svelte
  notifs: { items: [], unread: 0 },
  llm: { active: 0, down: false, reason: '' }, // model calls in flight (any caller)
  paused: [], // tools the pain reflex has cut off for everyone: { tool, until, last }
  peekRun: null, // run whose live view is open (held by reference, so it outlives its removal from `runs`)
  onboardingOpen: false,
  userName: '', // the name from Settings → General: what the chat calls you
  refresh: 0, // bumped when a page should reload its data
  activity: [], // assistant activity feed (tool events) for the chat's activity mode
  activityMode: (() => { const m = lsGet('assistant.activity', 'verbose'); return m === 'tools' ? 'verbose' : m === 'off' ? 'verbose' : m; })(), // quiet | verbose ('tools' merged into verbose: tool activity now renders inline; 'off' from an older install reads as verbose)
  editor: { editor: true, taken: true }, // this tab may change things; other tabs are read-only (single-user app)
  tools: null, // tool catalog cache
  skills: null,
});

export function setActivityMode(m) { S.activityMode = m; lsSet('assistant.activity', m); }
function pushActivity(a) { S.activity.push({ ts: Date.now(), ...a }); if (S.activity.length > 300) S.activity.splice(0, S.activity.length - 300); }

// Methods a view-only tab may still call: everything that only reads. Unknown methods are refused, so a
// newly added writing RPC is safe by default.
const READ_ONLY_OK = new Set(`app.state artifacts.list bookmarks.list briefings.list
  browser.status chat.commands chat.history chats.list core.list downloads.list editor.claim elevenlabs.status fs.browse
  lists.list llm.check logs.list mcp.list memory.banks memory.entity_facts memory.entity_graph memory.export memory.fact
  memory.facts memory.find memory.full_graph memory.graph memory.links memory.ops memory.review
  memory.stats models.list notifications.list obsidian.status ops.dashboard plugins.get
  plugins.info plugins.list plugins.status processes.list processes.log projects.list providers.list roles.get runs.snapshot search.all settings.get
  setup.info shortcuts.list skills.get skills.hubs skills.list skills.usage tasks.get tasks.list
  telegram.status today.get tools.list tools.arm_suggestions trackers.list trackers.get todos.list llm.health breaker.list core.list`.split(/\s+/));
setRpcGuard(async (method) => {
  if (S.editor.editor || READ_ONLY_OK.has(method)) return '';
  // a write from this tab means the user is acting here: this is the active window, so take
  // editorship instead of refusing. The claim's broadcast arrives before its response, so by
  // the time we re-check, this tab already is the editor and the write goes through.
  await seizeEditor();
  if (S.editor.editor) return '';
  return 'This tab is view-only — another window is the master, and taking over did not go through. Check the connection, or use the badge in the corner.';
});
export function takeOver() { return rpc('editor.claim'); }
// The active window seizes editorship: one claim in flight no matter how many writes or focuses
// triggered it — the server grants the claim to whoever asks, and tells every other window.
let seizing = null;
export function seizeEditor() {
  if (!seizing) seizing = rpc('editor.claim')
    .then(() => { if (!S.editor.editor) S.editor = { editor: true, taken: true }; toast('This window is now the master'); })
    .catch(() => {})
    .finally(() => { seizing = null; });
  return seizing;
}
// A keyboard shortcut that writes (e.g. quick chat) is a deliberate "I want to act from here" — same
// intent as clicking the view-only badge, so it should just take over rather than refuse with an error.
export async function ensureMaster() { if (!S.editor.editor) await takeOver(); }
export function go(page) { S.page = page; lsSet('assistant.page', page); }
export function toggleNav() { S.navOpen = !S.navOpen; lsSet('assistant.navOpen', S.navOpen); }
export function toggleWidget() { S.widgetOpen = !S.widgetOpen; lsSet('assistant.widgetOpen', S.widgetOpen); }

// ── toasts / confirm ────────────────────────────────────────────────────────
let toastId = 1;
export function toast(text, tone = 'ok', ms = 4200) {
  const id = toastId++;
  S.toasts.push({ id, text: String(text), tone });
  if (ms) setTimeout(() => dismissToast(id), ms);
}
export function dismissToast(id) { S.toasts = S.toasts.filter((t) => t.id !== id); }

export function confirmBox({ title = 'Confirm', text = '', ok = 'OK', danger = false } = {}) {
  return new Promise((resolve) => { S.confirm = { title, text, ok, danger, resolve }; });
}

/** RPC with error toasts. Returns undefined on failure (unless quiet=false is overridden by throw:true). */
export async function call(method, params = {}, opts = {}) {
  try {
    return await rpc(method, params);
  } catch (e) {
    if (opts.throw) throw e;
    if (!opts.quiet) toast(`${method}: ${e.message}`, 'err', 7000);
    return undefined;
  }
}

/** Subscribe to a server event; use inside $effect so it is cleaned up. */
export function listen(event, fn) { return on(event, fn); }

// ── runs / thinking ─────────────────────────────────────────────────────────
const BUF = 4000;
// a run's planner result, kept by run id between its run.plan event and the moments the run row is
// (re)built. The classify pre-step runs in front of the turn, so run.plan always arrives ahead of
// run.start; the stash also reapplies the plan whenever a working run's row is rebuilt (run.start
// fires again for a second turn of the same run, replacing the row), so the card survives the whole run.
const plans = new Map();
function short(s, n = 70) { s = String(s || '').replace(/\s+/g, ' '); return s.length > n ? s.slice(0, n) + '…' : s; }

// the lines a tool event adds to a run's thinking text — shared by live events and by the replay of a joined run's tail
function toolLines(r, e) {
  if (e.phase === 'start') r.buf = (r.buf + `\n▸ ${e.tool} ${short(toolSummary(e), 140)}\n`).slice(-BUF);
  if (e.phase === 'denied') r.buf = (r.buf + `\n✗ ${e.tool} denied\n`).slice(-BUF);
  else if (e.phase === 'end' && e.ok === false) r.buf = (r.buf + `✗ ${e.tool} failed${e.error ? ': ' + e.error : ''}\n`).slice(-BUF);
}

// the morse bar: one mark per completed tool call — a dot for a quick call, a dash for a grind
// (8s+). The bar is a real transcription of the run's shape at a glance: bursts of dots, a wall
// of dashes, the rhythm between them; failed calls stay marks too, because a call that died
// still took its time. Kept to the last 24 marks; a long run reads by its recent shape, not its
// length. Replay from a server tail folds to dots — the gap between replayed events is not the
// time the calls actually took.
function morseMark(r, e) {
  if (e.phase === 'start') { r._toolAt = Date.now(); return; }
  if (e.phase !== 'end') return;
  const ms = r._toolAt ? Date.now() - r._toolAt : 0;
  r.morse = (r.morse + (ms >= 8000 ? '—' : '·')).slice(-24);
  r._toolAt = 0;
}

// Rebuild what a run streamed before this window existed from the server's shared tail (runs.snapshot → live), so a
// window opened mid-run starts mid-thought. Live events then carry on from here.
function replayTail(r, events) {
  for (const e of events || []) {
    if (e.type === 'run.delta') {
      timelineDelta(r, e);
      if (e.kind === 'break') r.buf += '\n';
      else { r.buf = (r.buf + e.text).slice(-BUF); r.phase = e.kind === 'thinking' ? 'thinking' : 'acting'; }
    } else if (e.type === 'run.tool') { toolLines(r, e); morseMark(r, e); timelineTool(r, e); recordToolActivity(S.activity, e, r); if (e.phase === 'start') r.phase = 'acting'; else if (e.phase === 'end') r.phase = 'thinking'; }
    else if (e.type === 'run.compacted') { r.buf += '\n⟲ context compacted\n'; timelineNote(r, '⟲ context compacted'); }
  }
}

export function activeRuns() {
  return Object.values(S.runs).sort((a, b) => a.id - b.id);
}

function newRun(e) {
  return { id: e.run, agent: e.agent, depth: e.depth || 0, task: e.task || 0, parent_run: e.parent_run || 0, kind: e.kind || '', title: e.title || '', task_text: '', plan: null,
    tokens_in: 0, tokens_out: 0, context: 0, window: 0, buf: '', timeline: [], started: Date.now(), phase: 'thinking', done: false, calls: 0, live: false, liveMs: LIVE_MS_DEFAULT, kb: e.kb || 0, compactions: 0, morse: '', _toolAt: 0,
    chat: e.is_chat ? (e.chat_topic || '') : S.runs[e.parent_run]?.chat, // which chat a run belongs to (sub-agents inherit it)
    _baseCtx: 0, _estChars: 0 }; // context/window as of the last real run.usage, plus a live char count streamed since — see estimateLiveContext
}

// Between one run.usage event and the next (a single long answer can take a while), the context bar would
// otherwise sit frozen: nudge it up as text actually streams in, using the same cheap ~4-bytes/token heuristic
// the backend itself estimates context with (internal/llm's EstimateTokens) — corrected back to the exact number
// the moment the next real run.usage arrives.
function estimateLiveContext(r) {
  if (!r.window) return;
  r.context = Math.min(r.window, r._baseCtx + Math.ceil(r._estChars / 4));
}

// LED "live" pulse speed tracks how fast tokens are actually arriving: a smoothed (EMA) inter-arrival gap
// between run.delta events, scaled and clamped so a fast stream blinks quickly and a slow/trickling one
// blinks gently — never a strobe, never so slow it reads as dead.
const LIVE_MS_DEFAULT = 750;
const LIVE_MS_MIN = 260;
const LIVE_MS_MAX = 900;
const liveTimers = new Map();
function markLive(r) {
  const now = Date.now();
  if (r.lastDeltaAt) {
    const gap = now - r.lastDeltaAt;
    r.deltaGapMs = r.deltaGapMs ? r.deltaGapMs * 0.7 + gap * 0.3 : gap;
    r.liveMs = Math.max(LIVE_MS_MIN, Math.min(LIVE_MS_MAX, Math.round(r.deltaGapMs * 1.8)));
  }
  r.lastDeltaAt = now;
  r.live = true;
  clearTimeout(liveTimers.get(r.id));
  liveTimers.set(r.id, setTimeout(() => { r.live = false; liveTimers.delete(r.id); }, 650));
}

function wire() {
  on('notifications.changed', loadNotifs);
  on('editor', (e) => {
    S.editor = e;
    // the editor tab went away: a visible tab takes over instead of leaving everyone read-only
    if (!e.editor && !e.taken && !document.hidden) rpc('editor.claim').catch(() => {});
  });
  // the active window seizes on input: focusing an editable field in a view-only tab claims
  // editorship right away, before any write it precedes could be refused
  document.addEventListener('focusin', (e) => {
    const el = e.target;
    if (el && (el.isContentEditable || /^(INPUT|TEXTAREA|SELECT)$/.test(el.tagName)) && !S.editor.editor && !document.hidden) seizeEditor();
  });
  document.addEventListener('visibilitychange', () => {
    if (!document.hidden && !S.editor.editor && !S.editor.taken) rpc('editor.claim').catch(() => {});
  });
  on('llm.busy', (e) => { S.llm.active = e.active || 0; });
  on('tool.paused', loadPaused);
  on('tool.resumed', loadPaused);
  on('llm.health', (e) => { S.llm.down = !!e.down; S.llm.reason = e.reason || ''; });
  on('status', (st) => { S.status = st; });
  // start-up progress while atlas opens its database and starts services (see ConnectingSplash)
  on('startup', (e) => {
    S.startup = { ...e, _at: Date.now() };
    if (e.state === 'stopping') return; // atlas is shutting down: the splash shows the steps (and keeps them if the connection drops)
    if (e.state === 'starting') { S.status = { ...(S.status || {}), starting: true }; return; }
    if (S.status?.starting) S.status = { ...S.status, starting: false };
    refreshAll(); // ready (or failed → the setup wizard)
  });
  on('run.start', (e) => {
    S.runs[e.run] = newRun(e);
    const p = plans.get(e.run);
    if (p) S.runs[e.run].plan = p; // its run.plan ran ahead of the turn and arrived first (see plans)
    // a "quick" run (see QuickAsk) is a separate one-off request, not this conversation continuing — it
    // must never make the chat page look busy or steerable.
    if (e.is_chat && (e.depth || 0) === 0 && e.kind !== 'quick') S.chatBusy[e.chat_topic || ''] = true;
    pushActivity({ kind: 'start', agent: e.agent, run: e.run, runKind: e.kind || '', chat: S.runs[e.run].chat, text: (e.kind === 'ask' ? 'answering a colleague’s request' : e.title) || '' });
  });
  on('run.delta', (e) => {
    const r = S.runs[e.run];
    if (!r) return;
    timelineDelta(r, e);
    if (e.kind === 'break') r.buf += '\n';
    else {
      r.buf = (r.buf + e.text).slice(-BUF);
      r.phase = e.kind === 'thinking' ? 'thinking' : 'acting'; // blue while reasoning, green while writing/acting
      markLive(r); // the LED swells while tokens keep arriving
      r._estChars += e.text.length;
      estimateLiveContext(r);
    }
  });
  on('run.tool', (e) => {
    const r = S.runs[e.run];
    if (!r) return;
    toolLines(r, e);
    morseMark(r, e);
    timelineTool(r, e);
    recordToolActivity(S.activity, e, r);
    if (e.phase === 'start') {
      r.calls++;
      r.phase = 'acting';
      markLive(r);
    }
    else if (e.phase === 'end') r.phase = 'thinking';
  });
  on('run.usage', (e) => {
    const r = S.runs[e.run];
    if (r) Object.assign(r, { tokens_in: e.tokens_in, tokens_out: e.tokens_out, context: e.context, window: e.window, breakdown: e.breakdown || r.breakdown, _baseCtx: e.context, _estChars: 0 });
  });
  // the planner pre-step's verdict for a turn: {kind: 'convo'|'task', title, steps}. Attached to the
  // run row whenever the row exists and held in the stash until it does; the chat shows a card for
  // kind 'task' only.
  on('run.plan', (e) => {
    const p = { kind: e.kind === 'task' ? 'task' : 'convo', title: String(e.title || ''), steps: Array.isArray(e.steps) ? e.steps.filter((s) => typeof s === 'string' && s.trim()) : [] };
    plans.set(e.run, p);
    const r = S.runs[e.run];
    if (r) r.plan = p;
  });
  on('run.compacted', (e) => { const r = S.runs[e.run]; if (r) { r.buf += '\n⟲ context compacted\n'; timelineNote(r, '⟲ context compacted'); r.compactions = (r.compactions || 0) + 1; } });
  on('run.end', (e) => {
    const r = S.runs[e.run];
    if (r) { r.done = true; r.phase = e.status; }
    pushActivity({ kind: 'end', agent: e.agent, run: e.run, runKind: r?.kind || '', chat: r?.chat, status: e.status, text: e.error || '' });
    if (e.is_chat && (e.depth || 0) === 0 && r?.kind !== 'quick') S.chatBusy[e.chat_topic || ''] = false;
    setTimeout(() => { delete S.runs[e.run]; plans.delete(e.run); }, 700);
    if (e.status === 'failed' && e.error) toast(`${e.agent}: ${e.error}`, 'err', 8000);
  });
  // _recvAt marks an ask that arrived by live event rather than a snapshot, so refreshAll can union
  // the two without ever resurrecting dead asks (an entry with no _recvAt, or one older than the
  // snapshot's request, is superseded by the server list — see the merge in refreshAll).
  on('ask.request', (a) => { if (!S.asks.find((x) => x.id === a.id)) { a._recvAt = Date.now(); S.asks.push(a); } });
  on('ask.done', (a) => { S.asks = S.asks.filter((x) => x.id !== a.id); });
  on('chat.message', (m) => {
    if (m.channel !== 'web' && m.channel) return;
    const topic = m.topic || '';
    if (topic === S.chatTopic) {
      if (!S.chat.find((x) => x.id === m.id)) S.chat.push(m);
      if (S.chat.length > 400) S.chat.splice(0, S.chat.length - 400);
      markRead(topic, m.id);
    } else if (m.role === 'agent') S.chatUnread[topic] = (S.chatUnread[topic] || 0) + 1; // something new in a chat that is not open
    const c = S.chats.find((x) => x.topic === topic);
    if (c) { c.last_at = m.created_at; c.last_msg_id = m.id; if (m.role === 'user' || m.role === 'agent') c.last_text = String(m.text || '').slice(0, 120); }
    else if (topic) loadChats(); // a chat this tab has not heard of yet
  });
  on('chat.cleared', (e) => { if (e.channel === 'web' && (e.topic || '') === S.chatTopic) S.chat = []; });
  on('chat.preparing', (e) => { S.chatBusy[e.topic || ''] = !!e.busy; });
  on('chats.update', () => { loadChats(); loadProjects(); });
  on('projects.update', () => loadProjects());
  // the front door took a message to a project's chat: follow it, if the user is looking at the chat they typed it in
  on('chat.routing', (e) => { if (e.outcome === 'failed') toast('Could not classify this message; kept it in Main', 'warn'); });
  on('chat.routed', async (e) => {
    await loadChats();
    if ((e.from || '') === S.chatTopic) { await selectChat(e.to); toast(`Taken to the “${e.project}” chat`, 'info'); }
  });
  on('chat.reload', async (e) => { if ((e.topic || '') === S.chatTopic) await loadChatHistory(S.chatTopic); });
  on('notice', (n) => { if (n.level === 'attention' || n.level === 'warning' || n.level === 'error') toast(`${n.agent}: ${short(n.text, 140)}`, n.level === 'attention' ? 'attn' : n.level === 'warning' ? 'warn' : 'err', 9000); });
  on('log', (l) => { if (l.level === 'error') toast(`${l.source}: ${short(l.message, 160)}`, 'err', 8000); });
  on('llm.usage', () => {});
  on('notification', (n) => {
    S.notifs.items.unshift(n);
    if (S.notifs.items.length > 50) S.notifs.items.pop();
    S.notifs.unread++;
    toast(`${n.title}${n.text ? ' — ' + short(n.text, 120) : ''}`, n.level === 'error' ? 'err' : n.level === 'attention' || n.level === 'warning' ? 'attn' : 'ok', n.level === 'info' ? 5000 : 10000);
  });
  on('toast', (e) => toast(e.text, e.level === 'err' ? 'err' : 'ok', 8000));
  // routine, not the notification bell — every reconnect from the user's own phone would otherwise
  // bloat it; a toast plus the last one for StatusBar's hover tooltip is enough (see server.go's OnConnect).
  on('connection.seen', (e) => { S.lastConn = e; toast(`New connection — from ${e.addr}`); });
}

export async function loadModels() {
  const [models, lists] = await Promise.all([call('models.list', {}, { quiet: true }), call('lists.list', {}, { quiet: true })]);
  if (models !== undefined && lists !== undefined) S.models = { models: models || [], lists: lists || [] };
}

// The cache reads are untracked: these are called from $effect, and reading S.tools before
// writing it would make every caller re-run itself forever.
export async function loadTools(force = false) {
  if (!force && untrack(() => S.tools)) return untrack(() => S.tools);
  const t = await call('tools.list', {}, { quiet: true });
  if (t) S.tools = t;
  return S.tools;
}
export async function loadSkills(force = false) {
  if (!force && untrack(() => S.skills)) return untrack(() => S.skills);
  const t = await call('skills.list', {}, { quiet: true });
  if (t) S.skills = t;
  return S.skills;
}

/** Model picker options: models and fallback lists. */
export function modelOptions(kind = 'chat') {
  if (!S.models) return [];
  const ms = S.models.models.filter((m) => m.kind === kind).map((m) => ({ value: m.name, label: m.name, hint: `${Math.round(m.context_window / 1024)}k` }));
  const ls = S.models.lists.filter((l) => l.kind === kind).map((l) => ({ value: l.name, label: `⛓ ${l.name}`, hint: `${l.models.length} models` }));
  return [...ls, ...ms];
}

// tools the pain reflex has paused (the status bar shows them)
export const loadPaused = () => call('breaker.list', {}, { quiet: true }).then((r) => { S.paused = r || []; });
export async function loadUserName() {
  const g = await call('settings.get', { key: 'general' }, { quiet: true });
  S.userName = (g && typeof g.user_name === 'string' ? g.user_name : '').trim();
}
export async function refreshAll() {
  const st = await call('app.state', {}, { quiet: true });
  if (st) { S.status = st; S.startup = st.startup ? { ...st.startup, _at: Date.now() } : null; }
  loadPaused();
  loadUserName();
  call('llm.health', {}, { quiet: true }).then((h) => { if (h) { S.llm.down = !!h.down; S.llm.reason = h.reason || ''; } });
  if (!st || st.setup || st.starting) return; // starting: the splash shows progress; a `startup` event brings us back here when ready
  await Promise.all([loadChats(), loadProjects()]);
  const snapshotAt = Date.now(); // live asks pushed while the snapshot request is in flight are newer than the server list
  const [, snap] = await Promise.all([loadChatHistory(S.chatTopic), call('runs.snapshot', {}, { quiet: true })]);
  if (snap) {
    S.runs = {};
    for (const r of snap.runs || []) S.runs[r.run] = { ...newRun(r), task_text: r.task_text, tokens_in: r.tokens_in, tokens_out: r.tokens_out, context: r.context, window: r.window, started: r.started, calls: r.calls || 0, breakdown: r.breakdown, _baseCtx: r.context };
    // runs outside the engine (a dream, a quick ask) are only known to the shared buffer
    for (const [id, l] of Object.entries(snap.live || {})) {
      if (!S.runs[id] && l.start) S.runs[id] = { ...newRun(l.start), tokens_in: l.usage?.tokens_in || 0, tokens_out: l.usage?.tokens_out || 0, context: l.usage?.context || 0, window: l.usage?.window || 0, _baseCtx: l.usage?.context || 0 };
      if (S.runs[id]) replayTail(S.runs[id], l.events);
    }
    // a plan that outlived the snapshot read still belongs to its (still running) run
    for (const [id, p] of plans) { if (S.runs[id]) S.runs[id].plan = p; else plans.delete(id); }
    // merge, don't overwrite: a plain assignment here wiped any ask whose live event landed between the
    // snapshot's server read and this line, orphaning it until the next (rare) refreshAll ran
    const asks = snap.asks || [];
    for (const a of S.asks) if (a._recvAt > snapshotAt && !asks.some((x) => x.id === a.id)) asks.push(a);
    S.asks = asks;
    S.chatBusy = {};
    for (const r of snap.runs || []) if (r.is_chat && (r.depth || 0) === 0 && r.kind !== 'quick') S.chatBusy[r.chat_topic || ''] = true;
    for (const a of snap.asks || []) if (a.is_chat && a.chat_channel === 'web') S.chatBusy[a.chat_topic || ''] = true;
  }
  loadModels();
  loadNotifs();
}

// ── the web chats: Main plus one chat per project (messages are routed to them, see agent/planner.go) ──
export function markRead(topic, id) {
  S.chatUnread[topic] = 0;
  if (id && (S.chatRead[topic] || 0) < id) { S.chatRead[topic] = id; lsSet('assistant.chatRead', $state.snapshot(S.chatRead)); }
}
export async function loadChats() {
  const request = ++chatListRequest;
  const r = await call('chats.list', {}, { quiet: true });
  if (!r || request !== chatListRequest) return;
  S.chats = r;
  for (const c of r) if (c.busy) S.chatBusy[c.topic] = true;
  if (!r.find((c) => c.topic === S.chatTopic)) await selectChat(''); // the open chat was deleted
}
export async function loadProjects() {
  const request = ++projectListRequest;
  const projects = await call('projects.list', {}, { quiet: true });
  if (projects && request === projectListRequest) S.projects = projects;
}
/** A chat other than the open one has something the user has not seen yet. */
export function chatHasNew(c) {
  if (c.topic === S.chatTopic) return false;
  if ((S.chatUnread[c.topic] || 0) > 0) return true;
  const seen = S.chatRead[c.topic];
  return seen !== undefined && c.last_msg_id > seen;
}
export async function selectChat(topic) {
  if (topic === S.chatTopic) return;
  chatViewVersion++;
  S.chatTopic = topic;
  lsSet('assistant.chatTopic', topic);
  S.chat = [];
  await loadChatHistory(topic);
}
async function loadChatHistory(topic) {
  const version = ++chatViewVersion;
  const lastID = S.chat.reduce((max, m) => Math.max(max, m.id || 0), 0);
  const hist = await call('chat.history', { limit: 120, topic }, { quiet: true });
  if (!hist || version !== chatViewVersion || S.chatTopic !== topic) return;
  S.chat = mergeChatHistory(hist, S.chat, lastID);
  markRead(topic, S.chat.length ? S.chat[S.chat.length - 1].id : 0);
}
export async function newChat(title = '', projectBankId = 0) {
  const c = await call('chats.create', { title, project_bank_id: projectBankId });
  if (c) { await loadChats(); await selectChat(c.topic); }
  return c;
}

export async function loadNotifs() {
  const r = await call('notifications.list', { limit: 50 }, { quiet: true });
  if (r) S.notifs = { items: r.items || [], unread: r.unread || 0 };
}

export async function answerAsk(id, answer) {
  const r = await call('ask.answer', { id, answer });
  if (r) S.asks = S.asks.filter((a) => a.id !== id);
  return r;
}

export function init() {
  onConnState((s, meta) => {
    S.conn = s;
    S.connMeta = meta || {};
    if (s === 'open' && S.startup?.state === 'stopping') S.startup = null; // that was the previous process; refreshAll fetches the real state
  });
  onOpen(refreshAll);
  // The shutting-down splash can outlive its process: if the old server exits without its close reaching this tab, the
  // socket looks open and nothing would ever clear the splash. While "stopping" shows, probe the server; a probe that
  // gets no answer means the socket is dead, so dial again (the new process answers, and open clears the stale state).
  setInterval(async () => {
    if (S.conn !== 'open' || S.startup?.state !== 'stopping') return;
    if (Date.now() - (S.startup._at || 0) < 3000) return; // still hearing progress from it
    try {
      const st = await Promise.race([rpc('app.state', {}), new Promise((_, no) => setTimeout(() => no(new Error('no answer')), 3000))]);
      if (st && st.startup?.state !== 'stopping') refreshAll(); // a different process is answering
    } catch { forceReconnect(); }
  }, 3000);
  wire();
  connect();
}

// Reconnect progress as a line of text: which attempt this is, and — while waiting out the backoff
// between attempts — a live countdown to the next one, so it reads as visibly retrying rather than
// looking stuck. Shared by StatusBar's footer and ConnectingSplash's full-screen overlay so the two
// can't drift apart. `now` is the caller's own ticking clock (each keeps a lightweight 1s interval).
export function connStatusText(now) {
  if (S.conn === 'open') return 'online';
  const { attempt = 0, nextRetryAt = 0, since = 0 } = S.connMeta || {};
  const down = since ? Math.max(0, Math.round((now.getTime() - since) / 1000)) : 0;
  const tail = down >= 3 ? ` · ${down}s` : '';
  if (S.conn === 'connecting') return attempt > 0 ? `connecting… (#${attempt}${tail})` : `connecting…${tail}`;
  const s = Math.max(0, Math.ceil((nextRetryAt - now.getTime()) / 1000));
  return nextRetryAt ? `retrying in ${s}s (#${attempt}${tail})` : S.conn;
}

// ── formatting helpers ──────────────────────────────────────────────────────
export const fmtTokens = (n) => (n >= 1e6 ? (n / 1e6).toFixed(1) + 'M' : n >= 1e4 ? Math.round(n / 1e3) + 'k' : n >= 1e3 ? (n / 1e3).toFixed(1) + 'k' : String(n || 0));
export function ago(ts) {
  if (!ts) return '—';
  const s = Math.max(0, (Date.now() - new Date(ts).getTime()) / 1000);
  if (s < 60) return Math.round(s) + 's';
  if (s < 3600) return Math.round(s / 60) + 'm';
  if (s < 86400) return Math.round(s / 3600) + 'h';
  return Math.round(s / 86400) + 'd';
}
export function until(ts) {
  if (!ts) return '—';
  const s = (new Date(ts).getTime() - Date.now()) / 1000;
  if (s <= 0) return 'now';
  if (s < 90) return Math.round(s) + 's';
  if (s < 5400) return Math.round(s / 60) + 'm';
  if (s < 172800) return Math.round(s / 3600) + 'h';
  return Math.round(s / 86400) + 'd';
}
export const clock = (ts) => (ts ? new Date(ts).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' }) : '');
// the icon of each kind of Today / side-rail item
export const kindIcon = { chat_merge: 'chat', chat_split: 'chat', chat_archive: 'chat', chat_retitle: 'chat', partial: 'warn', failed: 'warn', promise: 'warn', waiting_input: 'warn', briefing: 'bell', proposal: 'edit', jobprop: 'edit', plugin: 'tools', task: 'check', ingest: 'doc' };
export const stamp = (ts) => (ts ? new Date(ts).toLocaleString([], { month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit' }) : '—');

/** Font Awesome glyph (a character of the "FA" font) for an agent; `robot` by default. */
export function iconOf() {
  return FA.robot;
}

// ── settings helpers ────────────────────────────────────────────────────────
export async function loadSetting(key, def) {
  const v = await call('settings.get', { key }, { quiet: true });
  return v && typeof v === 'object' ? { ...$state.snapshot(def), ...v } : structuredClone($state.snapshot(def));
}
export async function saveSetting(key, value, msg = 'Saved') {
  const r = await call('settings.set', { key, value: $state.snapshot(value) });
  if (r && key === 'general') S.userName = String(value?.user_name || '').trim();
  if (r && msg) toast(msg);
  return !!r;
}

/** Last meaningful line of an agent's live output (for the "what is it doing" hint). */
export function lastLine(buf) {
  const ls = String(buf || '').split('\n').map((l) => l.trim()).filter(Boolean);
  return ls.length ? ls[ls.length - 1] : '';
}

/** Open whatever a `ref` from Today, the side rail or a notification points at (task:, briefing:, ingest:, a page id). */
export function openRef(ref) {
  if (!ref) return;
  if (ref.startsWith('task:')) { S.selectedTask = Number(ref.slice(5)); go('tasks'); }
  else if (ref.startsWith('briefing:')) {
    // tablets and phones read briefings full-screen; a desktop window keeps the Autonomy tab and its dialog
    if (typeof innerWidth === 'number' && innerWidth <= 1180) { S.reader.id = Number(ref.slice(9)); S.reader.open = true; }
    else { S.autonomyTab = 'brief'; S.openBriefing = Number(ref.slice(9)); go('autonomy'); }
  }
  else if (ref.startsWith('chatsug:')) go('chat');
  else if (ref.startsWith('ingest:')) { S.learnFile = ref.slice(7); go('memory'); }
  else if (ref.startsWith('jobprop:')) toast('Scheduled-job suggestions are gone — the scheduler was removed', 'warn');
  // "ask:N" carries the ask id (not the task id — see notify.go's notifyRef): route to the surface that
  // owns it, deduped per the ownership rules in chatAsks.js. A dead ref (the ask was answered, timed
  // out or restart-reconciled) keeps the old landing on the chat page.
  else if (ref.startsWith('ask:')) {
    const a = S.asks.find((x) => x.id === Number(ref.slice(4)));
    if (!a) go('chat');
    else if (a.is_chat && (a.chat_channel === 'web' || a.chat_channel === 'task')) {
      if (a.chat_channel === 'web') selectChat(a.chat_topic || ''); // opens the conversation it belongs to (inline form at its bottom)
      go('chat'); // task-born questions sit pinned above the chat's composer
    } else { S.focusAsk = a.id; go('today'); } // everything else: Today renders it as an answerable card
  }
  else go(ref);
}
