<script>
  // The chat page, reworked around the overseer2/OpenCode part-list idea:
  // the transcript is compact terminal rows — who: text timestamp — no boxes, no wasted space,
  // and a running turn renders INLINE at its end as a slim left-bordered strip — status line,
  // reasoning as a muted block, the streaming answer as plain text, tool calls as chips —
  // instead of a separate CRT panel and an activity-mode merge.
  import { onMount, tick } from 'svelte';
  import { S, call, toast, clock, stamp, setActivityMode, answerAsk, fmtTokens } from '../lib/store.svelte.js';
  import ChatList from '../lib/ChatList.svelte';
  import ChatHeader from '../lib/ChatHeader.svelte';
  import ToolCall from '../lib/ToolCall.svelte';
  import AskCard from '../lib/AskCard.svelte';
  import Led from '../lib/ui/Led.svelte';
  import Bar from '../lib/ui/Bar.svelte';
  import { artifactUrl } from '../lib/ws.js';
  import { prepareImage, imagesFrom, MAX_IMAGES } from '../lib/image.js';
  import { readFile, filesFrom, sizeText, MAX_FILES, MAX_TOTAL } from '../lib/attach.js';
  import PathPicker from '../lib/PathPicker.svelte';
  import RichMessage from '../lib/rich/RichMessage.svelte';
  import Textarea from '../lib/ui/Textarea.svelte';
  import Button from '../lib/ui/Button.svelte';
  import Glyph from '../lib/ui/Glyph.svelte';
  import Segmented from '../lib/ui/Segmented.svelte';
  import Icon from '../lib/ui/Icon.svelte';
  import Modal from '../lib/ui/Modal.svelte';
  import { asksForChat, taskAsksForChat } from '../lib/chatAsks.js';

  let text = $state('');
  let list = $state();
  let stick = true;
  let hover = false; // pointer over the log: never move it under the reader
  let unread = $state(0);
  let sending = $state(false);
  let ta = $state();
  let cmds = $state([]);
  let sel = $state(0);
  let menuOff = $state(false);
  let moreBtns = $state(false);
  let listOpen = $state(false); // narrow screens: the chat list is a drawer
  let remOpen = $state({}); // message id → footer expanded: "what I remembered" starts collapsed
  let now = $state(Date.now());
  const busy = $derived(!!S.chatBusy[S.chatTopic]);
  const topic = $derived(S.chatTopic);
  const me = $derived(S.status?.name || 'Atlas'); // the assistant's display name (Settings → personality)
  const chatAsks = $derived(asksForChat(S.asks, topic));
  // questions born as tasks (the interview; anything asked from a chat that grew into a task) have no
  // topic — they render pinned here, above the composer, in the open conversation (App's bar excludes
  // exactly these; see chatAsks.js)
  const pinnedAsks = $derived(taskAsksForChat(S.asks));

  // the planner pre-step's card: the turn this chat is running was classified as work, and here is its
  // short outline (run.plan in the store; see agent/plan.go). It is a live progress affordance — it is
  // shown only while the run that carries it is not done, and it goes away with the run, not into the log.
  const thePlan = $derived.by(() => {
    let p = null;
    for (const r of Object.values(S.runs)) if (!r.done && r.chat === topic && r.plan?.kind === 'task') p = r.plan;
    return p;
  });

  // ── the live turn: every run this chat owns (root first, sub-runs indented under it), rendered
  // inline at the end of the transcript. Quick asks never appear here — they are not this conversation.
  const liveRuns = $derived.by(() =>
    Object.values(S.runs)
      .filter((r) => r.chat === topic && r.kind !== 'quick')
      .sort((a, b) => a.id - b.id)
  );
  const liveDetail = $derived(S.activityMode !== 'quiet');
  const elapsed = (r) => (r.done ? r.liveMs : Math.max(0, Math.round((now - r.started) / 1000)));
  const es = (s) => (s >= 90 ? Math.round(s / 60) + 'm' : s + 's');
  // "preparing tokens" is the gap between the request leaving and the first token arriving —
  // prompt processing on the model server, often the slowest part of a local turn. It counts
  // aloud (riding the 1s `now` tick) so a slow warm-up reads as progress, not as a hang.
  const phaseWord = (r) => {
    if (!r.done && r.waiting) {
      const s = Math.max(0, Math.round((now - (r.waitAt || now)) / 1000));
      return s >= 2 ? `preparing tokens… ${s}s` : 'preparing tokens';
    }
    return r.done ? r.phase : r.phase === 'acting' ? 'working' : r.phase === 'thinking' ? 'thinking' : 'starting';
  };

  // A question this chat owns opens as a modal, once per ask — the slim strip under it stays
  // as the handle to reopen. The modal closes itself the moment the ask is answered or expires.
  let askModal = $state(null);
  let askOpen = $state(false);
  const seenAsks = new Set();
  $effect(() => {
    if (askOpen || !pinnedAsks.length) return;
    const next = pinnedAsks.find((a) => !seenAsks.has(a.id));
    if (next) { seenAsks.add(next.id); askModal = next; askOpen = true; }
  });
  $effect(() => {
    if (askOpen && askModal && !pinnedAsks.some((a) => a.id === askModal.id)) { askOpen = false; askModal = null; }
  });

  // ── pictures: paste, drop or pick; shown as removable thumbnails until sent ──
  let atts = $state([]); // {name, mime, data, preview}
  let dragging = $state(false);
  let picker = $state();
  // ── other files (uploaded into the workspace) and places on this Mac (read in place) ──
  let docs = $state([]); // {name, mime, data, size}
  let paths = $state([]); // absolute paths
  let filePicker = $state();
  let pathOpen = $state(false);
  let attachOpen = $state(false);
  let attachWrap = $state();
  function pickImage() { attachOpen = false; picker.click(); }
  function pickFiles() { attachOpen = false; filePicker.click(); }
  function pickFolder() { attachOpen = false; pathOpen = true; }
  function outsideAttach(e) { if (attachOpen && !attachWrap?.contains(e.target)) attachOpen = false; }
  async function addDocs(files) {
    for (const f of files) {
      if (docs.length >= MAX_FILES) { toast(`At most ${MAX_FILES} files per message`, 'warn'); break; }
      if (docs.reduce((n, d) => n + d.size, f.size) > MAX_TOTAL) { toast('Those files are too big together — attach from this Mac instead', 'warn'); break; }
      try { docs.push(await readFile(f)); } catch (e) { toast(e.message, 'warn'); }
    }
  }
  function addPaths(ps) { for (const p of ps) if (!paths.includes(p)) paths.push(p); }
  const base = (p) => p.replace(/\/+$/, '').split('/').pop() || '/';
  async function addFiles(files) {
    for (const f of files) {
      if (atts.length >= MAX_IMAGES) { toast(`At most ${MAX_IMAGES} images per message`, 'warn'); break; }
      try { atts.push(await prepareImage(f)); } catch (e) { toast(e.message, 'warn'); }
    }
  }
  function dropAtt(i) { const [a] = atts.splice(i, 1); if (a) URL.revokeObjectURL(a.preview); }
  function onpaste(e) { const fs = imagesFrom(e.clipboardData); if (fs.length) { e.preventDefault(); addFiles(fs); } }
  function ondrop(e) { dragging = false; const fs = imagesFrom(e.dataTransfer), ds = filesFrom(e.dataTransfer); if (fs.length || ds.length) { e.preventDefault(); addFiles(fs); addDocs(ds); } }
  function ondragover(e) { if ([...(e.dataTransfer?.types || [])].includes('Files')) { e.preventDefault(); dragging = true; } }

  function dayLabel(ts) {
    const d = new Date(ts), now = new Date();
    const startOf = (x) => new Date(x.getFullYear(), x.getMonth(), x.getDate()).getTime();
    const diff = Math.round((startOf(now) - startOf(d)) / 864e5);
    if (diff === 0) return 'Today';
    if (diff === 1) return 'Yesterday';
    return d.toLocaleDateString([], { weekday: 'long', day: 'numeric', month: 'long', ...(d.getFullYear() !== now.getFullYear() ? { year: 'numeric' } : {}) });
  }

  // ── feed: the transcript's messages, oldest first (quiet hides interim notes) ──
  const feed = $derived.by(() => {
    const mode = S.activityMode;
    const items = S.chat.filter((m) => mode !== 'quiet' || !m.interim).map((m) => ({ k: 'msg', ts: Date.parse(m.created_at) || 0, m }));
    items.sort((x, y) => x.ts - y.ts);
    return items;
  });

  // ── windowing: a long chat must not put thousands of rows in the log, so only the newest
  // CHUNK messages render. The pill pinned at the top of the log prepends another chunk
  // (so does scrolling to the very top), and the unread counter keeps counting the FULL
  // feed — anything that arrives live is newer than the window's cut, so it always renders.
  const CHUNK = 400;
  let visible = $state(CHUNK);
  $effect(() => { topic; visible = CHUNK; }); // switching chats: a fresh window
  const hidden = $derived(Math.max(0, feed.length - visible));
  // what actually renders: the newest `visible` messages, with the day dividers and the
  // moved-from markers computed from the RENDERED slice — not the full feed — so they stay
  // correct at any window size (a slice that starts mid-day still gets its divider on top)
  const view = $derived.by(() => {
    const items = feed.slice(-visible);
    // a divider whenever the day changes (a chat that runs past midnight or resumes tomorrow), so times are never ambiguous
    const days = new Set(items.map((it) => new Date(it.ts).toDateString()));
    if (days.size > 1) {
      let lastDay = '';
      for (let i = 0; i < items.length; i++) {
        const dk = new Date(items[i].ts).toDateString();
        if (dk !== lastDay) { lastDay = dk; items.splice(i, 0, { k: 'day', ts: items[i].ts, label: dayLabel(items[i].ts) }); i++; }
      }
    }
    let prev = '';
    for (const it of items) if (it.k === 'msg') { it.first = !!it.m.moved_from && it.m.moved_from !== prev; prev = it.m.moved_from || ''; }
    return items;
  });

  // ── scrolling: follow new content unless the user scrolled up to read ──
  // a new question brings the chat to it
  let askSeen = 0;
  $effect(() => { const n = chatAsks.length; if (n > askSeen) tick().then(() => toBottom()); askSeen = n; });
  const toBottom = () => { if (list) { list.scrollTop = list.scrollHeight; stick = true; unread = 0; } };
  // one more chunk of history, without moving what the reader is looking at: record the log's
  // height and scroll offset, let the DOM grow, then re-pin the scroll by the height that was
  // added above the viewport — the rows on screen stay exactly where they were
  let loading = false; // one prepend in flight: bursts of wheel events at the top (or a click
  // landing mid-load) must not stack a second chunk with a stale height baseline
  async function earlier() {
    if (loading || !list || !hidden) return;
    loading = true;
    const h = list.scrollHeight, top = list.scrollTop;
    visible += CHUNK;
    try { await tick(); if (list) list.scrollTop = top + (list.scrollHeight - h); }
    finally { loading = false; }
  }
  // Auto-load on hitting the very top was chosen over click-only: earlier() pins the
  // viewport by height delta, so the prepend doesn't fight the scroll (no jump to undo)
  // and the log simply reads as growing upward while you keep scrolling.
  function onScroll() {
    stick = list.scrollHeight - list.scrollTop - list.clientHeight < 48;
    if (stick) unread = 0;
    if (hidden > 0 && list.scrollTop < 8) earlier();
  }
  let seen = 0;
  $effect(() => {
    const n = feed.length + liveRuns.length;
    S.chat.at(-1)?.text;
    queueMicrotask(() => {
      if (stick || !hover) toBottom();
      else if (n > seen) unread += n - seen;
      seen = n;
    });
  });
  onMount(() => {
    toBottom();
    call('chat.commands', {}, { quiet: true }).then((c) => (cmds = c || []));
    const wake = () => !hover && toBottom(); // coming back to the window/tab: catch up with the latest message
    window.addEventListener('focus', wake);
    document.addEventListener('visibilitychange', wake);
    const tickClock = setInterval(() => (now = Date.now()), 1000); // the live header's elapsed counter
    return () => { window.removeEventListener('focus', wake); document.removeEventListener('visibilitychange', wake); clearInterval(tickClock); };
  });

  // ── slash commands ──
  const matches = $derived(text.startsWith('/') && !text.includes(' ') ? cmds.filter((c) => ('/' + c.name).startsWith(text.toLowerCase())) : []);
  const showMenu = $derived(matches.length > 0 && !menuOff);
  $effect(() => { text; menuOff = false; sel = 0; });
  function onkey(e) {
    if (!showMenu) return false;
    if (e.key === 'ArrowDown') { e.preventDefault(); sel = (sel + 1) % matches.length; return true; }
    if (e.key === 'ArrowUp') { e.preventDefault(); sel = (sel - 1 + matches.length) % matches.length; return true; }
    if (e.key === 'Escape') { e.preventDefault(); menuOff = true; return true; }
    if (e.key === 'Tab' || (e.key === 'Enter' && !e.shiftKey && text.trim() !== '/' + matches[sel].name)) { e.preventDefault(); pickCmd(matches[sel]); return true; }
    return false;
  }
  function pickCmd(c) { text = '/' + c.name + (c.args ? ' ' : ''); ta?.focus(); }

  async function send() {
    const t = text.trim();
    if ((!t && !atts.length && !docs.length && !paths.length) || sending) return;
    sending = true;
    text = '';
    stick = true;
    const sent = atts, sentDocs = docs, sentPaths = paths;
    let r;
    // an agent is waiting on one question and the answer was typed here, not in its form: that is the answer
    const open = [...chatAsks, ...pinnedAsks];
    if (open.length === 1 && t && !t.startsWith('/') && !sent.length && !sentDocs.length && !sentPaths.length) {
      if (await answerAsk(open[0].id, t)) { sending = false; ta?.focus(); return; }
      S.asks = S.asks.filter((x) => x.id !== open[0].id); // no longer pending (answered elsewhere, or the run ended): drop the stale form and send it as a message
    }
    if (t.startsWith('/') && !sent.length && !sentDocs.length && !sentPaths.length) {
      r = await call('chat.command', { text: t, topic });
      if (r === false) r = await call('chat.send', { text: t, topic }); // not a command: an ordinary message
    } else {
      atts = []; docs = []; paths = [];
      r = await call('chat.send', { topic, text: t, images: sent.map(({ name, mime, data }) => ({ name, mime, data })), files: sentDocs.map(({ name, mime, data }) => ({ name, mime, data })), paths: sentPaths });
      if (r === undefined) { atts = sent; docs = sentDocs; paths = sentPaths; } // keep the draft (and what was attached) if it failed
      else sent.forEach((a) => URL.revokeObjectURL(a.preview));
    }
    if (r === undefined) text = t; // keep the draft if it failed
    sending = false;
    ta?.focus();
  }
  // two-step inline confirm: first click arms it (red "sure?"), second click within a few seconds clears
  let clearArmed = $state(false);
  let clearTimer;
  function clear() {
    clearTimeout(clearTimer);
    if (!clearArmed) { clearArmed = true; clearTimer = setTimeout(() => (clearArmed = false), 3500); return; }
    clearArmed = false;
    call('chat.clear', { purge: true, topic }).then(() => loadCtx());
  }
  async function compact() {
    const r = await call('chat.compact', { topic });
    if (r) toast('Context compacted');
    loadCtx(); // compaction shrinks the session: the indicator should not linger on the old fill
  }
  // the conversation's standing context usage (chat.ctx), shown beside the composer buttons. It is
  // an estimate of what the next turn starts from; while a turn runs, the live run's usage bar is
  // the exact figure. Refreshed on chat switch, after a turn ends, and after clear/compact.
  let ctxUse = $state(null);
  async function loadCtx() { ctxUse = await call('chat.ctx', { topic }, { quiet: true }); }
  $effect(() => { topic; if (!busy) loadCtx(); });
  function exportChat() {
    if (!S.chat.length) { toast('Nothing to export yet', 'warn'); return; }
    const md = S.chat.map((m) => `### ${m.role === 'user' ? (S.userName || 'You') : m.role === 'system' ? 'System' : me} · ${stamp(m.created_at)}\n\n${m.text}\n`).join('\n');
    const url = URL.createObjectURL(new Blob([`# Atlas conversation\n\n${md}`], { type: 'text/markdown' }));
    const a = Object.assign(document.createElement('a'), { href: url, download: `atlas-chat-${new Date().toISOString().slice(0, 16).replace(/[:T]/g, '-')}.md` });
    a.click();
    setTimeout(() => URL.revokeObjectURL(url), 1000);
  }
  const modes = [{ value: 'quiet', label: 'quiet' }, { value: 'verbose', label: 'verbose' }];

  // Quick Ask: a small, self-contained request run outside the main conversation — its own fresh session,
  // no automatic memory recall — for something that doesn't need the full conversational history/context
  // of a normal chat turn.
  let quickOpen = $state(false);
  let quickText = $state('');
  let quickBusy = $state(false);
  let quickLog = $state([]); // { q, a } pairs for this popup session (cleared on close)
  async function quickSend() {
    const q = quickText.trim();
    if (!q || quickBusy) return;
    quickText = '';
    quickBusy = true;
    const a = await call('chat.quick', { text: q });
    quickBusy = false;
    if (a !== undefined) quickLog.push({ q, a });
  }
  function openQuick() { quickOpen = true; quickLog = []; quickText = ''; }
</script>

<svelte:window onpointerdown={outsideAttach} />

<div class="shell" class:open={listOpen}>
<div class="drawer"><ChatList onpick={() => (listOpen = false)} /></div>
{#if listOpen}<button type="button" class="scrim" aria-label="close the chat list" onclick={() => (listOpen = false)}></button>{/if}
<div class="page" class:drag={dragging} role="presentation" {ondragover} ondragleave={() => (dragging = false)} {ondrop}>
  <ChatHeader onlist={() => (listOpen = !listOpen)} />
  <div class="log-wrap">
    <div class="log scroll" role="log" bind:this={list} onscroll={onScroll} onpointerenter={() => (hover = true)} onpointerleave={() => { hover = false; if (unread > 0) toBottom(); }}>
      {#each view as it (it.k === 'msg' ? 'm' + it.m.id : 'd' + it.ts)}
        {#if it.k === 'day'}
          <div class="day"><span>{it.label}</span></div>
        {:else}
          {@const m = it.m}
          {#if m.moved_from && it.first}<div class="mv">↳ from “{m.moved_title}”</div>{/if}
          {#if m.role === 'user'}
            <div class="m user" class:steer={m.steered}><span class="who">{S.userName || 'user'}:</span>{#if m.steered}<span class="steertag" title={`sent while ${me} was working — it steers the current turn`}>↳ steering</span>{/if}<span class="tx"><span class="pre">{m.text}</span>
              {#if m.images?.length}<span class="pics">{#each m.images as id}<a href={artifactUrl(id)} target="_blank" rel="noopener noreferrer"><img src={artifactUrl(id)} alt="attached" loading="lazy" /></a>{/each}</span>{/if}</span><span class="ts" title={stamp(m.created_at)}>{clock(m.created_at)}</span></div>
          {:else if m.role === 'system'}
            <div class="m sys" class:bad={m.text.startsWith('Error')}><span class="who">system:</span><span class="tx pre">{m.text}</span></div>
          {:else}
            <div class="m agent" class:interim={m.interim}><span class="who"><span class="gl"><Glyph name={m.agent} /></span>{me}:</span><span class="tx"><RichMessage text={m.text} /></span><span class="ts" title={stamp(m.created_at)}>{clock(m.created_at)}</span></div>
            {#if m.remembered?.length}
              <!-- memory transparency: WHICH durable facts the recall pack actually fed this reply — dimmed
                   and collapsed by default, so recall is visible without becoming noise; nothing about the
                   reply itself changes -->
              <div class="remem">
                <button type="button" class="rtg" aria-expanded={!!remOpen[m.id]} title="the memory facts this reply leaned on — click to show them" onclick={() => (remOpen[m.id] = !remOpen[m.id])}>remembered · {m.remembered.length}</button>
                {#if remOpen[m.id]}
                  <div class="rfs">
                    {#each m.remembered as f}
                      <div class="rf"><span class="rb">{f.bank}</span> {f.text}</div>
                    {/each}
                  </div>
                {/if}
              </div>
            {/if}
          {/if}
        {/if}
      {:else}
        <div class="m agent"><span class="who"><span class="gl"><Glyph name="Atlas" /></span>{me}:</span><span class="tx">Hi! I'm {me} — tell me what you need and I'll take it from there. Type <code>/</code> for commands.</span></div>
      {/each}

      <!-- the live turn, inline: reasoning, streaming answer and tool chips in the order they happen -->
      {#each liveRuns as r (r.id)}
        <div class="live" class:sub={r.depth > 0} class:done={r.done}>
          <div class="lhd">
            <Led state={r.done ? 'off' : r.phase === 'thinking' ? 'standby' : 'ok'} live={r.live} liveMs={r.liveMs} size={6} />
            <span class="lglyph"><Glyph name={r.agent} size={12} /></span>
            <span class="lnm">{r.agent}</span>
            <span class="phase">{phaseWord(r)}</span>
            {#if !r.done}<span class="actbar" title="working — the bar moves with live output"><Bar equalize live={r.live} liveMs={r.liveMs} height={3} /></span>{/if}
            {#if r.depth > 0}<span class="subtag">subtask</span>{#if r.title}<span class="subt" title={r.title}>{r.title}</span>{/if}{/if}
            <span class="grow"></span>
            {#if r.context && r.window}<span class="ctxbar" title={`context ${fmtTokens(r.context)} of a ${fmtTokens(r.window)} window`}><span class="fill" style={`width:${Math.min(100, Math.round((r.context / r.window) * 100))}%`}></span></span>{/if}
            <span class="ts">{fmtTokens(r.tokens_in)}↑ {fmtTokens(r.tokens_out)}↓ · {es(elapsed(r))}</span>
          </div>
          {#if liveDetail}
            <div class="tl">
              {#each r.timeline as item, i}
                {#if item.kind === 'tool'}
                  <ToolCall call={item} agentName={r.agent} compact />
                {:else if item.kind === 'note'}
                  <div class="note">{item.text}</div>
                {:else if item.think}
                  <div class="think pre">{item.text}</div>
                {:else if item.text.trim()}
                  <div class="stream pre">{item.text}</div>
                {/if}
              {/each}
              {#if !r.timeline.length && !r.done}
                <div class="note">…</div>
              {/if}
            </div>
          {/if}
        </div>
      {/each}

      <!-- clarification questions from an agent that really does not know what to do sit here, in the conversation, as one form -->
      {#each chatAsks as a (a.id)}
        <div class="m askrow"><span class="who"><span class="gl"><Glyph name={a.agent} /></span>{a.agent_display || a.agent} needs you:</span><div class="tx askbox"><AskCard ask={a} /></div></div>
      {/each}
    </div>
    {#if hidden > 0}<button type="button" class="pill top" onclick={earlier} title="show earlier messages">↑ {hidden} earlier message{hidden === 1 ? '' : 's'}</button>{/if}
    {#if unread > 0}<button class="pill" onclick={toBottom}>↓ {unread} new</button>{/if}
  </div>

  {#if thePlan}
    <div class="wplan">
      <div class="wplan-hd">working plan{#if thePlan.title}<span class="wplan-t">— {thePlan.title}</span>{/if}</div>
      {#if thePlan.steps.length}
        <ol class="wplan-steps">
          {#each thePlan.steps as step}<li>{step}</li>{/each}
        </ol>
      {/if}
    </div>
  {/if}

  {#if pinnedAsks.length}
    <div class="pinasks">
      {#each pinnedAsks as a (a.id)}
        <button type="button" class="pinrow" onclick={() => { askModal = a; askOpen = true; }} title="open the question form">
          <span class="pglyph"><Glyph name={a.agent} size={12} /></span>
          <span class="ptxt ellipsis grow">{a.agent_display || a.agent} needs you — {a.items?.length || 1} question{(a.items?.length || 1) === 1 ? '' : 's'}</span>
          <span class="pbtn">Answer</span>
        </button>
      {/each}
    </div>
  {/if}

  <Modal bind:open={askOpen} title={askModal ? `${askModal.agent_display || askModal.agent} needs you` : ''} width={640} tone="attn" expandable>
    {#if askModal}
      {#if askModal.is_chat && !askModal.chat_topic}
        <div class="sm mute mb8">a question from something you started — your answer continues that work</div>
      {/if}
      <AskCard ask={askModal} />
    {/if}
  </Modal>

  <div class="input">
    {#if showMenu}
      <div class="menu" role="listbox">
        {#each matches as c, i}
          <div class="cm" class:on={i === sel} role="option" aria-selected={i === sel} tabindex="-1" onpointerenter={() => (sel = i)} onpointerdown={(e) => { e.preventDefault(); pickCmd(c); }}>
            <b>/{c.name}</b><span class="ar">{c.args}</span><span class="hp">{c.help}</span>
          </div>
        {/each}
      </div>
    {/if}
    {#if docs.length || paths.length}
      <div class="chips">
        {#each docs as d, i}<span class="chip" title={d.name}><Icon name="clip" size={11} /><span class="ellipsis">{d.name}</span><span class="mute">{sizeText(d.size)}</span><button type="button" class="xbtn" aria-label="remove {d.name}" onclick={() => docs.splice(i, 1)}>×</button></span>{/each}
        {#each paths as p, i}<span class="chip path" title={p}><Icon name="folder" size={11} /><span class="ellipsis">{base(p)}</span><button type="button" class="xbtn" aria-label="remove {p}" onclick={() => paths.splice(i, 1)}>×</button></span>{/each}
      </div>
    {/if}
    {#if atts.length}
      <div class="atts">
        {#each atts as a, i}
          <span class="att"><img src={a.preview} alt={a.name} /><button type="button" class="rm" title="remove" aria-label="remove {a.name}" onclick={() => dropAtt(i)}>×</button></span>
        {/each}
      </div>
    {/if}
    <div class="row">
      <input bind:this={picker} type="file" accept="image/jpeg,image/png,image/gif,image/webp" multiple hidden onchange={(e) => { addFiles([...e.target.files]); e.target.value = ''; }} />
      <input bind:this={filePicker} type="file" multiple hidden onchange={(e) => { addDocs([...e.target.files]); e.target.value = ''; }} />
      <div class="attach" bind:this={attachWrap}>
        <Button class="iconbtn" variant="ghost" title="Attach: image, files, or a folder from this Mac" onclick={() => (attachOpen = !attachOpen)}>@</Button>
        {#if attachOpen}
          <div class="amenu" role="menu">
            <button type="button" class="ai" role="menuitem" onclick={pickImage}><Icon name="image" size={13} /> Image<span class="hp">paste / drop too</span></button>
            <button type="button" class="ai" role="menuitem" onclick={pickFiles}><Icon name="clip" size={13} /> Files<span class="hp">uploaded</span></button>
            <button type="button" class="ai" role="menuitem" onclick={pickFolder}><Icon name="folder" size={13} /> Folder…<span class="hp">from this Mac, in place</span></button>
          </div>
        {/if}
      </div>
      <div class="grow">
        <Textarea bind:this={ta} bind:value={text} autosize rows={1} maxRows={4} mono={false} {onkey} {onpaste}
          placeholder={busy ? (S.narrow ? `${me} is working — send to steer…` : `${me} is working — messages you send now steer the current turn…`) : (S.narrow ? `Message ${me}` : `Message ${me}   (Enter to send · Shift+Enter new line · / for commands)`)}
          onenter={send} />
      </div>
      <div class="send">
        {#if busy}<Button variant="danger" onclick={() => call('chat.stop', { topic })}><Icon name="stop" size={12} /> Stop</Button>{/if}
        <Button variant="primary" disabled={(!text.trim() && !atts.length && !docs.length && !paths.length) || sending} onclick={send}><Icon name="send" size={12} />{#if !S.narrow} Send{/if}</Button>
        {#if S.narrow}<Button variant="ghost" class="iconbtn" title="More" onclick={() => (moreBtns = !moreBtns)}>⋯</Button>{/if}
      </div>
    </div>
    <div class="btns" class:hide={S.narrow && !moreBtns}>
      <div class="mode" title="quiet: just the conversation · verbose: also the live reasoning and tool calls">
        <span>activity</span><Segmented size="sm" value={S.activityMode} options={modes} onchange={setActivityMode} />
      </div>
      <span class="vsep"></span>
      <Button variant={clearArmed ? 'danger' : 'ghost'} size="sm" onclick={clear} title={clearArmed ? 'Click again to clear' : 'Clear the conversation'}><Icon name="trash" size={12} /> {clearArmed ? 'Sure?' : 'Clear'}</Button>
      <Button variant="ghost" size="sm" onclick={compact} title="Compact the context now"><Icon name="compact" size={12} /> Compact</Button>
      <Button variant="ghost" size="sm" onclick={exportChat} title="Download the conversation as Markdown"><Icon name="dl" size={12} /> Export</Button>
      <span class="vsep"></span>
      <Button variant="ghost" size="sm" onclick={openQuick} title="A small, self-contained request run outside this conversation — its own fresh session, no memory recall"><Icon name="send" size={12} /> Quick Ask</Button>
      <span class="grow"></span>
      {#if ctxUse?.window}
        {@const pct = Math.min(100, Math.round((ctxUse.context / ctxUse.window) * 100))}
        <span class="ctxind" title={`context ${fmtTokens(ctxUse.context)} of a ${fmtTokens(ctxUse.window)} window (estimated) — compacting frees context`}>
          <span class="mini"><span class="fill" class:hot={pct >= 80} style={`width:${pct}%`}></span></span>
          <span class="pct" class:hot={pct >= 80}>{pct}%</span>
        </span>
      {/if}
    </div>
  </div>
</div>
</div>

<PathPicker bind:open={pathOpen} onpick={addPaths} />

<Modal bind:open={quickOpen} title="Quick Ask" width={1400}>
  <!-- almost-full-size on purpose: the button that opens this lives at the bottom of the page, but Modal
       itself always anchors near the top of the screen — reserving a tall frame here (rather than letting it
       shrink to its content) keeps the input near the bottom of that frame, close to where the mouse already
       is, instead of forcing a long trip to the top for a "quick" ask. -->
  <div class="qframe">
    <div class="qhint sm mute">Runs as a fresh, minimal turn — no chat history, no memory recall. Good for small, self-contained asks like "translate a short paragraph".</div>
    <div class="qlog-wrap">
      {#if quickLog.length}
        <div class="qlog">
          {#each quickLog as { q, a } (q + a)}
            <div class="qpair"><div class="qq">{q}</div><div class="qa">{a}</div></div>
          {/each}
        </div>
      {:else}
        <div class="qempty mute sm">Ask away — the answer will appear here.</div>
      {/if}
    </div>
    <div class="qinput">
      <div class="grow">
        <Textarea bind:value={quickText} rows={2} maxRows={6} autosize mono={false} placeholder="e.g. translate a short paragraph"
          onenter={quickSend} disabled={quickBusy} />
      </div>
      <Button variant="primary" disabled={!quickText.trim() || quickBusy} loading={quickBusy} onclick={quickSend}><Icon name="send" size={12} /> Ask</Button>
    </div>
  </div>
</Modal>

<style>
  .shell { display: flex; gap: 6px; height: 100%; min-height: 0; }
  .page { display: flex; flex-direction: column; gap: 6px; height: 100%; min-height: 0; flex: 1; min-width: 0; }
  .drawer { display: flex; min-height: 0; }
  .scrim { display: none; }
  @media (max-width: 820px) {
    .drawer { position: fixed; left: 0; top: 0; bottom: 0; z-index: 60; transform: translateX(-105%); transition: transform 0.18s; }
    .shell.open .drawer { transform: none; }
    .shell.open .scrim { display: block; position: fixed; inset: 0; z-index: 59; background: rgba(0, 0, 0, 0.5); border: 0; }
  }
  .log-wrap { position: relative; flex: 1; min-height: 0; display: flex; }
  .log { flex: 1; border: 1px solid var(--line); background: var(--panel-bg); padding: 6px 10px 8px; display: flex; flex-direction: column; gap: 6px; }

  /* ── messages: compact terminal rows — who: text ts — no boxes, no wasted space ── */
  .m { display: flex; gap: 8px; align-items: baseline; }
  .askrow { align-items: flex-start; }
  .askbox { flex: 1; min-width: 0; padding: 4px 8px; border: 1px solid var(--attn-dim); background: var(--attn-bg); }
  .who { flex: none; font-weight: 600; }
  .agent .who { color: var(--fg-hi); }
  .agent .tx { color: var(--fg); }
  /* interim: the run's one-line progress notes between tool calls — present but de-emphasized */
  .agent.interim .who { color: var(--fg-dim); white-space: nowrap; }
  .agent.interim .tx { color: var(--fg-dim); }
  .agent.interim .ts { opacity: 0.6; }
  .user { margin-left: 22px; }
  .user .who { color: var(--accent); }
  .user .tx { color: var(--accent-hi); }
  .sys .who { color: var(--fg-mute); } .sys .tx { color: var(--fg-dim); font-size: 0.95em; }
  .sys.bad .who, .sys.bad .tx { color: var(--err); }
  .tx { min-width: 0; flex: 1; line-height: 1.5; }
  .gl { display: inline-block; width: 1.5em; text-align: center; margin-right: 2px; opacity: 0.85; font-size: 0.9em; }
  .ts { flex: none; width: 38px; text-align: right; font-size: 10px; font-variant-numeric: tabular-nums; color: var(--fg-mute); align-self: flex-start; padding-top: 3px; line-height: 1.5; }
  .user .ts { color: var(--accent-dim, var(--fg-mute)); }
  .day { display: flex; align-items: center; gap: 10px; margin: 8px 0 2px; color: var(--fg-mute); font-size: 10.5px; text-transform: uppercase; letter-spacing: 0.1em; }
  .day::before, .day::after { content: ''; flex: 1; height: 1px; background: var(--line-2); }
  .mv { font-size: 10px; text-transform: uppercase; letter-spacing: 0.08em; color: var(--fg-faint); margin: 4px 0 -2px 22px; }
  /* the "remembered" footer under an agent reply: dimmer than the interim notes — a trail to inspect,
     not part of the conversation — collapsed to a one-line toggle until the reader asks for it */
  .remem { margin: -3px 0 0 22px; display: flex; flex-direction: column; gap: 2px; }
  .rtg { background: none; border: 0; padding: 0; font: inherit; font-size: 10px; text-transform: uppercase; letter-spacing: 0.08em; color: var(--fg-faint); cursor: pointer; }
  .rtg:hover { color: var(--fg-dim); }
  .rfs { display: flex; flex-direction: column; gap: 1px; margin-left: 10px; padding-left: 7px; border-left: 1px solid var(--line-3); }
  .rf { font-size: var(--fs-sm); color: var(--fg-mute); line-height: 1.45; }
  .rb { color: var(--fg-faint); }
  .page.drag .log { outline: 2px dashed var(--accent); outline-offset: -4px; }
  .pics { display: flex; flex-wrap: wrap; gap: 6px; margin-top: 4px; }
  .steertag { flex: none; align-self: flex-start; font-size: 9.5px; text-transform: uppercase; letter-spacing: 0.08em; color: var(--attn); border: 1px solid var(--attn-dim); padding: 0 5px; margin-right: 6px; }
  .m.steer .tx { border-left: 2px solid var(--attn-dim); padding-left: 6px; }
  .pics img { max-width: 220px; max-height: 160px; border: 1px solid var(--line-2); display: block; }

  /* ── the live turn, inline: a slim left-bordered strip, one status line + the timeline ── */
  .live { border-left: 2px solid var(--info); padding-left: 8px; margin-left: 8px; min-width: 0; }
  .live.sub { margin-left: 30px; border-left-color: var(--accent-dim); }
  .live.done { opacity: 0.7; }
  .lhd { display: flex; align-items: center; gap: 6px; min-width: 0; }
  .lhd .ts { width: auto; padding-top: 0; align-self: center; }
  .lglyph { display: inline-flex; color: var(--fg-mute); }
  .lnm { color: var(--fg-dim); font-weight: 600; font-size: 11px; white-space: nowrap; }
  .phase { font-size: 9.5px; text-transform: uppercase; letter-spacing: 0.06em; color: var(--info); }
  /* the activity bar rides next to the phase word: the same slim equalize bar the splash screen
     uses, wired to the run's live token-arrival rate — it ticks at the real output speed while
     the model streams and falls back to an ambient scroll through silent tool work */
  .actbar { width: 56px; flex: none; align-self: center; opacity: 0.75; }
  .subtag { font-size: 9px; text-transform: uppercase; letter-spacing: 0.08em; color: var(--fg-faint); border: 1px solid var(--line-3); padding: 0 4px; }
  .subt { font-size: 10px; color: var(--fg-faint); white-space: nowrap; max-width: 18em; overflow: hidden; text-overflow: ellipsis; } /* what the child is doing, next to its tag */
  .grow { flex: 1; }
  .ctxbar { flex: none; width: 90px; height: 3px; background: var(--bg-3); align-self: center; }
  .ctxbar .fill { display: block; height: 100%; background: var(--info); box-shadow: 0 0 5px var(--info); }
  .tl { display: flex; flex-direction: column; gap: 3px; min-width: 0; margin: 2px 0 0 2px; }
  .think { border-left: 1px solid var(--line-3); padding-left: 7px; color: var(--fg-mute); font-size: var(--fs-sm); line-height: 1.45; max-height: 170px; overflow-y: auto; }
  .stream { color: var(--fg); line-height: 1.5; }
  .note { color: var(--fg-mute); font-size: var(--fs-sm); font-style: italic; }
  .tl :global(.tool-card) { margin-left: 14px; background: color-mix(in srgb, var(--bg-2) 55%, transparent); }

  .atts { display: flex; flex-wrap: wrap; gap: 6px; }
  .chips { display: flex; flex-wrap: wrap; gap: 5px; }
  .att { position: relative; }
  .att img { height: 54px; max-width: 110px; object-fit: cover; border: 1px solid var(--line-2); display: block; }
  .att .rm { position: absolute; top: -6px; right: -6px; width: 16px; height: 16px; padding: 0; line-height: 14px; text-align: center; background: var(--bg-2); border: 1px solid var(--line-3); color: var(--fg-hi); border-radius: 50%; }
  .pill { position: absolute; left: 50%; bottom: 30px; transform: translateX(-50%); }
  .pill.top { top: 8px; bottom: auto; }
  .mode { display: flex; align-items: center; gap: 6px; font-size: 10px; text-transform: uppercase; letter-spacing: 0.1em; color: var(--fg-faint); }
  .row { display: flex; gap: 6px; align-items: flex-end; }
  /* the composer's single-line height is pinned — 18px line box + 8px padding + 2px border = 28px —
     so the toolbar buttons can match it exactly; the textarea's natural height lands a pixel or two
     off 26px and the buttons drift out of line with it otherwise */
  .row :global(textarea) { line-height: 18px; min-height: 28px; }
  /* the toolbar buttons match the textarea's single-line height and stay pinned to its bottom edge as it grows */
  .row :global(.iconbtn) { width: 28px; height: 28px; padding: 0; flex: none; }
  .attach { position: relative; }
  .attach :global(.iconbtn) { font-size: 15px; font-weight: 700; }
  .amenu { position: absolute; left: 0; bottom: 100%; margin-bottom: 4px; min-width: 190px; background: var(--bg-1); border: 1px solid var(--line-3); box-shadow: 0 8px 28px rgba(0, 0, 0, 0.7); z-index: 20; }
  .ai { display: flex; align-items: center; gap: 8px; width: 100%; padding: 5px 10px; background: none; border: 0; color: var(--fg); text-align: left; cursor: pointer; }
  .ai:hover { background: var(--bg-3); color: var(--fg-hi); }
  .ai .hp { margin-left: auto; font-size: 9.5px; }
  .send { display: flex; gap: 4px; flex: none; }
  .send :global(.btn) { height: 28px; text-transform: uppercase; letter-spacing: 0.05em; }
  /* the conversation's context usage, right end of the button row: how full the window stands before
     a turn compacts (80% is where it does; the indicator goes hot there) */
  .ctxind { display: inline-flex; align-items: center; gap: 6px; flex: none; }
  .mini { display: inline-block; width: 44px; height: 3px; background: var(--bg-3); }
  .mini .fill { display: block; height: 100%; background: var(--info); box-shadow: 0 0 5px var(--info); }
  .mini .fill.hot { background: var(--warn); box-shadow: 0 0 5px var(--warn); }
  .ctxind .pct { font-size: 10px; color: var(--fg-faint); font-variant-numeric: tabular-nums; }
  .ctxind .pct.hot { color: var(--warn); }
  /* the planner's outline while the turn it described is running (agent/plan.go) — gone with the run */
  .wplan { flex: none; border: 1px solid var(--line-3); background: var(--panel-bg); padding: 5px 10px 6px; }
  .wplan-hd { font-size: 10px; letter-spacing: 0.1em; text-transform: uppercase; color: var(--fg-mute); white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
  .wplan-t { letter-spacing: 0; text-transform: none; color: var(--fg-dim); }
  .wplan-steps { margin: 3px 0 0; padding: 0; list-style: none; counter-reset: wstep; }
  .wplan-steps li { counter-increment: wstep; display: flex; align-items: baseline; gap: 8px; font-size: var(--fs-sm); color: var(--fg-dim); line-height: 1.45; }
  .wplan-steps li::before { content: counter(wstep); flex: none; width: 12px; text-align: right; color: var(--fg-faint); font-variant-numeric: tabular-nums; }
  /* task-born questions, pinned above the composer — same look as App's askbar */
  .pinasks { flex: none; border: 1px solid var(--attn); background: var(--attn-bg); box-shadow: var(--glow-attn); padding: 5px 8px; display: flex; flex-direction: column; gap: 6px; }
  .pinrow { display: flex; align-items: center; gap: 8px; background: none; border: 0; padding: 2px 4px; color: var(--fg-hi); font: inherit; font-size: var(--fs-sm); cursor: pointer; text-align: left; }
  .pinrow:hover .pbtn { border-color: var(--attn); color: var(--fg-hi); }
  .pglyph { display: inline-flex; color: var(--attn); }
  .ptxt { color: var(--fg-dim); }
  .pbtn { flex: none; border: 1px solid var(--attn-dim); border-radius: var(--r); padding: 1px 9px; color: var(--fg-dim); font-size: var(--fs-sm); }
  .mb8 { margin-bottom: 8px; }
  .vsep { width: 1px; height: 14px; background: var(--line-2); margin: 0 2px; }
  .input { position: relative; display: flex; flex-direction: column; gap: 5px; flex: none; }
  .btns { display: flex; flex-wrap: wrap; row-gap: 4px; gap: 6px; align-items: center; }
  @media (max-width: 820px) {
    .btns { flex-wrap: wrap; }
    .btns.hide { display: none; }
    .mode { flex-basis: 100%; }
    .ts { display: none; }
    .user { margin-left: 0; }
    .live.sub { margin-left: 8px; }
    .log { padding: 6px 8px 8px; }
    .row { gap: 4px; }
    .row :global(textarea) { min-height: 40px; }
    .row :global(.iconbtn) { width: 40px; height: 40px; }
    .send :global(.btn) { height: 40px; min-width: 44px; }
  }
  .menu { position: absolute; left: 0; bottom: 100%; margin-bottom: 4px; min-width: min(380px, 92vw); max-width: 100%; background: var(--bg-1); border: 1px solid var(--line-3); box-shadow: 0 8px 28px rgba(0, 0, 0, 0.7); z-index: 20; }
  .cm { display: flex; gap: 10px; align-items: baseline; padding: 3px 10px; cursor: pointer; }
  .cm.on { background: var(--bg-4); }
  .cm b { color: var(--fg-hi); font-weight: 500; } .ar { color: var(--accent); font-size: var(--fs-sm); } .hp { color: var(--fg-mute); font-size: var(--fs-sm); margin-left: auto; }
  .qframe { display: flex; flex-direction: column; gap: 10px; min-height: 70vh; }
  .qhint { line-height: 1.4; flex: none; }
  .qlog-wrap { flex: 1; min-height: 0; display: flex; flex-direction: column; }
  .qlog { flex: 1; display: flex; flex-direction: column; gap: 8px; overflow: auto; }
  .qempty { flex: 1; display: flex; align-items: center; justify-content: center; text-align: center; }
  .qpair { border-top: 1px solid var(--line-2); padding-top: 6px; }
  .qq { color: var(--fg-dim); font-size: var(--fs-sm); text-transform: uppercase; letter-spacing: 0.06em; margin-bottom: 3px; }
  .qa { white-space: pre-wrap; }
  .qinput { display: flex; gap: 6px; align-items: flex-end; flex: none; }
</style>
