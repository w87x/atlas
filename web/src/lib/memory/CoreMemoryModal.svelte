<script>
  import { call, toast, confirmBox, stamp } from '../store.svelte.js';
  import Button from '../ui/Button.svelte';
  import Input from '../ui/Input.svelte';
  import Textarea from '../ui/Textarea.svelte';
  import Modal from '../ui/Modal.svelte';

  let coreOpen = $state(false);
  // ── core memory: short labelled blocks that are always in every agent's prompt ──
  let core = $state([]);
  let coreNew = $state({ label: '', text: '' });
  let coreHist = $state(null); // {label, items}
  async function loadCore() { core = (await call('core.list', {}, { quiet: true })) || []; }
  export function open() { coreOpen = true; coreHist = null; loadCore(); }
  async function saveCore(b) { if (await call('core.save', { label: b.label, text: b.text })) { toast(`“${b.label.replace(/_/g, ' ')}” saved`); loadCore(); } }
  async function addCore() {
    const label = coreNew.label.trim().toLowerCase().replace(/\s+/g, '_');
    if (label && (await call('core.save', { label, text: coreNew.text }))) { coreNew = { label: '', text: '' }; loadCore(); }
  }
  async function delCore(b) { if (await confirmBox({ title: 'Delete block', text: `Delete the “${b.label}” block? Its history stays.`, ok: 'Delete', danger: true })) { await call('core.delete', { label: b.label }); loadCore(); } }
  async function showCoreHist(b) { coreHist = { label: b.label, items: (await call('core.history', { label: b.label }, { quiet: true })) || [] }; }
</script>

<Modal bind:open={coreOpen} title="Core memory" width={720}>
  <div class="sm mute">Short blocks that are always in every agent's prompt — keep them tight (800 characters each). Everything else lives in ordinary memory and is searched for. Atlas and Mnemosyne may keep these current; every change is kept in the history.</div>
  {#each core as b (b.label)}
    <div class="rvrow">
      <div class="row wrap gap-8"><b class="hi">{b.label.replace(/_/g, ' ')}</b><span class="mute sm grow">{b.description}</span><span class="mute sm">{(b.text || '').length}/800{b.updated_by ? ' · by ' + b.updated_by : ''}</span></div>
      <Textarea bind:value={b.text} rows={3} mono={false} />
      <div class="row end"><Button size="sm" variant="ghost" onclick={() => showCoreHist(b)}>History</Button><Button size="sm" variant="ghost" onclick={() => delCore(b)}>Delete</Button><Button size="sm" variant="primary" onclick={() => saveCore(b)}>Save</Button></div>
      {#if coreHist && coreHist.label === b.label}
        {#each coreHist.items as h (h.at)}
          <div class="lrow"><span class="ltx pre">{h.text}</span><span class="sm mute nowrap">{h.updated_by} · {stamp(h.at)}</span><Button size="sm" onclick={() => { b.text = h.text; }}>use</Button></div>
        {:else}<div class="sm mute">no earlier versions</div>{/each}
      {/if}
    </div>
  {/each}
  <h4>New block</h4>
  <div class="row wrap gap-8"><div style="width:180px"><Input bind:value={coreNew.label} placeholder="label, e.g. family" /></div><div class="grow"><Input bind:value={coreNew.text} placeholder="text" /></div><Button size="sm" disabled={!coreNew.label.trim()} onclick={addCore}>Add</Button></div>
  {#snippet footer()}<Button variant="primary" onclick={() => (coreOpen = false)}>Close</Button>{/snippet}
</Modal>

<style>
  .rvrow { display: flex; flex-direction: column; gap: 2px; padding: 6px 0; border-top: 1px solid var(--line-2); }
  .lrow { display: flex; align-items: center; gap: 6px; }
  .ltx { flex: 1; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
</style>
