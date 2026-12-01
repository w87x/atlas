<script>
  import { untrack } from 'svelte';
  import { S, call, toast, confirmBox, stamp, go } from '../store.svelte.js';
  import Button from '../ui/Button.svelte';
  import Input from '../ui/Input.svelte';
  import Select from '../ui/Select.svelte';
  import Checkbox from '../ui/Checkbox.svelte';
  import Bar from '../ui/Bar.svelte';
  import Badge from '../ui/Badge.svelte';
  import Modal from '../ui/Modal.svelte';
  import Field from '../ui/Field.svelte';
  import Textarea from '../ui/Textarea.svelte';
  import Tags from '../ui/Tags.svelte';
  import NumberInput from '../ui/NumberInput.svelte';
  import Icon from '../ui/Icon.svelte';
  import OpenInsight from '../OpenInsight.svelte';
  import Provenance from '../Provenance.svelte';
  import { labelOf } from './labels.js';

  let { banks, onfacts, onbanks, onreview, onresearch, onback, onopenid } = $props();

  let edit = $state(null);
  let editOpen = $state(false);
  // opening a fact from the review list: the review comes back when the editor closes
  let editBack = false;
  function editClosed() { if (editBack) { editBack = false; onback?.(); } }
  $effect(() => { if (!editOpen) untrack(editClosed); }); // however the editor closed (saved, resolved, cancelled), the review comes back

  export function open(f, fromReview = false) { edit = structuredClone($state.snapshot(f)); editOpen = true; editBack = fromReview; linkQ = ''; linkHits = []; loadLinks(f.id); }
  export function close() { editOpen = false; }

  const moveBankOpts = $derived(banks.map((b) => ({ value: b.id, label: b.kind === 'user' ? 'user' : `${b.kind}:${b.name}` })));
  async function saveFact() {
    const r = await call('memory.fact_update', { id: edit.id, text: edit.text, tags: edit.tags, rank: edit.rank, value_ratio: edit.value_ratio });
    if (r) {
      editOpen = false;
      if (r.id !== edit.id) toast(`Corrected — the old wording is kept in history as #${edit.id}`);
      onfacts();
    }
  }
  async function moveFact(bankId) {
    if (!bankId || bankId === edit.bank_id) return;
    if (await call('memory.fact_move', { id: edit.id, bank_id: bankId })) {
      toast(`Moved to ${labelOf(banks, bankId)}`);
      editOpen = false;
      onfacts(); onbanks();
    }
  }
  // one fact on several shelves: show it in another bank too (no copy), or take it out of one
  const specOf = (b) => (b.kind === 'user' ? 'user' : `${b.kind}:${b.name}`);
  const shareOpts = $derived(banks.filter((b) => b.id !== edit?.bank_id && !(edit?.also_in || []).includes(specOf(b))).map((b) => ({ value: specOf(b), label: specOf(b) })));
  async function shareFact(spec) {
    if (!spec) return;
    if (await call('memory.fact_share', { id: edit.id, bank: spec, share: true })) { edit.also_in = [...(edit.also_in || []), spec]; toast(`Also shown in ${spec}`); onfacts(); onbanks(); }
  }
  async function unshareFact(spec) {
    if (await call('memory.fact_share', { id: edit.id, bank: spec, share: false })) { edit.also_in = (edit.also_in || []).filter((x) => x !== spec); onfacts(); onbanks(); }
  }
  async function markOutdated() {
    if (!edit || !(await confirmBox({ title: 'Mark outdated', text: 'Retire this fact with no replacement? It stays visible with "history" on, just excluded from normal recall.', ok: 'Mark outdated' }))) return;
    if (await call('memory.fact_outdate', { id: edit.id })) { editOpen = false; onfacts(); }
  }
  function openFromTask(id, e) {
    e?.stopPropagation();
    S.selectedTask = id;
    go('tasks');
  }

  // ── links: the facts a fact is tied to; click one to walk to it ──
  let links = $state([]);
  let linkQ = $state('');
  let linkHits = $state([]);
  let linkKind = $state('related');
  async function loadLinks(id) { links = (await call('memory.links', { id }, { quiet: true })) || []; }
  async function findLink() {
    if (!linkQ.trim()) { linkHits = []; return; }
    linkHits = ((await call('memory.find', { query: linkQ.trim(), k: 8 }, { quiet: true })) || []).filter((x) => x.id !== edit.id && !links.some((l) => l.id === x.id));
    if (!linkHits.length) toast('No other matching facts', 'info');
  }
  async function addLink(o) { if (await call('memory.link', { a: edit.id, b: o.id, kind: linkKind })) { linkHits = []; linkQ = ''; loadLinks(edit.id); onfacts(); } }
  async function unlink(l) { if (await call('memory.unlink', { a: edit.id, b: l.id })) { loadLinks(edit.id); onfacts(); } }
  const linkTone = { evidence: 'accent', supports: 'ok', contradicts: 'err', related: 'mute' };
</script>

<Modal bind:open={editOpen} onclose={editClosed} title="{edit?.kind === 'conclusion' ? 'Conclusion' : 'Fact'} #{edit?.id} · {edit?.bank}" width={720}>
  {#if edit}
    {#if edit.kind === 'conclusion' && !edit.valid_to && (edit.tags?.includes('question') || edit.tags?.includes('hypothesis'))}
      <div class="rvrow"><div class="sm mute">{edit.tags.includes('question') ? 'Memory has no answer to this yet — answer it here:' : 'A guess memory made from several facts — is it true?'}</div><OpenInsight f={edit} ondone={() => { editOpen = false; onfacts(); onreview(); }} /></div>
    {/if}
    {#if edit.status === 'rejected'}<div class="sm"><Badge tone="err">rejected</Badge> you said this is false; it is kept in history and not learned again — until a month passes with nobody bringing it up</div>{/if}
    <Field label="Text" hint={edit.kind === 'conclusion' ? '' : 'changing this preserves the old wording in history and flags any conclusion built on it for review'}><Textarea bind:value={edit.text} rows={4} mono={false} /></Field>
    <Provenance id={edit.id} onopen={onopenid} />
    <div class="row wrap gap-12">
      <Field label="Tags"><Tags bind:value={edit.tags} /></Field>
      <Field label="Rank" hint="usage-weighted; decays when unused (unless pinned)"><NumberInput bind:value={edit.rank} min={0.05} max={5} step={0.25} /></Field>
      {#if edit.kind !== 'conclusion'}<Field label="Value" hint="how durable/reusable this is likely to be — a standing attribute vs. a one-off event"><NumberInput bind:value={edit.value_ratio} min={0} max={1} step={0.05} /></Field>{/if}
      {#if edit.kind !== 'conclusion' && !edit.valid_to}<div class="pinfield"><Checkbox checked={edit.confirmation === 'user_confirmed'} onchange={async (v) => { if (await call('memory.fact_confirm', { id: edit.id, confirm: v })) { edit.confirmation = v ? 'user_confirmed' : 'unconfirmed'; onfacts(); } }} label="confirmed by me — trusted, and forgotten four times slower" /></div>{/if}
      {#if edit.kind !== 'conclusion'}<div class="pinfield"><Checkbox checked={edit.pinned} onchange={async (v) => { if (await call('memory.fact_pin', { id: edit.id, pinned: v })) edit.pinned = v; }} label="pinned — never auto-archived or decayed" /></div>{/if}
      {#if edit.kind !== 'conclusion'}<Field label="Move to bank"><Select value={edit.bank_id} options={moveBankOpts} searchable onchange={moveFact} /></Field>{/if}
      {#if edit.kind !== 'conclusion' && !edit.valid_to}<Field label="Also shown in" hint="the same fact on another shelf — not a copy: one history, one set of sources">
        <div class="row wrap gap-6">{#each edit.also_in || [] as b (b)}<Badge tone="accent">{b} <button type="button" class="xbtn" title="stop showing it there" onclick={() => unshareFact(b)}>×</button></Badge>{/each}
          <Select value="" options={shareOpts} searchable placeholder="add a bank…" onchange={shareFact} /></div></Field>{/if}
    </div>
    <div class="sm mute">
      source {edit.source || '—'} · confidence {(edit.confidence * 100).toFixed(0)}% · hits {edit.hits} · created {stamp(edit.created_at)}
      {#if edit.task_id} · <button type="button" class="rowlink ltx inline" onclick={(e) => openFromTask(edit.task_id, e)}>from task #{edit.task_id}</button>{/if}
      {#if edit.supersedes} · supersedes #{edit.supersedes}{/if}
      {#if edit.origins?.length} · learned from {edit.origins.join(', ')}{/if}{#if edit.superseded_by} · superseded by #{edit.superseded_by}{/if}
      {#if !edit.embedded} · <span class="attn">not embedded</span>{/if}
    </div>
    <div class="lk">
      <h4>{edit.kind === 'conclusion' ? 'Evidence and links' : 'Linked facts'}</h4>
      {#each links as l (l.id)}
        <div class="lrow" class:old={l.valid_to}>
          <Badge tone={linkTone[l.link_kind] || 'mute'} w={11}>{l.link_kind}</Badge>
          <button type="button" class="rowlink ltx" title="open this fact" onclick={() => open(l)}>{l.text}</button>
          <span class="sm mute nowrap">{l.bank}{l.valid_to ? ' · retired' : ''}</span>
          <Bar value={l.link_weight} max={1} height={3} label="link strength {l.link_weight.toFixed(2)}" />
          <Button size="sm" variant="ghost" title="remove the link" onclick={() => unlink(l)}><Icon name="x" size={10} /></Button>
        </div>
      {:else}<div class="sm mute">not linked to anything yet — related facts are linked automatically when they are stored</div>{/each}
      <div class="row">
        <div class="grow"><Input size="sm" bind:value={linkQ} placeholder="link another fact: search…" onenter={findLink} /></div>
        <div class="kw"><Select size="sm" bind:value={linkKind} options={['related', 'supports', 'contradicts']} /></div>
        <Button size="sm" onclick={findLink}>Find</Button>
      </div>
      {#each linkHits as h (h.id)}
        <div class="lrow"><button type="button" class="rowlink ltx" onclick={() => addLink(h)} title="link this fact">{h.text}</button><span class="sm mute nowrap">{h.bank}</span><Button size="sm" onclick={() => addLink(h)}><Icon name="link" size={10} /></Button></div>
      {/each}
    </div>
  {/if}
  {#snippet footer()}
    {#if edit && edit.kind !== 'conclusion' && !edit.valid_to && !edit.pinned}<Button variant="ghost" title="Not wrong, just not worth keeping: ranked to the bottom now and expires by itself within a week" onclick={async () => { if (await call('memory.fact_fade', { id: edit.id })) { editOpen = false; toast('It will fade out within a week'); onfacts(); } }}>Not interesting</Button>{/if}
    {#if edit && edit.kind !== 'conclusion' && !edit.valid_to}<Button variant="ghost" title="retire with no replacement" onclick={markOutdated}>Mark outdated</Button>
      <Button variant="ghost" title="It is false: retired and marked rejected: it is not learned again, and is forgotten once nobody has brought it up for a month" onclick={async () => { if (await call('memory.fact_reject', { id: edit.id })) { toast('Marked as not true'); editOpen = false; onfacts(); onreview(); } }}>Not true</Button>{/if}
    <span class="grow"></span>
    {#if edit && edit.kind !== 'conclusion' && !edit.valid_to}<Button variant="ghost" title="Have an agent check this on the web and add what it finds" onclick={() => onresearch({ fact_id: edit.id, label: edit.text })}>Research</Button>{/if}
    <Button variant="ghost" onclick={() => { editOpen = false; editClosed(); }}>Cancel</Button>
    <Button variant="primary" onclick={saveFact}>Save</Button>
  {/snippet}
</Modal>

<style>
  .lk { display: flex; flex-direction: column; gap: 4px; border-top: 1px solid var(--line); padding-top: 6px; }
  .kw { width: 118px; flex: none; }
  .lrow { display: flex; align-items: center; gap: 6px; }
  .lrow.old { opacity: 0.55; }
  .lrow :global(.bar), .lrow > :global(div) { flex: none; width: 44px; }
  .ltx { flex: 1; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  .ltx.inline { flex: none; display: inline; color: var(--accent, var(--fg)); }
  .pinfield { display: flex; align-items: flex-end; padding-bottom: 6px; }
  .rvrow { display: flex; flex-direction: column; gap: 2px; padding: 6px 0; border-top: 1px solid var(--line-2); }
</style>
