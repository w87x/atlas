<script>
  import { call, toast } from '../store.svelte.js';
  import Button from '../ui/Button.svelte';
  import Checkbox from '../ui/Checkbox.svelte';
  import Field from '../ui/Field.svelte';
  import Input from '../ui/Input.svelte';
  import Modal from '../ui/Modal.svelte';

  let { banks, bank, ondone } = $props();
  const cur = $derived(banks.find((x) => x.id === bank));
  // ── split (project and domain banks) ──
  let splitOpen = $state(false);
  let sp = $state({ name: '', description: '', ids: [], groups: [], facts: [], busy: false });
  export async function open() {
    const fs = (await call('memory.facts', { bank_id: bank, kind: 'fact', limit: 500 })) || [];
    sp = { name: '', description: '', ids: [], groups: [], facts: fs, busy: false };
    splitOpen = true;
  }
  async function suggestSplit() {
    sp.busy = true;
    const gs = await call('memory.bank_suggest_split', { id: bank });
    sp.busy = false;
    sp.groups = gs || [];
    if (gs && !gs.length) toast('Looks like one topic — nothing to split off', 'info');
  }
  function pickGroup(g) { sp.name = g.name; sp.description = g.description; sp.ids = [...g.fact_ids]; }
  function toggleFact(id, on) { sp.ids = on ? [...sp.ids, id] : sp.ids.filter((x) => x !== id); }
  async function doSplit() {
    const r = await call('memory.bank_split', { id: bank, name: sp.name, description: sp.description, fact_ids: sp.ids });
    if (r) { toast(`${r.moved} facts moved into ${r.bank.name}`); splitOpen = false; ondone(); }
  }
</script>

<Modal bind:open={splitOpen} title="Split {cur?.name}" width={680}>
  <div class="sm mute">Tick the facts that belong in a new {cur?.kind} bank. They keep their history and links. Or let the model propose sub-topics.</div>
  <div class="row"><Button size="sm" loading={sp.busy} onclick={suggestSplit}>Suggest sub-topics</Button>
    {#each sp.groups as g}<Button size="sm" variant="accent" title={g.description} onclick={() => pickGroup(g)}>{g.name} · {g.fact_ids.length}</Button>{/each}</div>
  <div class="two"><Field label="New bank name"><Input bind:value={sp.name} /></Field><Field label="Description"><Input bind:value={sp.description} /></Field></div>
  <div class="splist scroll">
    {#each sp.facts as f (f.id)}<div class="sprow"><Checkbox checked={sp.ids.includes(f.id)} onchange={(v) => toggleFact(f.id, v)} label={f.text} /></div>{/each}
  </div>
  {#snippet footer()}<span class="sm mute grow">{sp.ids.length} selected</span><Button variant="ghost" onclick={() => (splitOpen = false)}>Cancel</Button><Button variant="primary" disabled={!sp.name.trim() || !sp.ids.length} onclick={doSplit}>Move to new bank</Button>{/snippet}
</Modal>

<style>
  .two { display: grid; grid-template-columns: 1fr 1fr; gap: 4px; }
  .splist { max-height: 300px; border: 1px solid var(--line); padding: 4px 6px; display: flex; flex-direction: column; gap: 2px; }
</style>
