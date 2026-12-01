<script>
  import { untrack } from 'svelte';
  import { call, stamp } from '../store.svelte.js';
  import Button from '../ui/Button.svelte';
  import Badge from '../ui/Badge.svelte';
  import Input from '../ui/Input.svelte';
  import NumberInput from '../ui/NumberInput.svelte';
  import Segmented from '../ui/Segmented.svelte';
  import Modal from '../ui/Modal.svelte';
  import { labelOf } from './labels.js';

  let { open = $bindable(false), banks, bank, onopenfact, onopenid } = $props();
  // ── time view: what memory believed at a date, and what changed day by day ──
  let tv = $state({ mode: 'asof', at: new Date().toISOString().slice(0, 10), q: '', days: 30 });
  let tvFacts = $state([]);
  let tvDays = $state([]);
  let tvBusy = $state(false);
  async function loadTime() {
    tvBusy = true;
    if (tv.mode === 'asof') {
      const end = new Date(tv.at + 'T23:59:59');
      tvFacts = (await call('memory.at', { at: end.toISOString(), bank_id: bank, q: tv.q, limit: 300 }, { quiet: true })) || [];
    } else {
      tvDays = (await call('memory.timeline', { days: Number(tv.days) || 30, bank_id: bank }, { quiet: true })) || [];
    }
    tvBusy = false;
  }
  $effect(() => { if (open) { tv.mode; tv.at; tv.days; bank; untrack(loadTime); } });
</script>

<Modal bind:open={open} title="Memory over time{bank ? ' · ' + labelOf(banks, bank) : ''}" width={900}>
  <div class="row"><Segmented size="sm" bind:value={tv.mode} options={[{ value: 'asof', label: 'as of a date' }, { value: 'timeline', label: 'what changed' }]} />
    {#if tv.mode === 'asof'}<input type="date" class="ans" style="width:auto" bind:value={tv.at} max={new Date().toISOString().slice(0, 10)} /><Input size="sm" bind:value={tv.q} placeholder="filter…" onenter={loadTime} />
    {:else}<span class="sm mute">last</span><NumberInput bind:value={tv.days} min={1} max={730} step={7} unit="days" />{/if}
    {#if tvBusy}<span class="sm mute">loading…</span>{/if}</div>
  {#if tv.mode === 'asof'}
    <div class="sm mute">What memory held on {tv.at}: {tvFacts.length} fact{tvFacts.length === 1 ? '' : 's'}{tvFacts.length >= 300 ? ' (first 300)' : ''}. Facts marked “since retired” were dropped or replaced later.</div>
    <table class="t"><thead><tr><th>Fact</th><th>Bank</th><th>Since</th><th>Later</th></tr></thead><tbody>
      {#each tvFacts as f (f.id)}
        <tr class="click" onclick={() => { open = false; onopenfact(f); }}><td class="pre">{f.text}{#if f.kind === 'conclusion'} <Badge tone="accent">conclusion</Badge>{/if}</td><td class="sm">{f.bank}</td><td class="sm" data-sort={f.valid_from}>{stamp(f.valid_from)}</td>
          <td class="sm">{#if f.valid_to}<Badge tone="mute" title={stamp(f.valid_to)}>since retired</Badge>{:else}<span class="mute">still true</span>{/if}</td></tr>
      {:else}<tr><td colspan="4" class="mute">memory held nothing on that date</td></tr>{/each}
    </tbody></table>
  {:else}
    {#each tvDays as d (d.day)}
      <div class="rvrow">
        <div class="row"><b>{d.day}</b>{#if d.added}<Badge tone="ok">+{d.added} learned</Badge>{/if}{#if d.corrected}<Badge tone="accent">{d.corrected} corrected</Badge>{/if}{#if d.retired}<Badge tone="mute">{d.retired} retired</Badge>{/if}</div>
        {#each d.samples as it (it.kind + it.id)}
          <button type="button" class="rowlink ltx" onclick={() => { open = false; onopenid(it.id); }}><span class="mute sm">{it.kind === 'added' ? '+' : it.kind === 'corrected' ? '~' : '−'}</span> {it.text} <span class="mute sm">{it.bank}</span></button>
        {/each}
        {#if d.added + d.corrected + d.retired > d.samples.length}<div class="sm mute">…and {d.added + d.corrected + d.retired - d.samples.length} more</div>{/if}
      </div>
    {:else}<div class="sm mute">nothing changed in that period</div>{/each}
  {/if}
  {#snippet footer()}<Button variant="ghost" onclick={() => (open = false)}>Close</Button>{/snippet}
</Modal>

<style>
  .ans { width: 100%; margin: 4px 0; padding: 4px 6px; border: 1px solid var(--line); border-radius: 4px; background: var(--bg2); color: var(--fg); font: inherit; }
  .rvrow { display: flex; flex-direction: column; gap: 2px; padding: 6px 0; border-top: 1px solid var(--line-2); }
  .ltx { flex: 1; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
</style>
