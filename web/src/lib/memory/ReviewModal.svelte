<script>
  import { call, toast } from '../store.svelte.js';
  import Button from '../ui/Button.svelte';
  import Checkbox from '../ui/Checkbox.svelte';
  import Badge from '../ui/Badge.svelte';
  import Modal from '../ui/Modal.svelte';
  import OpenInsight from '../OpenInsight.svelte';

  let { review, open = $bindable(false), onreview, onfacts, onopen } = $props();
  // contradictions: keep one (it is confirmed, the other retired), retire both, or "not a contradiction"; rejectLoser marks the
  // retired one(s) as false (not learned again) instead of merely outdated
  let rejectLoser = $state(false);
  let answers = $state({});
  async function resolveContradiction(c, keep) {
    if (await call('memory.resolve_contradiction', { a: c.a.id, b: c.b.id, keep, reject: rejectLoser })) { onreview(); onfacts(); }
  }
  async function rejectFact(f, e) {
    e?.stopPropagation();
    if (await call('memory.fact_reject', { id: f.id })) { toast('Marked as not true — it will not be learned again unless a month passes without it coming up'); onreview(); onfacts(); }
  }
  async function pinFromReview(f) { if (await call('memory.fact_pin', { id: f.id, pinned: true })) onreview(); }
  async function confirmFromReview(f) { if (await call('memory.confirm', { id: f.id })) onreview(); }
  async function resolveOpen(f, verdict) {
    if (await call('memory.resolve_insight', { id: f.id, verdict, answer: answers[f.id] || '' })) { delete answers[f.id]; onreview(); onfacts(); }
  }
  async function outdateFromReview(f) { await call('memory.fact_outdate', { id: f.id }); onreview(); }
  async function fadeFromReview(f) { if (await call('memory.fact_fade', { id: f.id })) { toast('It will fade out within a week'); onreview(); onfacts(); } }
  async function rejectFromReview(f) { await rejectFact(f); }
</script>

<Modal bind:open={open} title="Review" width={640}>
  <div class="sm mute">Things memory can't resolve on its own — a human call, not a maintenance job.</div>
  {#if review}
    <h4>Contradictions <span class="mute sm">{review.contradictions.length}</span></h4>
    {#if review.contradictions.length}<div class="row"><Checkbox bind:checked={rejectLoser} label="mark the fact(s) I drop as false — not learned again (otherwise just retired: forgotten after ~6 months, could be learned anew)" /></div>{/if}
    {#each review.contradictions as c (c.a.id + '-' + c.b.id)}
      <div class="rvrow">
        <div class="rvpair2">
          {#each [[c.a, 'a'], [c.b, 'b']] as [x, k] (k)}
            <div class="rvside">
              <button type="button" class="rowlink ltx" onclick={() => onopen(x)} title="open this fact">{x.text}</button>
              <div class="sm mute">{x.bank}</div>
              <Button size="sm" variant="primary" title="This one is right: confirm it and retire the other" onclick={() => resolveContradiction(c, k)}>This is true</Button>
            </div>
          {/each}
        </div>
        {#if c.note}<div class="sm mute">{c.note}</div>{/if}
        <div class="row end">
          <Button size="sm" variant="ghost" title="Neither is true: retire both" onclick={() => resolveContradiction(c, 'both')}>Both wrong</Button>
          <Button size="sm" variant="ghost" title="They can both be true: drop the warning, keep both" onclick={() => resolveContradiction(c, 'none')}>Not actually a contradiction</Button>
        </div>
      </div>
    {:else}<div class="sm mute">none</div>{/each}
    <h4>Open questions and hypotheses <span class="mute sm">{review.open.length}</span></h4>
    {#each review.open as f (f.id)}
      {@const q = f.tags?.includes('question')}
      <div class="rvrow">
        <button type="button" class="rowlink ltx" onclick={() => onopen(f)}><Badge tone={q ? 'accent' : 'attn'}>{q ? 'question' : 'hypothesis'}</Badge> {f.text}</button>
        <OpenInsight {f} ondone={() => { onreview(); onfacts(); }} />
      </div>
    {:else}<div class="sm mute">none</div>{/each}
    <h4>Proposed by agents <span class="mute sm">{review.proposed?.length || 0}</span></h4>
    {#each review.proposed || [] as f (f.id)}
      <div class="rvrow">
        <button type="button" class="rowlink ltx" onclick={() => onopen(f)}>{f.text}</button>
        <div class="sm mute">for {f.bank}; an agent on probation wants this remembered — it is not used until you accept it</div>
        <div class="row end">
          <Button size="sm" variant="primary" onclick={async () => { if (await call('memory.proposal_resolve', { id: f.id, accept: true })) { onreview(); onfacts(); } }}>Accept</Button>
          <Button size="sm" variant="ghost" onclick={async () => { if (await call('memory.proposal_resolve', { id: f.id, accept: false })) { onreview(); onfacts(); } }}>Reject</Button>
        </div>
      </div>
    {:else}<div class="sm mute">none</div>{/each}
    <h4>Unverified facts <span class="mute sm">{review.unverified.length}</span></h4>
    {#if review.unverified.length + review.open.length}<div class="row end"><Button size="sm" variant="accent" title="An agent checks up to 6 of these against the web and confirms, retires or leaves them" onclick={async () => { const n = await call('memory.verify_now', { ids: [] }); if (n !== undefined && n !== null) toast(n ? `${n} claims sent to an agent to verify` : 'Nothing to verify right now'); }}>Verify with an agent</Button></div>{/if}
    {#each review.unverified as f (f.id)}
      <div class="rvrow">
        <button type="button" class="rowlink ltx" onclick={() => onopen(f)}>{f.text}</button>
        <div class="sm mute">learned from {f.origins?.length ? f.origins.join(', ') : 'untrusted content'}; not used for conclusions until confirmed. Retire keeps it in history (it could return); Not true keeps it as rejected: it is not learned again, and fades once nobody has brought it up for a month.</div>
        <div class="row end">
          <Button size="sm" variant="ghost" title="Send an agent to check this one" onclick={async () => { if (await call('memory.verify_now', { ids: [f.id] })) toast('Sent to an agent'); }}>Verify</Button>
          <Button size="sm" variant="ghost" title="It is true: trusted from now on" onclick={() => confirmFromReview(f)}>Confirm</Button>
          <Button size="sm" variant="ghost" title="It is false: retired and marked rejected: it is not learned again, and is forgotten once nobody has brought it up for a month" onclick={() => rejectFromReview(f)}>Not true</Button>
          <Button size="sm" variant="ghost" title="Not wrong, just not worth keeping: ranked to the bottom now and expires by itself within a week" onclick={() => fadeFromReview(f)}>Not interesting</Button>
          <Button size="sm" variant="ghost" title="No longer relevant: retired (kept in history with 'history' on), but it could be learned again" onclick={() => outdateFromReview(f)}>Retire</Button>
        </div>
      </div>
    {:else}<div class="sm mute">none</div>{/each}
    <h4>Stale conclusions <span class="mute sm">{review.stale_conclusions.length}</span></h4>
    {#each review.stale_conclusions as f (f.id)}
      <div class="rvrow">
        <button type="button" class="rowlink ltx" onclick={() => onopen(f)}>{f.text}</button>
        <div class="sm mute">some of what it rests on was retired — it is repaired or retired automatically in the next maintenance pass</div>
        <div class="row end"><Button size="sm" variant="ghost" onclick={() => outdateFromReview(f)}>Retire now</Button></div>
      </div>
    {:else}<div class="sm mute">none</div>{/each}
    <h4>About to be auto-archived <span class="mute sm">{review.prune_candidates.length}</span></h4>
    {#each review.prune_candidates as f (f.id)}
      <div class="rvrow">
        <button type="button" class="rowlink ltx" onclick={() => onopen(f)}>{f.text}</button>
        <div class="row end">
          <Button size="sm" variant="ghost" onclick={() => pinFromReview(f)}>Pin</Button>
          <Button size="sm" variant="ghost" title="Not wrong, just not worth keeping: ranked to the bottom now and expires by itself within a week" onclick={() => fadeFromReview(f)}>Not interesting</Button>
          <Button size="sm" variant="ghost" onclick={() => outdateFromReview(f)}>Retire now</Button>
        </div>
      </div>
    {:else}<div class="sm mute">none</div>{/each}
  {/if}
  {#snippet footer()}<Button variant="ghost" onclick={() => (open = false)}>Close</Button>{/snippet}
</Modal>

<style>
  .rvpair2 { display: grid; grid-template-columns: 1fr 1fr; gap: 8px; }
  .rvside { display: flex; flex-direction: column; gap: 4px; align-items: flex-start; padding: 6px 8px; border: 1px solid var(--line-2); }
  @media (max-width: 560px) { .rvpair2 { grid-template-columns: 1fr; } }
  .rvrow { display: flex; flex-direction: column; gap: 2px; padding: 6px 0; border-top: 1px solid var(--line-2); }
  .ltx { flex: 1; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
</style>
