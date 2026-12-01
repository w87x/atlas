<script>
  import { call, toast } from '../store.svelte.js';
  import Button from '../ui/Button.svelte';
  import Checkbox from '../ui/Checkbox.svelte';
  import Badge from '../ui/Badge.svelte';
  import Field from '../ui/Field.svelte';
  import Input from '../ui/Input.svelte';
  import Select from '../ui/Select.svelte';
  import Modal from '../ui/Modal.svelte';

  let { banks, bank = $bindable(0), ondone } = $props();
  // ── merge (project and domain banks) ──
  let mergeOpen = $state(false);
  let mg = $state({ sel: {}, into: 0, name: '' });
  let merging = $state(false);
  const cur = $derived(banks.find((x) => x.id === bank));
  const mergeCands = $derived(banks.filter((b) => cur && b.kind === cur.kind));
  const mergeSources = $derived(mergeCands.filter((b) => mg.sel[b.id] && b.id !== mg.into));
  const mergeTargets = $derived([{ value: 0, label: '— a new bank —' }, ...mergeCands.map((b) => ({ value: b.id, label: `${b.name} (${b.facts})` }))]);
  const mergeMoves = $derived(mergeSources.reduce((a, b) => a + b.facts, 0));
  const mergeTarget = $derived(mergeCands.find((b) => b.id === mg.into));
  export function open() { mg = { sel: { [bank]: true }, into: 0, name: '' }; mergeOpen = true; }
  async function doMerge() {
    const names = mergeSources.map((b) => b.name).join(', ');
    merging = true;
    toast(`Merging ${mergeSources.length} bank${mergeSources.length === 1 ? '' : 's'} (${names})…`);
    const r = await call('memory.bank_merge', { sources: mergeSources.map((b) => b.id), into: mg.into || 0, name: mg.name });
    merging = false;
    if (r) { toast(`${r.moved} facts moved into ${r.bank.name}${r.dropped ? `, ${r.dropped} duplicates collapsed` : ''} — you can undo it from the bank panel (↶ Undo merge)`); mergeOpen = false; bank = r.bank.id; ondone(); }
  }
</script>

<Modal bind:open={mergeOpen} title="Merge {cur?.kind} banks" width={560}>
  <div class="sm mute">Tick every bank that is really the same topic. Their facts move into the target; identical facts collapse into one, and each fact keeps its history, links and rank. Only the emptied banks are removed.</div>
  <div class="mgl">
    {#each mergeCands as b (b.id)}
      <label class="mgrow"><Checkbox checked={!!mg.sel[b.id]} onchange={(v) => (mg.sel[b.id] = v)} /> <span class="grow">{b.name}</span><span class="sm mute">{b.facts} facts</span>{#if b.id === mg.into}<Badge tone="accent">target</Badge>{/if}</label>
    {/each}
  </div>
  <Field label="Merge into" hint="one of the banks above (its facts stay), another one, or a new bank"><Select bind:value={mg.into} options={mergeTargets} searchable /></Field>
  {#if !mg.into}<Field label="New bank name"><Input bind:value={mg.name} /></Field>{/if}
  <div class="mghint">
    {#if mergeSources.length}
      <b>{mergeMoves}</b> fact{mergeMoves === 1 ? '' : 's'} from {mergeSources.map((b) => b.name).join(', ')} will move into <b>{mergeTarget ? mergeTarget.name + ' (' + mergeTarget.facts + ' facts)' : mg.name.trim() || 'the new bank'}</b>. It runs in a moment and can be undone right after (↶ Undo merge in the bank panel).
    {:else}<span class="mute">tick at least one bank to move</span>{/if}
  </div>
  {#snippet footer()}<Button variant="ghost" onclick={() => (mergeOpen = false)}>Cancel</Button><Button variant="primary" loading={merging} disabled={!mergeSources.length || (!mg.into && !mg.name.trim())} onclick={doMerge}>Merge {mergeSources.length || ''} bank{mergeSources.length === 1 ? '' : 's'}</Button>{/snippet}
</Modal>

<style>
  .mgl { display: flex; flex-direction: column; gap: 2px; margin: 6px 0; max-height: 240px; overflow: auto; border: 1px solid var(--line); padding: 4px 6px; }
  .mgrow { display: flex; align-items: center; gap: 8px; cursor: pointer; }
  .mghint { margin-top: 8px; padding: 6px 8px; border: 1px solid var(--line); background: var(--bg-1); font-size: 12px; }
</style>
