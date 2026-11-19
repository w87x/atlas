<script>
  // a clickable row is also reachable and operable from the keyboard (not when the key was meant for a button inside it)
  const rowKey = (e) => { if ((e.key === 'Enter' || e.key === ' ') && e.target === e.currentTarget) { e.preventDefault(); e.currentTarget.click(); } };
  import { masonry } from '../lib/masonry.js';
  import { S, call, listen, go, ago, until, openRef, toast, kindIcon, loadChats } from '../lib/store.svelte.js';
  import { ASKS_ON_TODAY } from '../lib/chatAsks.js';
  import Panel from '../lib/ui/Panel.svelte';
  import Button from '../lib/ui/Button.svelte';
  import Icon from '../lib/ui/Icon.svelte';
  import Empty from '../lib/ui/Empty.svelte';
  import Glyph from '../lib/ui/Glyph.svelte';
  import Segmented from '../lib/ui/Segmented.svelte';
  import TaskReview from '../lib/TaskReview.svelte';
  import TaskAnswer from '../lib/TaskAnswer.svelte';
  import AskCard from '../lib/AskCard.svelte';

  let d = $state(null);
  let busy = $state(false);

  // pending asks rendered here as big answerable cards (openRef routes "ask:N" refs here); the App bar
  // carries any overflow, so nothing pending is ever unreachable
  const askCards = $derived(S.asks.slice(0, ASKS_ON_TODAY));
  const asksMore = $derived(S.asks.length - askCards.length);
  const asksTotal = $derived(d?.needs_attention.length ? d.needs_attention.length + S.asks.length : S.asks.length);
  // a ref routed here (the bell, openRef's "ask:" family) names the card to bring into view
  $effect(() => {
    const id = S.focusAsk;
    if (!id) return;
    S.focusAsk = null;
    document.getElementById('ask-' + id)?.scrollIntoView({ behavior: 'smooth', block: 'center' });
  });

  async function load() {
    busy = true;
    const r = await call('today.get', {}, { quiet: true });
    busy = false;
    if (r) d = r;
  }
  $effect(() => {
    load();
    // any of these changing likely means this page is stale — cheap to just refetch rather than patch in place
    return listen('task.update', load), listen('briefing.new', load), listen('chats.suggestions', load);
  });
  $effect(() => {
    const i = setInterval(load, 20000);
    return () => clearInterval(i);
  });

  // whole-page layout: the panels ("cards") or one list with a header per section — remembered per browser
  let layout = $state((() => { try { return localStorage.getItem('assistant.todayLayout') === 'list' ? 'list' : 'cards'; } catch { return 'cards'; } })());
  $effect(() => { try { localStorage.setItem('assistant.todayLayout', layout); } catch {} });
  const kindLabel = { waiting_input: 'Waiting for your answer', partial: 'Stopped early', failed: 'Failed', briefing: 'Briefings', plugin: 'New tools to review', ingest: 'Documents to learn', chat_merge: 'Chats to tidy', chat_split: 'Chats to tidy', chat_archive: 'Chats to tidy', chat_retitle: 'Chats to tidy' };
  const attnGroups = $derived.by(() => {
    const m = new Map();
    for (const it of d?.needs_attention || []) { if (!m.has(it.kind)) m.set(it.kind, []); m.get(it.kind).push(it); }
    return [...m].map(([kind, items]) => ({ kind, label: kindLabel[kind] || kind, items }));
  });
  // what was produced, grouped by where it came from: autonomous work, briefings, and the requests you made (many are
  // one-line chat exchanges, so that group is shortened until asked for)
  const originLabel = { auto: 'Autonomous work', briefing: 'Briefings', request: 'Your requests' };
  const prodGroups = $derived.by(() => {
    const m = { auto: [], briefing: [], request: [] };
    for (const it of d?.produced || []) (m[it.origin] || m.auto).push(it);
    return ['auto', 'briefing', 'request'].filter((k) => m[k].length).map((k) => ({ key: k, label: originLabel[k], items: m[k] }));
  });
  let prodOpen = $state({});
  const PROD_SHOW = 4;
  let reviewId = $state(0);
  let answerId = $state(0);
  async function dismissTask(it, e) { e.stopPropagation(); if (await call('tasks.ack', { id: Number(it.ref.slice(5)) })) load(); }

  function openProject(p) { S.memoryBank = p.bank_id; go('memory'); }

  const me = $derived(S.status?.name || 'Atlas');
  async function askTodo(it) {
    if (await call('chat.send', { text: `todo: ${it.text} — what's the status? Work it if it still matters, and tell me where it stands.`, topic: '' })) {
      toast(`Asking ${me} about ${it.text}`);
      go('chat');
    }
  }

  const empty = $derived(d && !S.asks.length && !d.needs_attention?.length && !d.working_on?.length && !d.produced?.length && !d.commitments?.length && !d.projects?.length && !d.todos?.length);

  // live run per task id, so a "working on now" row can show its context-compaction count as it happens
  const runByTask = $derived.by(() => {
    const m = {};
    for (const r of Object.values(S.runs)) if (r.task) m[r.task] = r;
    return m;
  });
</script>

<div class="pg">
  <div class="bar">
    <Segmented size="sm" bind:value={layout} options={[{ value: 'cards', label: 'cards' }, { value: 'list', label: 'list' }]} />
    <span class="grow"></span>
    <Button size="sm" variant="ghost" onclick={load} loading={busy} title="Refresh"><Icon name="refresh" size={11} /></Button>
  </div>

  <div class="body scroll">
{#snippet attn(it)}
      <!-- svelte-ignore a11y_no_noninteractive_element_to_interactive_role -->
      <li class="row click" role="button" tabindex="0" onkeydown={rowKey} onclick={() => openRef(it.ref)}>
        <span class="ic attn"><Icon name={kindIcon[it.kind] || 'warn'} size={13} /></span>
        <div class="txt"><span class="hi">{it.title}</span>{#if it.sub}<span class="sub">{it.sub}</span>{/if}</div>
        {#if it.kind.startsWith('chat_')}
          <Button size="sm" variant="accent" onclick={async (e) => { e.stopPropagation(); if (await call('chats.suggestion.accept', { id: Number(it.ref.slice(8)) })) { toast('Done'); loadChats(); load(); } }}>{ { chat_merge: 'Merge', chat_split: 'Move them', chat_archive: 'Archive', chat_retitle: 'Rename' }[it.kind] }</Button>
          <Button size="sm" variant="ghost" title="Not needed — it will not be suggested again" onclick={async (e) => { e.stopPropagation(); if (await call('chats.suggestion.dismiss', { id: Number(it.ref.slice(8)) })) load(); }}>Dismiss</Button>
        {/if}
        {#if it.kind === 'waiting_input'}
          <Button size="sm" variant="accent" onclick={(e) => { e.stopPropagation(); answerId = Number(it.ref.slice(5)); }}>Answer</Button>
        {/if}
        {#if it.kind === 'partial' || it.kind === 'failed'}
          <Button size="sm" variant="accent" onclick={(e) => { e.stopPropagation(); reviewId = Number(it.ref.slice(5)); }}>Review</Button>
          <Button size="sm" variant="ghost" title="I've seen it — remove from this list" onclick={(e) => dismissTask(it, e)}>Dismiss</Button>
        {/if}
        <span class="when mute sm">{ago(it.at)}</span>
      </li>
    {/snippet}
    {#snippet attnbelt()}
      {#each askCards as a (a.id)}<div class="acard" id="ask-{a.id}"><AskCard ask={a} /></div>{/each}
      {#if asksMore > 0}<div class="bmore mute sm">+{asksMore} more question{asksMore === 1 ? '' : 's'} in the bar above</div>{/if}
    {/snippet}
    {#snippet todo(it)}
      <li class="row">
        <span class="ic"><Icon name="tasks" size={13} /></span>
        <div class="txt"><span class="hi">{it.text}</span>{#if it.note}<span class="sub">{it.note}</span>{/if}</div>
        <Button size="sm" variant="ghost" title={`Ask ${me} about this`} onclick={() => askTodo(it)}>Ask</Button>
        <span class="when mute sm">{ago(it.created_at)}</span>
      </li>
    {/snippet}
    {#snippet working(w)}
      {@const compactions = runByTask[w.task_id]?.compactions}
      <!-- svelte-ignore a11y_no_noninteractive_element_to_interactive_role -->
      <li class="row click" role="button" tabindex="0" onkeydown={rowKey} onclick={() => { go('tasks'); S.selectedTask = w.task_id; }}>
        <span class="ic ok"><Glyph name={w.agent} size={14} /></span>
        <div class="txt"><span class="hi">{w.title || 'working…'}</span><span class="sub">atlas</span></div>
        {#if w.idle_s > 300}<span class="quiet" title="no model call, tool call or output for a while — it may be stuck">quiet {Math.round(w.idle_s / 60)}m</span>{/if}
        {#if compactions}<span class="compact-badge" title="{compactions} context compaction{compactions === 1 ? '' : 's'} — this task's context was getting long and was condensed">⟲ {compactions}</span>{/if}
        <span class="when mute sm">{ago(w.started)}</span>
      </li>
    {/snippet}
    {#snippet prodGroup(g)}
      <li class="ghead">{g.label} <span class="mute">{g.items.length}</span></li>
      {#each prodOpen[g.key] ? g.items : g.items.slice(0, PROD_SHOW) as it}{@render produced(it)}{/each}
      {#if g.items.length > PROD_SHOW}
        <li class="more"><button type="button" class="lnk" onclick={() => (prodOpen[g.key] = !prodOpen[g.key])}>{prodOpen[g.key] ? 'show fewer' : `show ${g.items.length - PROD_SHOW} more`}</button></li>
      {/if}
    {/snippet}
    {#snippet produced(it)}
      <!-- svelte-ignore a11y_no_noninteractive_element_to_interactive_role -->
      <li class="row click" role="button" tabindex="0" onkeydown={rowKey} onclick={() => openRef(it.ref)}>
        <span class="ic"><Icon name={kindIcon[it.kind] || 'check'} size={13} /></span>
        <div class="txt"><span class="hi">{it.title}</span>{#if it.sub}<span class="sub">{it.origin === 'request' ? '↳ ' : ''}{it.sub}</span>{/if}</div>
        <span class="when mute sm">{ago(it.at)}</span>
      </li>
    {/snippet}
    {#snippet coming(c)}
      <!-- svelte-ignore a11y_no_noninteractive_element_to_interactive_role -->
      <li class="row click" role="button" tabindex="0" onkeydown={rowKey} onclick={() => go('autonomy')}>
        <span class="ic"><Icon name={c.kind === 'cron' ? 'compact' : 'auto'} size={13} /></span>
        <div class="txt"><span class="hi">{c.title}</span></div>
        <span class="when mute sm">{until(c.due)}</span>
      </li>
    {/snippet}
    {#snippet project(p)}
      <!-- svelte-ignore a11y_no_noninteractive_element_to_interactive_role -->
      <li class="row click" role="button" tabindex="0" onkeydown={rowKey} onclick={() => openProject(p)}>
        <span class="ic"><Icon name="folder" size={13} /></span>
        <div class="txt"><span class="hi">{p.bank}</span><span class="sub">{p.facts} fact{p.facts === 1 ? '' : 's'}</span></div>
        <span class="when mute sm">idle {p.idle_days}d</span>
      </li>
    {/snippet}

    {#if !d}
      <Empty>loading…</Empty>
    {:else if empty}
      <Empty>nothing needs you right now — nothing is running, and nothing new was produced in the last day</Empty>
    {:else if layout === 'list'}
      <Panel flush>
        <ul class="list">
          {#if d.needs_attention.length || askCards.length}
            <li class="shead attn">Needs your attention <span class="mute">{asksTotal}</span></li>
            {#if askCards.length}
              <li class="belt">{@render attnbelt()}</li>
            {/if}
            {#if d.needs_attention.length}
              {#each attnGroups as g (g.kind)}
                {#if attnGroups.length > 1}<li class="ghead">{g.label} <span class="mute">{g.items.length}</span></li>{/if}
                {#each g.items as it}{@render attn(it)}{/each}
              {/each}
            {/if}
          {/if}
          {#if d.todos?.length}
            <li class="shead">To-do <span class="mute">{d.todos.length}</span></li>
            {#each d.todos as it}{@render todo(it)}{/each}
          {/if}
          {#if d.working_on.length}
            <li class="shead">Working on now <span class="mute">{d.working_on.length}</span></li>
            {#each d.working_on as w}{@render working(w)}{/each}
          {/if}
          {#if d.produced.length}
            <li class="shead">Produced today <span class="mute">{d.produced.length}</span></li>
            {#each prodGroups as g}{@render prodGroup(g)}{/each}
          {/if}
          {#if d.commitments.length}
            <li class="shead">Coming up <span class="mute">{d.commitments.length}</span></li>
            {#each d.commitments as c}{@render coming(c)}{/each}
          {/if}
          {#if d.projects.length}
            <li class="shead">Projects awaiting a next step <span class="mute">{d.projects.length}</span></li>
            {#each d.projects as p}{@render project(p)}{/each}
          {/if}
        </ul>
      </Panel>
    {:else}
      <div class="masonry" use:masonry style="--mw:320px">
        <Panel title="Needs your attention{asksTotal ? ` (${asksTotal})` : ''}" id="today.needs-your-attention" resizable flush>
          {#if !d.needs_attention.length && !askCards.length}<Empty>all clear</Empty>
          {:else}
            {#if askCards.length}<div class="belt">{@render attnbelt()}</div>{/if}
            {#if d.needs_attention.length}<ul class="list">{#each d.needs_attention as it}{@render attn(it)}{/each}</ul>{/if}
          {/if}
        </Panel>
        {#if d.todos}
          <Panel title="To-do{d.todos.length ? ` (${d.todos.length})` : ''}" id="today.to-do" resizable flush>
            {#if !d.todos.length}<Empty>nothing open — the agent adds to-dos in chat when work spans steps</Empty>
            {:else}<ul class="list">{#each d.todos as it}{@render todo(it)}{/each}</ul>{/if}
          </Panel>
        {/if}
        <Panel title="Working on now{d.working_on.length ? ` (${d.working_on.length})` : ''}" id="today.working-on-now" resizable flush>
          {#if !d.working_on.length}<Empty>nothing running</Empty>
          {:else}<ul class="list">{#each d.working_on as w}{@render working(w)}{/each}</ul>{/if}
        </Panel>
        <Panel title="Produced today{d.produced.length ? ` (${d.produced.length})` : ''}" id="today.produced-today" resizable flush>
          {#if !d.produced.length}<Empty>nothing finished in the last day</Empty>
          {:else}<ul class="list">{#each prodGroups as g}{@render prodGroup(g)}{/each}</ul>{/if}
        </Panel>
        <Panel title="Coming up{d.commitments.length ? ` (${d.commitments.length})` : ''}" id="today.coming-up" resizable flush>
          {#if !d.commitments.length}<Empty>nothing scheduled in the next 2 days</Empty>
          {:else}<ul class="list">{#each d.commitments as c}{@render coming(c)}{/each}</ul>{/if}
        </Panel>
        <Panel title="Projects awaiting a next step{d.projects.length ? ` (${d.projects.length})` : ''}" id="today.projects-awaiting-a-next-step" resizable flush>
          {#if !d.projects.length}<Empty>no active project has gone quiet</Empty>
          {:else}<ul class="list">{#each d.projects as p}{@render project(p)}{/each}</ul>{/if}
        </Panel>
      </div>
    {/if}
  </div>
</div>

<TaskReview taskId={reviewId} onclose={() => (reviewId = 0)} ondone={load} />
<TaskAnswer taskId={answerId} onclose={() => (answerId = 0)} ondone={load} />

<style>
  .quiet { font-size: 10px; color: var(--attn); border: 1px solid var(--attn-dim); padding: 0 5px; white-space: nowrap; }
  .more { list-style: none; padding: 4px 10px 6px; }
  .ghead { list-style: none; padding: 6px 10px 2px; font-size: 10px; text-transform: uppercase; letter-spacing: 0.12em; color: var(--fg-mute); border-top: 1px solid var(--line-2); }
  .ghead:first-child { border-top: 0; }
  .shead { list-style: none; padding: 9px 10px 4px; font-size: 11px; font-weight: 700; text-transform: uppercase; letter-spacing: 0.14em; color: var(--fg-dim); background: var(--bg-1); border-top: 1px solid var(--line-2); border-bottom: 1px solid var(--line-2); }
  .shead:first-child { border-top: 0; }
  .shead.attn { color: var(--attn-hi); }
  .pg { display: flex; flex-direction: column; gap: 6px; height: 100%; min-height: 0; }
  .bar { display: flex; align-items: center; gap: 8px; flex: none; }
  .body { flex: 1; min-height: 0; }
  .list { list-style: none; margin: 0; padding: 0; }
  .row { display: flex; align-items: center; gap: 8px; padding: 7px 10px; border-bottom: 1px solid var(--line); }
  .row:last-child { border-bottom: none; }
  .row.click { cursor: pointer; }
  .row.click:hover { background: var(--bg-1); }
  .ic { flex: none; display: flex; color: var(--fg-mute); }
  .ic.attn { color: var(--attn-hi); }
  .ic.ok { color: var(--ok); }
  .txt { flex: 1; min-width: 0; display: flex; flex-direction: column; gap: 1px; }
  .txt .hi { font-size: var(--fs-sm); color: var(--fg-hi); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  .txt .sub { font-size: 11px; color: var(--fg-dim); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  .when { flex: none; white-space: nowrap; }
  .compact-badge { flex: none; font-size: 10px; color: var(--fg-mute); border: 1px solid var(--line-2); border-radius: var(--r); padding: 0 4px; }
  /* pending-ask cards: the same attn box look as the chat's inline ask rows and App's askbar */
  .belt { list-style: none; display: flex; flex-direction: column; gap: 6px; padding: 7px 10px; border-bottom: 1px solid var(--line-2); }
  .belt .acard { border: 1px solid var(--attn-dim); background: var(--attn-bg); padding: 8px 10px; }
  .belt .bmore { padding: 0 2px; }
</style>
