<script>
  import { call, toast, go } from '../store.svelte.js';
  import Button from '../ui/Button.svelte';
  import Field from '../ui/Field.svelte';
  import Input from '../ui/Input.svelte';
  import Modal from '../ui/Modal.svelte';
  import Textarea from '../ui/Textarea.svelte';

  let rsOpen = $state(false);
  let rs = $state({ label: '', fact_id: 0, entity_id: 0, bank_id: 0, topic: '', note: '', agent: 'Atlas' }); // agent is hard-wired to Atlas: the single agent
  let rsBusy = $state(false);
  export function open(t = {}) { rs = { label: t.label || '', fact_id: t.fact_id || 0, entity_id: t.entity_id || 0, bank_id: t.bank_id || 0, topic: '', note: '', agent: 'Atlas' }; rsOpen = true; }
  async function startResearch() {
    rsBusy = true;
    const { label, ...req } = rs;
    const t = await call('memory.enrich', req);
    rsBusy = false;
    if (t) { rsOpen = false; toast(`${rs.agent} is on it — task #${t.id}`); go?.('tasks'); }
  }
</script>

<Modal bind:open={rsOpen} title="Research" width={600}>
  <div class="sm mute">An agent looks into it: reads what memory already holds, searches the web, and stores each new verified detail as a fact with its source (a second independent site raises a fact's trust). You follow it in Tasks and get a short report.</div>
  {#if rs.label}<div class="pre">{rs.label}</div>
  {:else}<Field label="What should it look into?"><Textarea bind:value={rs.topic} rows={2} mono={false} placeholder="e.g. current state of the AMD AI 395 release and its price" /></Field>{/if}
  <Field label="Anything to focus on? (optional)"><Input bind:value={rs.note} placeholder="prices in euro, official sources only…" /></Field>
  <!-- single agent: research always runs as Atlas (rs.agent stays 'Atlas'); no picker -->
  {#snippet footer()}<Button variant="ghost" onclick={() => (rsOpen = false)}>Cancel</Button><Button variant="accent" loading={rsBusy} disabled={!rs.label && !rs.topic.trim()} onclick={startResearch}>Start research</Button>{/snippet}
</Modal>
