<script>
  // Right rail for every page that has no dedicated widget: what needs you and what is
  // coming up — so the column earns its space instead of only repeating system counters.
  import { S, call, listen, go, ago, until, openRef, kindIcon } from '../lib/store.svelte.js';
  import Panel from '../lib/ui/Panel.svelte';
  import Icon from '../lib/ui/Icon.svelte';
  import Empty from '../lib/ui/Empty.svelte';
  import Button from '../lib/ui/Button.svelte';
  import TaskReview from '../lib/TaskReview.svelte';
  import PageInfo from './PageInfo.svelte';

  const onToday = $derived(S.page === 'today'); // Today already shows all of this in its own body
  let d = $state(null);
  let reviewId = $state(0);
  async function load() { const r = await call('today.get', {}, { quiet: true }); if (r) d = r; }
  $effect(() => {
    if (onToday) return;
    load();
    const off = [listen('task.update', load), listen('briefing.new', load)];
    const i = setInterval(load, 30000);
    return () => { off.forEach((f) => f()); clearInterval(i); };
  });

  function open(it) { openRef(it.ref || 'today'); }
  const attn = $derived((d?.needs_attention || []).slice(0, 6));
  const soon = $derived((d?.commitments || []).slice(0, 4));
</script>

{#if !onToday}
  <Panel title="Needs you{attn.length ? ` (${d.needs_attention.length})` : ''}">
    {#if !attn.length}
      <Empty>all clear</Empty>
    {/if}
    {#each attn as it}
      <div class="it" role="button" tabindex="0" onclick={() => open(it)} onkeydown={(e) => e.key === 'Enter' && open(it)}>
        <span class="ic"><Icon name={kindIcon[it.kind] || 'warn'} size={12} /></span>
        <div class="tx"><span class="hi ellipsis">{it.title}</span>{#if it.sub}<span class="sub ellipsis">{it.sub}</span>{/if}</div>
        {#if it.kind === 'partial' || it.kind === 'failed'}<Button size="sm" variant="accent" onclick={(e) => { e.stopPropagation(); reviewId = Number(it.ref.slice(5)); }}>Review</Button>{:else}<span class="sm mute nowrap">{ago(it.at)}</span>{/if}
      </div>
    {/each}
  </Panel>
  {#if soon.length}
    <Panel title="Coming up">
      {#each soon as c}
        <div class="it plain"><span class="ic"><Icon name={c.kind === 'cron' ? 'compact' : 'auto'} size={12} /></span><div class="tx"><span class="hi ellipsis">{c.title}</span></div><span class="sm mute nowrap">{until(c.due)}</span></div>
      {/each}
    </Panel>
  {/if}
{/if}

<PageInfo widget />

<TaskReview taskId={reviewId} onclose={() => (reviewId = 0)} ondone={load} />

<style>
  .it { display: flex; align-items: center; gap: 6px; padding: 4px 2px; border-bottom: 1px dotted var(--line); cursor: pointer; } .it.plain { cursor: default; } .it:not(.plain):hover { background: var(--bg-2); }
  .ic { flex: none; color: var(--attn-hi); display: flex; }
  .tx { flex: 1; min-width: 0; display: flex; flex-direction: column; }
  .sub { font-size: 10.5px; color: var(--fg-mute); }
</style>
