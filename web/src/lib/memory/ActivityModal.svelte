<script>
  import { call, toast, stamp } from '../store.svelte.js';
  import Button from '../ui/Button.svelte';
  import Badge from '../ui/Badge.svelte';
  import Modal from '../ui/Modal.svelte';

  let { open = $bindable(false), act } = $props();
  const inSec = (t) => { const d = t - Math.floor(Date.now() / 1000); return d > 0 ? (d >= 60 ? Math.round(d / 60) + ' min' : d + ' s') : 'soon'; };
</script>

<Modal bind:open={open} title="Memory activity" width={680}>
  <div class="sm mute">{act.status.step ? 'Working on: ' + act.status.step : 'Idle.'}{act.status.next_at ? ' Next scheduled pass in ' + inSec(act.status.next_at) + ' (new facts or messages wake it sooner).' : ''} Digesting, reflection, analysis, entity extraction, mental models and bank merges all run in this loop; passes that find nothing to do leave no entry.</div>
  <div class="row end"><Button size="sm" variant="ghost" title="Write the digest briefing now (it appears under Autonomy → Briefings)" onclick={async () => { if (await call('memory.digest_now', {})) toast('Digest briefing written'); }}>Digest now</Button></div>
  {#each act.events as e (e.id)}
    <div class="rvrow"><div class="row"><span class="sm mute nowrap">{stamp(e.ts)}</span>{#if e.level !== 'info'}<Badge tone={e.level === 'error' ? 'err' : 'warn'}>{e.level}</Badge>{/if}</div><div class="pre">{e.message}</div></div>
  {:else}<div class="sm mute">nothing yet</div>{/each}
  {#snippet footer()}<Button variant="ghost" onclick={() => (open = false)}>Close</Button>{/snippet}
</Modal>

<style>
  .rvrow { display: flex; flex-direction: column; gap: 2px; padding: 6px 0; border-top: 1px solid var(--line-2); }
</style>
