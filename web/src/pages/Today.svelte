<script>
  import { masonry } from '../lib/masonry.js';
  import { S, call, listen, toast, loadChats } from '../lib/store.svelte.js';
  import { ASKS_ON_TODAY } from '../lib/chatAsks.js';
  import Panel from '../lib/ui/Panel.svelte';
  import Button from '../lib/ui/Button.svelte';
  import Icon from '../lib/ui/Icon.svelte';
  import Empty from '../lib/ui/Empty.svelte';
  import Segmented from '../lib/ui/Segmented.svelte';
  import TaskReview from '../lib/TaskReview.svelte';
  import TaskAnswer from '../lib/TaskAnswer.svelte';
  import AskBelt from '../lib/today/AskBelt.svelte';
  import AttnRow from '../lib/today/AttnRow.svelte';
  import TodoRow from '../lib/today/TodoRow.svelte';
  import WorkingRow from '../lib/today/WorkingRow.svelte';
  import ProducedRow from '../lib/today/ProducedRow.svelte';
  import ComingRow from '../lib/today/ComingRow.svelte';
  import ProjectRow from '../lib/today/ProjectRow.svelte';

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

  // The calm default: only what needs you and what is running are laid out. The quieter sections
  // wait behind their headers, count first, until opened — history comes on request, not upfront.
  // Open/closed persists in the same keys the collapsible panels own (assistant.panel.<id>.open),
  // so both layouts agree, and the cards panels stay in sync through bind:open.
  const SECS = [
    { k: 'todos', id: 'today.to-do', label: 'To-do' },
    { k: 'produced', id: 'today.produced-today', label: 'Produced today' },
    { k: 'coming', id: 'today.coming-up', label: 'Coming up' },
    { k: 'projects', id: 'today.projects-awaiting-a-next-step', label: 'Projects awaiting a next step' },
  ];
  let secOpen = $state((() => {
    const m = {};
    for (const s of SECS) { try { m[s.k] = localStorage.getItem('assistant.panel.' + s.id + '.open') === '1'; } catch { m[s.k] = false; } }
    return m;
  })());
  function toggleSec(s) {
    secOpen[s.k] = !secOpen[s.k];
    try { localStorage.setItem('assistant.panel.' + s.id + '.open', secOpen[s.k] ? '1' : '0'); } catch {}
  }
  const secCount = $derived({
    todos: d?.todos?.length || 0,
    produced: d?.produced?.length || 0,
    coming: d?.commitments?.length || 0,
    projects: d?.projects?.length || 0,
  });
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

  // needs-attention row actions — every one of them ends in a reload of the page
  async function chatSuggestion(id, accept) {
    if (await call(accept ? 'chats.suggestion.accept' : 'chats.suggestion.dismiss', { id })) {
      if (accept) { toast('Done'); loadChats(); }
      load();
    }
  }
  async function ackTask(id) { if (await call('tasks.ack', { id })) load(); }
  const openAnswer = (id) => (answerId = id);
  const openReview = (id) => (reviewId = id);

  const empty = $derived(d && !S.asks.length && !d.needs_attention?.length && !d.working_on?.length && !d.produced?.length && !d.commitments?.length && !d.projects?.length && !d.todos?.length);
</script>

<div class="pg">
  <div class="bar">
    <Segmented size="sm" bind:value={layout} options={[{ value: 'cards', label: 'cards' }, { value: 'list', label: 'list' }]} />
    <span class="grow"></span>
    <Button size="sm" variant="ghost" onclick={load} loading={busy} title="Refresh"><Icon name="refresh" size={11} /></Button>
  </div>

  <div class="body scroll">
    {#snippet prodGroup(g)}
      <li class="ghead">{g.label} <span class="mute">{g.items.length}</span></li>
      {#each prodOpen[g.key] ? g.items : g.items.slice(0, PROD_SHOW) as it}<ProducedRow {it} />{/each}
      {#if g.items.length > PROD_SHOW}
        <li class="more"><button type="button" class="lnk" onclick={() => (prodOpen[g.key] = !prodOpen[g.key])}>{prodOpen[g.key] ? 'show fewer' : `show ${g.items.length - PROD_SHOW} more`}</button></li>
      {/if}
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
              <li class="belt"><AskBelt cards={askCards} more={asksMore} /></li>
            {/if}
            {#if d.needs_attention.length}
              {#each attnGroups as g (g.kind)}
                {#if attnGroups.length > 1}<li class="ghead">{g.label} <span class="mute">{g.items.length}</span></li>{/if}
                {#each g.items as it}<AttnRow {it} onanswer={openAnswer} onreview={openReview} onchats={chatSuggestion} onack={ackTask} />{/each}
              {/each}
            {/if}
          {/if}
          {#if d.todos?.length || secOpen.todos}
            <li class="shead tgl"><button type="button" onclick={() => toggleSec(SECS[0])}><span class="chev" class:open={secOpen.todos}>▸</span> To-do <span class="mute">{secCount.todos}</span></button></li>
            {#if secOpen.todos}
              {#if d.todos?.length}{#each d.todos as it}<TodoRow {it} />{/each}{:else}<li class="secempty">nothing open — the agent adds to-dos in chat when work spans steps</li>{/if}
            {/if}
          {/if}
          {#if d.working_on.length}
            <li class="shead">Working on now <span class="mute">{d.working_on.length}</span></li>
            {#each d.working_on as w}<WorkingRow {w} />{/each}
          {/if}
          {#if d.produced.length || secOpen.produced}
            <li class="shead tgl"><button type="button" onclick={() => toggleSec(SECS[1])}><span class="chev" class:open={secOpen.produced}>▸</span> Produced today <span class="mute">{secCount.produced}</span></button></li>
            {#if secOpen.produced}
              {#if d.produced.length}{#each prodGroups as g}{@render prodGroup(g)}{/each}{:else}<li class="secempty">nothing finished in the last day</li>{/if}
            {/if}
          {/if}
          {#if d.commitments.length || secOpen.coming}
            <li class="shead tgl"><button type="button" onclick={() => toggleSec(SECS[2])}><span class="chev" class:open={secOpen.coming}>▸</span> Coming up <span class="mute">{secCount.coming}</span></button></li>
            {#if secOpen.coming}
              {#if d.commitments.length}{#each d.commitments as c}<ComingRow {c} />{/each}{:else}<li class="secempty">nothing scheduled in the next 2 days</li>{/if}
            {/if}
          {/if}
          {#if d.projects.length || secOpen.projects}
            <li class="shead tgl"><button type="button" onclick={() => toggleSec(SECS[3])}><span class="chev" class:open={secOpen.projects}>▸</span> Projects awaiting a next step <span class="mute">{secCount.projects}</span></button></li>
            {#if secOpen.projects}
              {#if d.projects.length}{#each d.projects as p}<ProjectRow {p} />{/each}{:else}<li class="secempty">no active project has gone quiet</li>{/if}
            {/if}
          {/if}
        </ul>
      </Panel>
    {:else}
      <div class="masonry" use:masonry style="--mw:320px">
        {#if d.needs_attention.length || askCards.length}
          <Panel title="Needs your attention{asksTotal ? ` (${asksTotal})` : ''}" id="today.needs-your-attention" resizable flush>
            {#if askCards.length}<div class="belt"><AskBelt cards={askCards} more={asksMore} /></div>{/if}
            {#if d.needs_attention.length}<ul class="list">{#each d.needs_attention as it}<AttnRow {it} onanswer={openAnswer} onreview={openReview} onchats={chatSuggestion} onack={ackTask} />{/each}</ul>{/if}
          </Panel>
        {/if}
        {#if d.working_on.length}
          <Panel title="Working on now{d.working_on.length ? ` (${d.working_on.length})` : ''}" id="today.working-on-now" resizable flush>
            <ul class="list">{#each d.working_on as w}<WorkingRow {w} />{/each}</ul>
          </Panel>
        {/if}
        {#if secCount.todos || secOpen.todos}
          <Panel collapsible bind:open={secOpen.todos} title="To-do{secCount.todos ? ` (${secCount.todos})` : ''}" id="today.to-do" resizable flush>
            {#if !d.todos?.length}<Empty>nothing open — the agent adds to-dos in chat when work spans steps</Empty>
            {:else}<ul class="list">{#each d.todos as it}<TodoRow {it} />{/each}</ul>{/if}
          </Panel>
        {/if}
        {#if secCount.produced || secOpen.produced}
          <Panel collapsible bind:open={secOpen.produced} title="Produced today{secCount.produced ? ` (${secCount.produced})` : ''}" id="today.produced-today" resizable flush>
            {#if !d.produced.length}<Empty>nothing finished in the last day</Empty>
            {:else}<ul class="list">{#each prodGroups as g}{@render prodGroup(g)}{/each}</ul>{/if}
          </Panel>
        {/if}
        {#if secCount.coming || secOpen.coming}
          <Panel collapsible bind:open={secOpen.coming} title="Coming up{secCount.coming ? ` (${secCount.coming})` : ''}" id="today.coming-up" resizable flush>
            {#if !d.commitments.length}<Empty>nothing scheduled in the next 2 days</Empty>
            {:else}<ul class="list">{#each d.commitments as c}<ComingRow {c} />{/each}</ul>{/if}
          </Panel>
        {/if}
        {#if secCount.projects || secOpen.projects}
          <Panel collapsible bind:open={secOpen.projects} title="Projects awaiting a next step{secCount.projects ? ` (${secCount.projects})` : ''}" id="today.projects-awaiting-a-next-step" resizable flush>
            {#if !d.projects.length}<Empty>no active project has gone quiet</Empty>
            {:else}<ul class="list">{#each d.projects as p}<ProjectRow {p} />{/each}</ul>{/if}
          </Panel>
        {/if}
      </div>
    {/if}
  </div>
</div>

<TaskReview taskId={reviewId} onclose={() => (reviewId = 0)} ondone={load} />
<TaskAnswer taskId={answerId} onclose={() => (answerId = 0)} ondone={load} />

<style>
  .more { list-style: none; padding: 4px 10px 6px; }
  .ghead { list-style: none; padding: 6px 10px 2px; font-size: 10px; text-transform: uppercase; letter-spacing: 0.12em; color: var(--fg-mute); border-top: 1px solid var(--line-2); }
  .ghead:first-child { border-top: 0; }
  .shead { list-style: none; padding: 9px 10px 4px; font-size: 11px; font-weight: 700; text-transform: uppercase; letter-spacing: 0.14em; color: var(--fg-dim); background: var(--bg-1); border-top: 1px solid var(--line-2); border-bottom: 1px solid var(--line-2); }
  .shead:first-child { border-top: 0; }
  .shead.attn { color: var(--attn-hi); }
  /* the calm sections: the header itself is the toggle — a full-width button that keeps the exact
     look of a static header, with a chevron that turns down when the section is open */
  .shead.tgl { padding: 0; }
  .shead.tgl button { display: flex; align-items: center; gap: 7px; width: 100%; padding: 9px 10px 4px; background: none; border: 0; font: inherit; font-size: 11px; font-weight: 700; text-transform: uppercase; letter-spacing: 0.14em; color: var(--fg-dim); cursor: pointer; }
  .shead.tgl button:hover { color: var(--fg-hi); }
  .chev { color: var(--fg-mute); transition: rotate 0.15s ease; }
  .chev.open { rotate: 90deg; }
  .secempty { list-style: none; padding: 10px; color: var(--fg-mute); font-size: var(--fs-sm); }
  .pg { display: flex; flex-direction: column; gap: 6px; height: 100%; min-height: 0; }
  .bar { display: flex; align-items: center; gap: 8px; flex: none; }
  .body { flex: 1; min-height: 0; }
  .list { list-style: none; margin: 0; padding: 0; }
  /* pending-ask cards: the same attn box look as the chat's inline ask rows and App's askbar */
  .belt { list-style: none; display: flex; flex-direction: column; gap: 6px; padding: 7px 10px; border-bottom: 1px solid var(--line-2); }
</style>
