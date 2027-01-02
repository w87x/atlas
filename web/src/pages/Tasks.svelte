<script>
  import { untrack } from 'svelte';
  import { nearEnd } from '../lib/nearend.js';
  import MemoryUsed from '../lib/MemoryUsed.svelte';
  import Breakdown from '../lib/Breakdown.svelte';
  import { S, call, listen, toast, ago, fmtTokens, confirmBox } from '../lib/store.svelte.js';
  import Panel from '../lib/ui/Panel.svelte';
  import Button from '../lib/ui/Button.svelte';
  import Select from '../lib/ui/Select.svelte';
  import Led from '../lib/ui/Led.svelte';
  import Transcript from '../lib/Transcript.svelte';
  import Modal from '../lib/ui/Modal.svelte';
  import TaskReview from '../lib/TaskReview.svelte';
  import TaskAnswer from '../lib/TaskAnswer.svelte';
  import Badge from '../lib/ui/Badge.svelte';
  import Field from '../lib/ui/Field.svelte';
  import Empty from '../lib/ui/Empty.svelte';
  import Icon from '../lib/ui/Icon.svelte';

  let tasks = $state([]);
  let status = $state('');
  let collapsed = $state({});
  let detail = $state(null);
  let detailOpen = $state(false);
  let tick = $state(0);

  // task steps (the agent's todo_* checkpoints) don't ride with tasks.list — the tree list stays
  // light. They load with a task's detail (tasks.get carries its todos) and are cached here, so a
  // branch shows its steps once they've been fetched; a task.update for one already cached refreshes
  // it, which is how a running task's new steps appear without a dedicated push from the service.
  let steps = $state({});
  const openSteps = (t) => (steps[t.id] || []).filter((s) => !s.done);
  async function refreshSteps(id) {
    const r = await call('tasks.get', { id }, { quiet: true });
    if (!r) return;
    steps[id] = r.todos || [];
    if (detailOpen && detail?.task?.id === id) detail = { ...detail, todos: r.todos || [] };
  }

  let limit = $state(200);
  let exhausted = $state(false);
  async function load() {
    const r = await call('tasks.list', { status, limit }, { quiet: true });
    if (r) { tasks = r; exhausted = r.length < limit; }
  }
  // older tasks load as you scroll to the end of the list
  async function loadMore() { if (exhausted || limit >= 2000) return; limit += 200; await load(); }
  $effect(() => { status; untrack(() => { limit = 200; load(); }); });
  $effect(() => listen('task.update', (t) => {
    if (status && t.status !== status) { tasks = tasks.filter((x) => x.id !== t.id); return; }
    const i = tasks.findIndex((x) => x.id === t.id);
    if (i >= 0) tasks[i] = t; else tasks.unshift(t);
    if (detail?.task?.id === t.id) detail.task = t;
    if (t.id in steps) refreshSteps(t.id); // the run's todo_* calls surface with its task updates
  }));
  $effect(() => { const i = setInterval(() => tick++, 5000); return () => clearInterval(i); });

  // ── the tree ──
  // Children attach by parent_id, falling back to root_id for rows whose parent has not arrived
  // yet (the feed can deliver a child first — it re-attaches itself once the parent shows up). A
  // row with no resolvable parent floats at the top level rather than disappearing, and a parent
  // chain that loops back on itself (bad rows) is broken the same way.
  const tree = $derived.by(() => {
    const byId = new Map(tasks.map((t) => [t.id, t]));
    const parentOf = new Map(tasks.map((t) => {
      let p = byId.get(t.parent_id);
      if ((!p || p.id === t.id) && t.root_id != null && t.root_id !== t.id) p = byId.get(t.root_id);
      return [t.id, p && p.id !== t.id ? p : null];
    }));
    const loops = (t) => { for (let q = parentOf.get(t.id), n = 0; q && n < 100; q = parentOf.get(q.id), n++) if (q.id === t.id) return true; return false; };
    const kids = new Map();
    const roots = [];
    for (const t of tasks) {
      const p = parentOf.get(t.id);
      if (p && !loops(t)) { if (!kids.has(p.id)) kids.set(p.id, []); kids.get(p.id).push(t); } else roots.push(t);
    }
    roots.sort((a, b) => b.id - a.id);                            // newest tree first…
    for (const k of kids.values()) k.sort((a, b) => a.id - b.id); // …its steps oldest first, a plan unfolding
    return { roots, kids };
  });
  const kids = (t) => tree.kids.get(t.id) || [];
  // A tree with live work in it (running or waiting on you, anywhere below) starts expanded;
  // finished trees fold themselves away. An explicit toggle always wins over the default.
  const live = (t) => t.status === 'running' || t.status === 'waiting_input' || kids(t).some(live);
  const isOpen = (t) => (t.id in collapsed ? !collapsed[t.id] : live(t));
  const toggle = (t, e) => { e?.stopPropagation(); collapsed[t.id] = !isOpen(t); };
  // fold/expand the whole mobile tree at once: an explicit choice for every loaded task beats
  // the per-branch live default, and tasks arriving later keep falling back to it
  const anyOpen = $derived(tasks.some((t) => isOpen(t)));
  const setAllOpen = (open) => { for (const t of tasks) collapsed[t.id] = !open; };
  // checkpoint progress on parents: children finished (done and cancelled both count) out of the total
  const doneKids = (t) => kids(t).filter((c) => c.status === 'done' || c.status === 'cancelled').length;

  const asleep = (t) => t.status === 'queued' && t.wake_at && new Date(t.wake_at) > new Date();
  const statusText = (t) => (asleep(t) ? `sleeping until ${new Date(t.wake_at).toLocaleString([], { day: 'numeric', month: 'short', hour: '2-digit', minute: '2-digit' })}` : t.status.replace('_', ' '));
  const wakeNow = async (t, e) => { e?.stopPropagation(); if (await call('tasks.wake', { id: t.id })) { toast('Waking it up'); load(); } };
  const led = (s) => ({ queued: 'standby', running: 'ok', waiting_input: 'attention', partial: 'attention', done: 'ok', failed: 'error', cancelled: 'off' })[s] || 'off';
  const statusOpts = ['', 'queued', 'running', 'waiting_input', 'partial', 'done', 'failed', 'cancelled'].map((s) => ({ value: s, label: s || 'all statuses' }));

  // thumbs up/down on a finished result (kept as feedback Atlas learns from)
  let downNote = $state('');
  let askNote = $state(false);
  async function rate(t, r, note = '') {
    if (await call('tasks.rate', { id: t.id, rating: r, note })) {
      detail.meta = { ...(detail.meta || {}), rating: r, rating_note: note };
      askNote = false; downNote = '';
      toast(r > 0 ? 'Thanks — noted' : r < 0 ? 'Noted' : 'Rating cleared');
    }
  }
  async function open(t) {
    askNote = false; downNote = '';
    detail = await call('tasks.get', { id: t.id });
    if (detail) {
      doneWhenDraft = detail.meta?.criteria || '';
      steps[t.id] = detail.todos || []; // the detail fetch is also the lazy step load for the tree
      detailOpen = true;
    }
  }
  // the done-condition: the line that says when the task counts as done. The runner checks the
  // final answer against it before accepting (the verdict badges the task above); the agent sets
  // the same thing mid-run with task_done_when.
  let doneWhenDraft = $state('');
  async function saveDoneWhen(t) {
    const when = doneWhenDraft.trim();
    if (await call('tasks.done_when', { id: t.id, when })) {
      detail.meta = { ...(detail.meta || {}), criteria: when, criteria_met: null, criteria_gap: '' };
      toast(when ? 'Done-condition set — the answer will be checked against it' : 'Done-condition cleared');
    }
  }
  // a Today-page link sets S.selectedTask before navigating here; open it directly rather than making the
  // person find it in the list. Left set afterwards — harmless, and means returning to Tasks later still
  // shows what was last linked to.
  $effect(() => { if (S.selectedTask != null) untrack(() => open({ id: S.selectedTask })); });
  async function cancel(t, e) {
    e?.stopPropagation();
    if (await call('tasks.cancel', { id: t.id })) toast(`Task #${t.id} cancelled`);
  }
  let reviewId = $state(0);
  let answerId = $state(0);
  const rerunnable = (t) => t.status === 'cancelled' && t.from_kind === 'user';
  async function rerun(t, e) {
    e?.stopPropagation();
    const r = await call('tasks.rerun', { id: t.id });
    if (r) toast(`Rerunning as task #${r.id}`);
  }
  async function saveRoutine(t, e) {
    e?.stopPropagation();
    const r = await call('tasks.save_as_routine', { id: t.id });
    if (r) toast(`Asked Atlas to turn this into a skill (task #${r.id})`);
  }
  async function prune() {
    if (await confirmBox({ title: 'Prune tasks', text: 'Delete finished tasks older than 7 days?', ok: 'Prune' })) {
      const n = await call('tasks.prune', { days: 7 });
      toast(`${n} tasks removed`); load();
    }
  }
  // export finished tasks' transcripts as fine-tuning trajectories (JSONL, OpenAI chat format)
  async function exportTrajectories() {
    const r = await call('tasks.trajectories', { status: 'all', limit: 1000 });
    if (!r) return;
    const n = r.trimEnd().split('\n').filter(Boolean).length;
    if (!n) { toast('No finished tasks with transcripts to export', 'warn'); return; }
    const url = URL.createObjectURL(new Blob([r], { type: 'application/jsonl' }));
    const a = Object.assign(document.createElement('a'), { href: url, download: `atlas-trajectories-${new Date().toISOString().slice(0, 16).replace(/[:T]/g, '-')}.jsonl` });
    a.click();
    setTimeout(() => URL.revokeObjectURL(url), 1000);
    toast(`Exported ${n} training trajectories`);
  }
</script>

<!-- one desktop node: a single compact grid row (carat LED #id title checkpoints … status tokens age
     actions), its children nested one .kids container below it — file-tree guides, not boxes -->
{#snippet node(t)}
  {@const k = kids(t)}
  {@const dn = doneKids(t)}
  {@const st = openSteps(t)}
  <div class="nd" class:sel={detail?.task?.id === t.id && detailOpen} class:userReq={t.from_kind === 'user'} role="button" tabindex="0" onclick={() => open(t)} onkeydown={(e) => e.key === 'Enter' && open(t)}>
    {#if k.length || st.length}<button class="g1 car" title={isOpen(t) ? 'fold this branch' : 'unfold this branch'} onclick={(e) => toggle(t, e)}>{isOpen(t) ? '▾' : '▸'}</button>{:else}<span class="g1"></span>{/if}
    <span class="g2"><Led state={led(t.status)} pulse={t.status === 'running' || t.status === 'waiting_input'} size={8} /></span>
    <span class="g3 mute sm">#{t.id}</span>
    <span class="g4 ttw">
      <span class="ttl ellipsis">{t.title}</span>
      {#if k.length}<span class="ck sm" class:all={dn === k.length} title="{dn} of {k.length} steps finished">{dn}/{k.length}{#if dn === k.length} ✓{/if}</span>{/if}
    </span>
    <span class="g5 stx ellipsis {t.status === 'failed' ? 'err' : t.status === 'waiting_input' || t.status === 'partial' ? 'attn' : 'dim'}" title={asleep(t) ? t.wake_note : ''}>{statusText(t)}</span>
    <span class="g6 mute sm">{fmtTokens(t.tokens_in)}↑ {fmtTokens(t.tokens_out)}↓</span>
    <span class="g7 mute sm" title={new Date(t.created_at).toLocaleString()}>{ago(t.created_at)}</span>
    <span class="g8 act">
      {#if asleep(t)}<Button size="sm" variant="ghost" title="End the sleep now: {t.wake_note}" onclick={(e) => wakeNow(t, e)}>Wake now</Button>{/if}
      {#if t.status === 'queued' || t.status === 'running' || t.status === 'waiting_input'}<Button size="sm" variant="danger" onclick={(e) => cancel(t, e)}>Stop</Button>
      {/if}
      {#if t.status === 'waiting_input'}<Button size="sm" variant="accent" onclick={(e) => { e.stopPropagation(); answerId = t.id; }}>Answer…</Button>
      {:else if rerunnable(t)}<Button size="sm" variant="ghost" onclick={(e) => rerun(t, e)}>Rerun</Button>
      {:else if t.status === 'done'}<Button size="sm" variant="ghost" onclick={(e) => saveRoutine(t, e)}>Save as routine</Button>{/if}
    </span>
    {#if t.question}<div class="sub attn sm ellipsis">? {t.question}</div>
    {:else if t.status === 'partial'}<div class="sub attn sm ellipsis">⚠ {t.error}</div>
    {:else if t.status === 'failed'}<div class="sub err sm ellipsis">{t.error}</div>{/if}
  </div>
  {#if (k.length || st.length) && isOpen(t)}
    <div class="kids">
      {#each k as c (c.id)}{@render node(c)}{/each}
      {#each st as s (s.id)}<div class="leaf" title={s.note}><span class="ellipsis sm">○ {s.text}</span></div>{/each}
    </div>
  {/if}
{/snippet}

<!-- one mobile node: the card list, children nested one indent level — same LED / carat / counter language -->
{#snippet mnode(t, lvl)}
  {@const k = kids(t)}
  {@const dn = doneKids(t)}
  {@const st = openSteps(t)}
  <div class="mcard" class:sub={lvl > 0} class:userReq={t.from_kind === 'user'} role="button" tabindex="0" onclick={() => open(t)} onkeydown={(e) => e.key === 'Enter' && open(t)}>
    <div class="mtop">
      <Led state={led(t.status)} pulse={t.status === 'running' || t.status === 'waiting_input'} size={9} />
      {#if k.length || st.length}<button class="car" title={isOpen(t) ? 'fold this branch' : 'unfold this branch'} onclick={(e) => toggle(t, e)}>{isOpen(t) ? '▾' : '▸'}</button>{/if}
      {#if k.length}<span class="mute sm" title="{dn} of {k.length} steps finished">{dn}/{k.length}{#if dn === k.length} ✓{/if}</span>{/if}
      <span class="grow"></span><span class="mute sm">#{t.id} · {ago(t.created_at)}</span>
    </div>
    <div class="mtitle">{t.title}</div>
    {#if t.question}<div class="attn sm mline">? {t.question}</div>
    {:else if t.status === 'partial'}<div class="attn sm mline">⚠ {t.error}</div>
    {:else if t.status === 'failed'}<div class="err sm mline">{t.error}</div>{/if}
    <div class="mbot">
      <span class={t.status === 'failed' ? 'err' : t.status === 'waiting_input' || t.status === 'partial' ? 'attn' : 'dim'} style="font-size:var(--fs-sm)" title={asleep(t) ? t.wake_note : ''}>{statusText(t)}</span>{#if asleep(t)}<Button size="sm" variant="ghost" title="End the sleep now: {t.wake_note}" onclick={(e) => wakeNow(t, e)}>Wake now</Button>{/if}
      <span class="mute sm">{fmtTokens(t.tokens_in)}↑ {fmtTokens(t.tokens_out)}↓</span><span class="grow"></span>
      {#if t.status === 'queued' || t.status === 'running' || t.status === 'waiting_input'}<Button size="sm" variant="danger" onclick={(e) => cancel(t, e)}>Stop</Button>
      {/if}
      {#if t.status === 'waiting_input'}<Button size="sm" variant="accent" onclick={(e) => { e.stopPropagation(); answerId = t.id; }}>Answer…</Button>
      {:else if rerunnable(t)}<Button size="sm" variant="ghost" onclick={(e) => rerun(t, e)}>Rerun</Button>{/if}
    </div>
  </div>
  {#if (k.length || st.length) && isOpen(t)}
    {#each k as c (c.id)}{@render mnode(c, lvl + 1)}{/each}
    {#each st as s (s.id)}<div class="mleaf sm ellipsis" title={s.note}>○ {s.text}</div>{/each}
  {/if}
{/snippet}

<div class="pg">
{#if S.narrow}
  <div class="mchips">
    {#each [['', 'All'], ['running', 'Running'], ['waiting_input', 'Waiting'], ['partial', 'Stopped'], ['done', 'Done'], ['failed', 'Failed']] as [v, l]}
      <button type="button" class="mchip" class:on={status === v} onclick={() => (status = v)}>{l}</button>
    {/each}
    <button type="button" class="mchip" onclick={() => setAllOpen(!anyOpen)}>{anyOpen ? 'Fold all' : 'Expand all'}</button>
  </div>
  <div class="mlist scroll" use:nearEnd={loadMore}>
    {#each tree.roots as t (t.id)}
      {@render mnode(t, 0)}
    {:else}<Empty>the queue is empty</Empty>{/each}
  </div>
{:else}
  <div class="bar">
    <div class="w"><Select bind:value={status} options={statusOpts} size="sm" /></div>
    <span class="grow"></span>
    <span class="sm dim">{tasks.length} tasks</span>
    <Button size="sm" variant="ghost" onclick={load}><Icon name="refresh" size={11} /></Button>
    <Button size="sm" variant="ghost" title="Download finished tasks' transcripts as fine-tuning trajectories (JSONL)" onclick={exportTrajectories}>Export trajectories</Button>
    <Button size="sm" variant="ghost" onclick={prune}>Prune</Button>
  </div>
  <Panel title="Task queue" flush grow>
    <div class="tree scroll" use:nearEnd={loadMore}>
      <div class="hd"><span class="g3">#</span><span class="g4">Task</span><span class="g5">Status</span><span class="g6">Tokens</span><span class="g7">Age</span></div>
      {#each tree.roots as t (t.id)}
        {@render node(t)}
      {:else}
        <Empty>the queue is empty</Empty>
      {/each}
    </div>
  </Panel>
{/if}
</div>

<Modal bind:open={detailOpen} title="Task #{detail?.task?.id}" width={860}>
  {#if detail}
    {@const t = detail.task}
    <MemoryUsed taskId={t.id} />
    <div class="row wrap gap-12 sm">
      <span><Led state={led(t.status)} size={8} /> {t.status}</span><span class="dim">from {t.from_kind}{t.from_name && t.from_kind !== 'user' ? ' · ' + t.from_name : ''}</span>
      <span class="dim">depth {t.depth}</span><span class="dim">{fmtTokens(t.tokens_in)}↑ {fmtTokens(t.tokens_out)}↓</span>
      {#if t.status === 'partial' || t.status === 'failed'}<span class="grow"></span>{#if t.acknowledged_at}<Badge tone="mute">acknowledged</Badge>{/if}{#if !t.acknowledged_at}<Button size="sm" variant="ghost" title="Nothing more to do here — remove it from Needs attention" onclick={(e) => { e.stopPropagation(); call('tasks.ack', { id: t.id }).then(() => load()); }}>Dismiss</Button>{/if}<Button size="sm" variant="accent" onclick={() => (reviewId = t.id)}>Review…</Button>
      {:else if rerunnable(t)}<span class="grow"></span><Button size="sm" variant="primary" onclick={(e) => rerun(t, e)}>Rerun</Button>
      {:else if t.status === 'done'}<span class="grow"></span><Button size="sm" variant="ghost" onclick={(e) => saveRoutine(t, e)}>Save as routine</Button>{/if}
    </div>
    {#if t.status === 'done' || t.status === 'partial'}
      <div class="row wrap gap-8 sm" style="margin:4px 0">
        <span class="dim">Was this result good?</span>
        <Button size="sm" variant={detail.meta?.rating === 1 ? 'accent' : 'ghost'} title="Good" onclick={() => rate(t, detail.meta?.rating === 1 ? 0 : 1)}>👍</Button>
        <Button size="sm" variant={detail.meta?.rating === -1 ? 'accent' : 'ghost'} title="Not good" onclick={() => (detail.meta?.rating === -1 ? rate(t, 0) : (askNote = true))}>👎</Button>
        {#if detail.meta?.rating === -1 && detail.meta?.rating_note}<span class="dim">“{detail.meta.rating_note}”</span>{/if}
        {#if detail.meta?.criteria}<Badge tone={detail.meta.criteria_met === false ? 'err' : detail.meta.criteria_met ? 'ok' : 'mute'} title={'Done meant: ' + detail.meta.criteria + (detail.meta.criteria_gap ? '\n' + detail.meta.criteria_gap : '')}>{detail.meta.criteria_met === false ? 'criteria not met' : detail.meta.criteria_met ? 'criteria met' : detail.meta.criteria_gap ? 'check unavailable' : 'criteria set'}</Badge>{/if}
        {#if detail.meta?.audit}<Badge tone={detail.meta.audit === 'ok' ? 'ok' : 'err'} title={detail.meta.audit_note || 'The main model re-checked this routine run'}>{detail.meta.audit === 'ok' ? 'audited: ok' : 'audit: problem'}</Badge>{/if}
      </div>
      {#if askNote}
        <div class="row gap-8" style="margin-bottom:6px"><input class="grow" bind:value={downNote} placeholder="What was wrong? (optional)" onkeydown={(e) => e.key === 'Enter' && rate(t, -1, downNote)} /><Button size="sm" variant="primary" onclick={() => rate(t, -1, downNote)}>Send</Button></div>
      {/if}
    {/if}
    <Breakdown b={detail.breakdown} />
    <Field label="Input"><pre>{t.input}</pre></Field>
    <Field label="Done when">
      <div class="row gap-8">
        <input class="grow" bind:value={doneWhenDraft} placeholder="what must be true for this to count as done — the runner checks the final answer against it before accepting" onkeydown={(e) => e.key === 'Enter' && saveDoneWhen(t)} />
        <Button size="sm" variant="ghost" title="Set from here or in chat — the agent records it with task_done_when; the verdict badges the task above" onclick={() => saveDoneWhen(t)}>{detail.meta?.criteria ? 'Update' : 'Set'}</Button>
      </div>
    </Field>
    {#if t.question}<Field label="Waiting for"><pre class="attn">{t.question}</pre></Field>{/if}
    {#if t.result}<details class="fold" open><summary>Result</summary><pre>{t.result}</pre></details>{/if}
    {#if detail.meta?.handover}<details class="fold"><summary>Handover note</summary><pre>{detail.meta.handover}</pre></details>{/if}
    {#if t.error}<Field label="Error"><pre class="err">{t.error}</pre></Field>{/if}
    {#if detail.summary}
      {@const sm = detail.summary}
      <Field label="Summary">
        <div class="summary sm">
          <div><b>Goal:</b> {sm.goal}</div>
          {#if sm.decisions}<div><b>Decisions:</b> {sm.decisions}</div>{/if}
          {#if sm.attempts}<div><b>Attempts:</b> {sm.attempts}</div>{/if}
          <div><b>Outcome:</b> {sm.outcome}</div>
          {#if sm.unfinished}<div><b>Unfinished:</b> {sm.unfinished}</div>{/if}
        </div>
      </Field>
    {/if}
    {#if detail.todos?.length}
      <Field label="Steps">
        <div class="stps sm">
          {#each detail.todos as s (s.id)}
            <div class="stp" class:dn={s.done} title={s.note}>
              <span class="gl">{s.done ? '✓' : '○'}</span><span class="ellipsis">{s.text}</span>
            </div>
          {/each}
        </div>
      </Field>
    {/if}
    {#if detail.transcript?.length}
      <details class="fold"><summary>Transcript ({detail.transcript.length} messages)</summary>
        <Transcript messages={detail.transcript} />
      </details>
    {/if}
  {/if}
</Modal>

<TaskAnswer taskId={answerId} onclose={() => (answerId = 0)} ondone={() => { detailOpen = false; load(); }} />
<TaskReview taskId={reviewId} onclose={() => (reviewId = 0)} ondone={() => { detailOpen = false; load(); }} />

<style>
  /* a task straight from you is always top-level; picked out so it isn't mistaken for a background
     task Atlas started on its own */
  .nd.userReq .ttl, .mcard.userReq .mtitle { color: var(--accent-hi); font-weight: 700; }
  /* ── desktop tree: one compact grid row per node, children nested inside a .kids container with a
     left border — file-tree guides and elbow dents, no boxes ── */
  .tree { flex: 1; padding-bottom: 8px; font-variant-numeric: tabular-nums; }
  .nd, .hd { display: grid; grid-template-columns: 14px 10px 44px minmax(0, 1fr) minmax(110px, 190px) 100px 44px max-content; column-gap: 7px; align-items: center; }
  .leaf { display: grid; grid-template-columns: 14px 10px 44px minmax(0, 1fr); column-gap: 7px; align-items: center; padding: 1px 8px; color: var(--fg-dim); }
  .leaf > span:last-child { grid-column: 4; }
  .g1 { grid-column: 1; } .g2 { grid-column: 2; display: flex; } .g3 { grid-column: 3; } .g4 { grid-column: 4; }
  .g5 { grid-column: 5; } .g6 { grid-column: 6; } .g7 { grid-column: 7; } .g8 { grid-column: 8; justify-self: end; }
  .hd { position: sticky; top: 0; z-index: 2; background: var(--bg-1); padding: 3px 8px; color: var(--fg-mute); text-transform: uppercase; letter-spacing: 0.06em; font-size: var(--fs-sm); white-space: nowrap; }
  .nd { position: relative; padding: 2px 8px; cursor: pointer; }
  .nd:hover { background: var(--bg-2); }
  .nd.sel { background: var(--bg-3); box-shadow: inset 2px 0 0 var(--fg); }
  .ttw { display: flex; align-items: center; gap: 6px; min-width: 0; }
  .ck { flex: none; color: var(--fg-mute); }
  .ck.all { color: var(--fg-dim); } /* every step finished: the ✓ reads as a completed checklist */
  .act { display: flex; gap: 4px; justify-content: flex-end; }
  .sub { grid-column: 4 / -1; padding-bottom: 2px; }
  .kids { margin-left: 18px; border-left: 1px solid var(--line-2); }
  .kids > .nd::before { content: ''; position: absolute; top: 50%; left: -18px; width: 12px; height: 1px; background: var(--line-2); }
  .kids > .leaf::before { content: ''; position: absolute; top: 50%; left: -18px; width: 12px; height: 1px; background: var(--line-2); }
  .leaf { position: relative; cursor: default; }
  .leaf > span { color: var(--fg-dim); font-size: var(--fs-sm); }
  .mchips { display: flex; gap: 6px; overflow-x: auto; flex: none; scrollbar-width: none; }
  .mchips::-webkit-scrollbar { display: none; }
  .mchip { flex: none; min-height: 36px; padding: 0 14px; background: var(--bg-1); border: 1px solid var(--line-2); color: var(--fg-dim); font-size: var(--fs-sm); white-space: nowrap; }
  .mchip.on { color: var(--fg-hi); border-color: var(--accent); background: linear-gradient(180deg, rgb(var(--rgb-fg) / 0.14), transparent); }
  .mlist { flex: 1; min-height: 0; overflow-y: auto; display: flex; flex-direction: column; gap: 8px; padding-bottom: 8px; }
  .mcard { flex: none; padding: 10px 12px; background: var(--panel-bg); border: 1px solid var(--line-2); display: flex; flex-direction: column; gap: 6px; cursor: pointer; }
  .mcard:active { background: var(--bg-2); }
  /* children on the card list: one indent level in, slimmer, quieter — same LED / carat / counter language */
  .mcard.sub { margin-left: 14px; padding: 7px 10px; }
  .mcard.sub:not(.userReq) .mtitle { color: var(--fg-dim); }
  /* a step leaf on the card list: quieter than a sub-card, no box — just the dim line under its task */
  .mleaf { margin-left: 14px; padding: 3px 10px; color: var(--fg-dim); overflow-wrap: anywhere; }
  .mtop, .mbot { display: flex; align-items: center; gap: 8px; }
  .mtitle { color: var(--fg-hi); line-height: 1.4; overflow-wrap: anywhere; display: -webkit-box; -webkit-line-clamp: 3; line-clamp: 3; -webkit-box-orient: vertical; overflow: hidden; }
  .mline { overflow-wrap: anywhere; display: -webkit-box; -webkit-line-clamp: 2; line-clamp: 2; -webkit-box-orient: vertical; overflow: hidden; }
  .pg { display: flex; flex-direction: column; gap: 6px; height: 100%; min-height: 0; }
  .bar { display: flex; align-items: center; gap: 8px; flex: none; }
  .w { width: 190px; }
  .car { background: none; border: 0; color: var(--fg-mute); padding: 0; width: 14px; line-height: 1; }
  .car:hover { color: var(--fg-hi); }
  .summary div + div { margin-top: 6px; }
  /* the steps checklist in the detail: open rows plain, done rows dim and struck — the note rides
      along as the row's tooltip */
  .stps { display: flex; flex-direction: column; gap: 2px; }
  .stp { display: flex; gap: 7px; align-items: baseline; min-width: 0; }
  .stp .gl { flex: none; color: var(--fg-mute); }
  .stp > span:last-child { flex: 1; min-width: 0; }
  .stp.dn { color: var(--fg-dim); text-decoration: line-through; }
  .stp.dn .gl { color: var(--fg-dim); }
  .fold { border: 1px solid var(--line-2); padding: 4px 8px; }
  .fold > summary { cursor: pointer; color: var(--fg-dim); font-size: var(--fs-sm); text-transform: uppercase; letter-spacing: 0.08em; }
  .fold[open] > summary { margin-bottom: 6px; }
</style>
