<script>
  import { call, listen, confirmBox, ago } from '../store.svelte.js';
  import Button from '../ui/Button.svelte';
  import Badge from '../ui/Badge.svelte';
  import Field from '../ui/Field.svelte';
  import Input from '../ui/Input.svelte';
  import Select from '../ui/Select.svelte';
  import Textarea from '../ui/Textarea.svelte';
  import Modal from '../ui/Modal.svelte';
  import { labelOf } from './labels.js';

  let { banks } = $props();
  let modelsOpen = $state(false);
  let models = $state([]);
  let nm = $state({ name: '', query: '', bank_id: 0 });
  let modelBusy = $state(0);
  async function loadModels() { models = (await call('memory.models', {}, { quiet: true })) || []; }
  export function open() { modelsOpen = true; loadModels(); }
  $effect(() => listen('memory.update', () => { if (modelsOpen) loadModels(); }));
  async function addModel() {
    modelBusy = -1;
    const id = await call('memory.model_save', { id: 0, name: nm.name, query: nm.query, bank_id: nm.bank_id || null });
    modelBusy = 0;
    if (id) { nm = { name: '', query: '', bank_id: 0 }; loadModels(); }
  }
  async function refreshModel(m) { modelBusy = m.id; await call('memory.model_refresh', { id: m.id }); modelBusy = 0; loadModels(); }
  async function deleteModel(m) { if (await confirmBox({ title: 'Delete model', text: `Delete the model “${m.name}”?`, ok: 'Delete', danger: true })) { await call('memory.model_delete', { id: m.id }); loadModels(); } }
</script>

<Modal bind:open={modelsOpen} title="Mental models" width={680}>
  <div class="sm mute">A model is a standing question about your world. Memory answers it from the facts, conclusions and insights it holds and rewrites the answer as new facts arrive. Agents read models before searching raw facts.</div>
  {#each models as m (m.id)}
    <div class="rvrow">
      <div class="row"><b>{m.name}</b><span class="mute sm grow">{m.query}</span>{#if m.fresh}<Badge tone="attn" title="trusted facts added since the last refresh">{m.fresh} new</Badge>{/if}</div>
      <div class="pre">{m.body || 'not written yet — refresh once memory holds something about it'}</div>
      <div class="row end"><span class="sm mute grow">{m.refreshed_at ? 'refreshed ' + ago(m.refreshed_at) + ' · from ' + m.sources.length + ' facts' : ''}</span>
        <Button size="sm" variant="ghost" loading={modelBusy === m.id} onclick={() => refreshModel(m)}>Refresh</Button>
        <Button size="sm" variant="ghost" onclick={() => deleteModel(m)}>Delete</Button></div>
    </div>
  {:else}<div class="sm mute">no models yet</div>{/each}
  <h4>New model</h4>
  <Field label="Name"><Input bind:value={nm.name} placeholder="Media setup" /></Field>
  <Field label="Question"><Textarea bind:value={nm.query} rows={2} mono={false} placeholder="What does the user want from their media setup and what is in the way?" /></Field>
  <Field label="Scope"><Select bind:value={nm.bank_id} options={[{ value: 0, label: 'every bank' }, ...banks.map((b) => ({ value: b.id, label: labelOf(banks, b.id) }))]} /></Field>
  {#snippet footer()}<Button variant="ghost" onclick={() => (modelsOpen = false)}>Close</Button><Button loading={modelBusy === -1} disabled={!nm.name.trim() || !nm.query.trim()} onclick={addModel}>Add model</Button>{/snippet}
</Modal>

<style>
  .rvrow { display: flex; flex-direction: column; gap: 2px; padding: 6px 0; border-top: 1px solid var(--line-2); }
</style>
