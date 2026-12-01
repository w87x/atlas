<script>
  import { untrack } from 'svelte';
  import { S, call, listen, toast, confirmBox, ago, stamp } from '../store.svelte.js';
  import Button from '../ui/Button.svelte';
  import Badge from '../ui/Badge.svelte';
  import Field from '../ui/Field.svelte';
  import Input from '../ui/Input.svelte';
  import Select from '../ui/Select.svelte';
  import Bar from '../ui/Bar.svelte';
  import Modal from '../ui/Modal.svelte';

  let learnOpen = $state(false);
  let files = $state([]);
  let jobs = $state([]);
  let pick = $state(''); // the inbox file chosen
  let det = $state(null); // { info, me } for it
  let lr = $state({ me: '', title: '', since: '' });
  let inspecting = $state(false);
  let starting = $state(false);
  let picker = $state();
  const b64 = (f) => new Promise((res, rej) => { const r = new FileReader(); r.onload = () => res(String(r.result).split(',')[1] || ''); r.onerror = () => rej(r.error); r.readAsDataURL(f); });
  async function loadLearn() { files = (await call('ingest.files', {}, { quiet: true })) || []; jobs = (await call('ingest.jobs', {}, { quiet: true })) || []; }
  $effect(() => listen('ingest.update', () => { if (learnOpen) loadLearn(); }));
  async function inspect(name) {
    pick = name; det = null; inspecting = true;
    const r = await call('ingest.inspect', { ref: name });
    inspecting = false;
    if (r) { det = r; lr = { me: r.me || '', title: r.info.title, since: '' }; }
  }
  export function open() { learnOpen = true; loadLearn(); }
  async function uploadForLearn(e) {
    const f = e.target.files?.[0]; e.target.value = '';
    if (!f) return;
    if (f.size > 28 * 1024 * 1024) { toast('That file is larger than 28 MB — put it in the inbox folder instead', 'err'); return; }
    const name = await call('ingest.upload', { name: f.name, data: await b64(f) });
    if (name) { await loadLearn(); inspect(name); }
  }
  async function startLearn() {
    starting = true;
    const j = await call('ingest.start', { ref: pick, me: lr.me, title: lr.title, since: lr.since ? new Date(lr.since).toISOString() : null });
    starting = false;
    if (j) { toast(`Learning from ${j.name} in the background`); pick = ''; det = null; loadLearn(); }
  }
  async function removeFile(f) {
    if (!(await confirmBox({ title: 'Remove from inbox', text: `Remove “${f.name}” from the inbox?${f.facts ? ` The ${f.facts} facts learned from it stay in memory.` : ''}`, ok: 'Remove', danger: true }))) return;
    if (await call('ingest.delete', { name: f.name, forget: true })) { if (pick === f.name) { pick = ''; det = null; } loadLearn(); }
  }
  // a chat export picked elsewhere (e.g. the chat page) opens this modal on that file
  $effect(() => { if (S.learnFile) { const n = S.learnFile; S.learnFile = null; untrack(() => { learnOpen = true; loadLearn().then(() => inspect(n)); }); } });
  async function jobAction(j, m) { await call(m, { id: j.id }); loadLearn(); }
</script>

<Modal bind:open={learnOpen} title="Learn from a document" width={700}>
  <div class="sm mute">Atlas works out what the file is — a Telegram or WhatsApp export, a chat log, notes, an article, a PDF — reads it the way that kind needs and files what is worth remembering into memory as facts (about you, and about the people and projects in it). It runs in the background; the facts are marked as coming from the document.</div>
  <h4>Choose a file</h4>
  <div class="row"><input bind:this={picker} type="file" hidden onchange={uploadForLearn} /><Button size="sm" onclick={() => picker.click()}>Upload a file…</Button><span class="sm mute">or pick one already in the inbox</span></div>
  {#snippet fileRow(f)}
    <div class="frow2">
      <button type="button" class="rowlink ltx" class:on={pick === f.name} onclick={() => inspect(f.name)}>{f.name} <span class="mute sm">{(f.size / 1024).toFixed(0)} KB · {ago(f.modified)}</span></button>
      {#if f.status === 'needs_you'}<Badge tone="attn" title="a chat: tell Atlas which participant you are">needs you</Badge>{:else if f.status === 'unreadable'}<Badge tone="err" title={f.note}>can't read</Badge>{:else if f.status === 'learning'}<Badge tone="accent">learning</Badge>{:else if f.status === 'partial'}<Badge tone="warn" title="a job stopped before the end — start it again or resume it below">partly learned</Badge>{:else if f.status === 'learned'}<Badge tone="ok">{f.facts} facts</Badge>{/if}
      <Button size="sm" variant="ghost" title="Remove this file from the inbox (facts already learned stay in memory)" onclick={() => removeFile(f)}>Delete</Button>
    </div>
  {/snippet}
  {@const fresh = files.filter((f) => f.status !== 'learned')}
  {@const learned = files.filter((f) => f.status === 'learned')}
  <div class="sm mute">Not learned yet <span class="mute">{fresh.length}</span></div>
  {#each fresh as f (f.name)}{@render fileRow(f)}{:else}<div class="sm mute">nothing waiting</div>{/each}
  {#if learned.length}
    <div class="sm mute">Already learned <span class="mute">{learned.length}</span></div>
    {#each learned as f (f.name)}{@render fileRow(f)}{/each}
  {/if}
  {#if inspecting}<div class="sm mute">reading…</div>{/if}
  {#if det}
    <h4>{det.info.kind}</h4>
    <div class="sm">{det.info.messages ? det.info.messages.toLocaleString() + ' messages · ' : ''}{det.info.chars.toLocaleString()} characters · about {det.info.windows} model passes{#if det.info.from} · {stamp(det.info.from)} → {stamp(det.info.to)}{/if}</div>
    <Field label="Name for what it produces" hint="facts about people and the subject go to a bank with this name"><Input bind:value={lr.title} /></Field>
    {#if det.info.participants?.length}
      <Field label="Which one are you?" hint="facts about you go to your own bank; everything else is filed under the chat"><Select bind:value={lr.me} options={[{ value: '', label: '(none of them / not sure)' }, ...det.info.participants.map((p) => ({ value: p.name, label: p.name + ' — ' + p.messages + ' messages' }))]} /></Field>
      <Field label="Only from" hint="skip older messages (optional)"><input type="date" bind:value={lr.since} class="ans" /></Field>
    {/if}
    <div class="row end"><Button variant="accent" loading={starting} disabled={!lr.title.trim()} onclick={startLearn}>Start learning</Button></div>
  {/if}
  <h4>Jobs</h4>
  {#each jobs as j (j.id)}
    <div class="rvrow">
      <div class="row"><b>{j.name}</b><Badge tone={j.status === 'done' ? 'ok' : j.status === 'running' ? 'accent' : j.status === 'failed' ? 'err' : 'mute'}>{j.status}</Badge><span class="sm mute grow">{j.kind} → {j.title}</span><span class="sm">{j.facts} facts</span></div>
      <Bar value={j.done} max={Math.max(j.total, 1)} tone={j.status === 'failed' ? 'err' : 'accent'} height={4} label="{j.done} of {j.total} passes" />
      {#if j.error}<div class="sm mute">{j.error}</div>{/if}
      <div class="row end">
        {#if j.status === 'running'}<Button size="sm" variant="ghost" onclick={() => jobAction(j, 'ingest.cancel')}>Stop</Button>
        {:else if j.status !== 'done'}<Button size="sm" variant="ghost" onclick={() => jobAction(j, 'ingest.resume')}>Resume</Button>{/if}
        {#if j.status !== 'running'}<Button size="sm" variant="ghost" title="Remove this entry from the list" onclick={() => jobAction(j, 'ingest.forget_job')}>Clear</Button>{/if}
      </div>
    </div>
  {:else}<div class="sm mute">nothing learned from documents yet</div>{/each}
  {#snippet footer()}<Button variant="ghost" onclick={() => (learnOpen = false)}>Close</Button>{/snippet}
</Modal>

<style>
  .frow2 { display: flex; align-items: center; gap: 8px; }
  .frow2 .ltx { flex: 1; min-width: 0; }
  .ltx { flex: 1; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  .ltx.on { color: var(--accent, var(--fg)); font-weight: 700; }
  .ans { width: 100%; margin: 4px 0; padding: 4px 6px; border: 1px solid var(--line); border-radius: 4px; background: var(--bg2); color: var(--fg); font: inherit; }
  .rvrow { display: flex; flex-direction: column; gap: 2px; padding: 6px 0; border-top: 1px solid var(--line-2); }
</style>
