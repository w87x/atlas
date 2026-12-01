<script>
  import { labelOf } from './labels.js';
  import Button from '../ui/Button.svelte';
  import Icon from '../ui/Icon.svelte';

  let { banks, bank = $bindable(0), ops, health, onnewbank, onundo, onresearch, onmerge, onsplit, ondelete } = $props();
  const kinds = ['user', 'profile', 'project', 'domain'];
  const grouped = $derived(kinds.map((k) => ({ kind: k, items: banks.filter((b) => b.kind === k) })).filter((g) => g.items.length));
  const cur = $derived(banks.find((x) => x.id === bank));
  const movable = $derived(cur && (cur.kind === 'project' || cur.kind === 'domain'));
  const curHealth = $derived(health.find((h) => h.id === bank));
</script>

<div class="banks scroll">
  <button class="bk" class:on={bank === 0} onclick={() => (bank = 0)}><span>all banks</span><span class="n">{banks.reduce((a, b) => a + b.facts, 0)}</span></button>
  {#each grouped as g}
    <div class="gk">{g.kind}</div>
    {#each g.items as b (b.id)}
      <button class="bk" class:on={bank === b.id} onclick={() => (bank = b.id)} title={b.description}>
        <span class="ellipsis">{b.kind === 'user' ? 'user' : b.name}</span><span class="n">{b.facts}</span>
      </button>
    {/each}
  {/each}
</div>
<div class="bfoot">
  <Button size="sm" block onclick={onnewbank}><Icon name="plus" size={11} /> Bank</Button>
  {#if ops.length}<Button size="sm" variant="ghost" block title="{ops[0].summary}" onclick={onundo}>↶ Undo {ops[0].kind}</Button>{/if}
  {#if curHealth}<div class="sm mute" title="Reflection and analysis only use trusted facts (confidence 50%+). Facts learned from the web stay unverified until a second site confirms them.">{curHealth.usable} trusted{curHealth.unverified ? ` · ${curHealth.unverified} unverified` : ''} · {curHealth.conclusions} conclusions · {curHealth.insights} insights · {curHealth.fresh_reflect} new since reflect · {curHealth.fresh_analyze} since analysis</div>{#if curHealth.card}<div class="sm pre" title="profile card kept by deep analysis">{curHealth.card}</div>{/if}{/if}
  {#if cur}<Button size="sm" block title="Have an agent check what this bank holds on the web and add what it finds" onclick={() => onresearch({ bank_id: cur.id, label: labelOf(banks, cur.id) })}>Research this bank</Button>{/if}
  {#if movable}<div class="two"><Button size="sm" block title="Move every fact of this bank into another one" onclick={onmerge}><Icon name="merge" size={11} /> Merge…</Button><Button size="sm" block title="Move some facts into a new bank" onclick={onsplit}><Icon name="split" size={11} /> Split</Button></div>{/if}
  {#if cur && cur.kind !== 'user'}<Button size="sm" variant="danger" block onclick={() => ondelete(cur)}>Delete bank</Button>{/if}
</div>

<style>
  .banks { flex: 1; padding: 4px 0; }
  @media (max-width: 820px) { .banks { max-height: 120px; } }
  .gk { padding: 6px 8px 2px; font-size: 10px; text-transform: uppercase; letter-spacing: 0.12em; color: var(--fg-mute); }
  .bk { display: flex; justify-content: space-between; gap: 6px; width: 100%; padding: 2px 8px 2px 14px; background: none; border: 0; border-left: 2px solid transparent; color: var(--fg-dim); text-align: left; }
  .bk:hover { background: var(--bg-2); color: var(--fg); }
  .bk.on { border-left-color: var(--fg); background: var(--bg-3); color: var(--fg-hi); }
  .n { color: var(--fg-mute); font-size: var(--fs-sm); }
  .bfoot { padding: 6px; border-top: 1px solid var(--line); display: flex; flex-direction: column; gap: 4px; }
  .two { display: grid; grid-template-columns: 1fr 1fr; gap: 4px; }
</style>
