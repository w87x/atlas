<script>
  import { ago } from '../store.svelte.js';
  import Button from '../ui/Button.svelte';
  import Badge from '../ui/Badge.svelte';
  import Modal from '../ui/Modal.svelte';

  let { open = $bindable(false), health, act } = $props();
</script>

<Modal bind:open={open} title="Memory health" width={900}>
  <h4>Jobs</h4>
  <div class="sm mute">Every memory job's last run. A job that runs but never changes anything may just have nothing to do — or a threshold too high (see the counters below and Settings → Memory).</div>
  <table class="t">
    <thead><tr><th>Job</th><th>Last run</th><th>Result</th><th>Last acted</th><th>Runs</th></tr></thead>
    <tbody>
      {#each act.status.jobs || [] as j (j.name)}
        <tr><td>{j.name}</td><td data-sort={j.last_at}>{j.last_at ? ago(new Date(j.last_at * 1000).toISOString()) : '—'}</td>
          <td>{#if j.error}<Badge tone="err" title={j.error}>error</Badge> <span class="sm">{j.error.slice(0, 80)}</span>{:else}{j.result}{/if}</td>
          <td data-sort={j.acted_at}>{j.acted_at ? ago(new Date(j.acted_at * 1000).toISOString()) : 'never'}</td><td>{j.runs}</td></tr>
      {:else}<tr><td colspan="5" class="mute">no pass has finished yet since Atlas started</td></tr>{/each}
    </tbody>
  </table>
  <h4>Banks</h4>
  <table class="t">
    <thead><tr><th>Bank</th><th>Facts</th><th title="facts with confidence 50%+">Trusted</th><th>Unverified</th><th>New since reflect</th><th>New since analysis</th><th>Conclusions</th><th>Insights</th><th title="conclusions whose evidence changed">Stale</th><th title="open contradicting pairs">Conflicts</th><th title="facts that at least one entity mentions">Entity coverage</th><th title="facts learned from documents">From docs</th></tr></thead>
    <tbody>
      {#each health as h (h.id)}
        <tr><td>{h.bank}</td><td>{h.facts}</td><td>{h.usable}</td><td class:warn={h.unverified > 0 && h.unverified >= h.facts / 2}>{h.unverified}</td><td>{h.fresh_reflect}</td><td>{h.fresh_analyze}</td><td>{h.conclusions}</td><td>{h.insights}</td>
          <td class:warn={h.stale > 0}>{h.stale}</td><td class:warn={h.contradictions > 0}>{h.contradictions}</td>
          <td data-sort={h.facts ? h.mentioned / h.facts : 0}>{h.facts ? Math.round((100 * h.mentioned) / h.facts) + '%' : '—'} <span class="mute sm">({h.entities} entities)</span></td><td>{h.docs}</td></tr>
      {/each}
    </tbody>
  </table>
  {#snippet footer()}<Button variant="ghost" onclick={() => (open = false)}>Close</Button>{/snippet}
</Modal>

<style>
  td.warn { color: var(--attn); font-weight: 700; }
</style>
