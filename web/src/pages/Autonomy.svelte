<script>
  import QuestionForm from '../lib/QuestionForm.svelte';
  import { S, call, listen, toast, confirmBox, loadSetting, saveSetting, ago, until, stamp } from '../lib/store.svelte.js';
  import Panel from '../lib/ui/Panel.svelte';
  import Tabs from '../lib/ui/Tabs.svelte';
  import Button from '../lib/ui/Button.svelte';
  import Input from '../lib/ui/Input.svelte';
  import Select from '../lib/ui/Select.svelte';
  import Switch from '../lib/ui/Switch.svelte';
  import Badge from '../lib/ui/Badge.svelte';
  import Empty from '../lib/ui/Empty.svelte';
  import Icon from '../lib/ui/Icon.svelte';
  import Checkbox from '../lib/ui/Checkbox.svelte';
  import Segmented from '../lib/ui/Segmented.svelte';
  import Modal from '../lib/ui/Modal.svelte';
  import Field from '../lib/ui/Field.svelte';
  import Textarea from '../lib/ui/Textarea.svelte';
  import Tip from '../lib/ui/Tip.svelte';

  let tab = $state('brief');

  let cfg = $state({ enabled: true });
  $effect(() => { loadSetting('autonomy', { enabled: true }).then((c) => (cfg = c)); });
  const saveCfg = () => saveSetting('autonomy', cfg, 'Autonomy settings saved');

  // ── briefings ──
  let briefs = $state([]);
  let showDismissed = $state(false);
  let readB = $state(null); // the briefing open in the "Read" modal
  // every briefing, dismissed ones included, with the unread ones called out — a bare unread count read "0" once everything was opened
  const briefBadge = $derived.by(() => { const n = briefs.filter((b) => b.status === 'new').length; return n ? `${n} new · ${briefs.length}` : briefs.length; });
  async function loadB() { briefs = (await call('briefings.list', {}, { quiet: true })) || []; arrive(); }
  // arriving from elsewhere: jump to the right tab and open the briefing that was clicked
  function arrive() {
    if (S.autonomyTab) { tab = S.autonomyTab; S.autonomyTab = null; }
    if (S.openBriefing) {
      const b = briefs.find((x) => x.id === S.openBriefing);
      S.openBriefing = null;
      if (b) { tab = 'brief'; openRead(b); }
    }
  }
  arrive();
  $effect(() => { loadB(); return listen('briefing.new', loadB); });
  $effect(() => { S.briefRev; if (S.briefRev) loadB(); }); // the full-screen reader changed one
  const shown = $derived(briefs.filter((b) => showDismissed || (b.status !== 'dismissed' && b.status !== 'superseded')));
  // cards (as before) or a compact grouped list — by day or by agent – remembered per browser
  const lsg = (k, d) => { try { return localStorage.getItem(k) || d; } catch { return d; } };
  let bView = $state(lsg('assistant.briefView', 'cards'));
  let bGroup = $state(lsg('assistant.briefGroup', 'day'));
  $effect(() => { try { localStorage.setItem('assistant.briefView', bView); localStorage.setItem('assistant.briefGroup', bGroup); } catch {} });
  const dayKey = (t) => { const d = new Date(t), n = new Date(); const diff = Math.floor((new Date(n.getFullYear(), n.getMonth(), n.getDate()) - new Date(d.getFullYear(), d.getMonth(), d.getDate())) / 864e5); return diff <= 0 ? 'Today' : diff === 1 ? 'Yesterday' : diff < 7 ? 'This week' : 'Earlier'; };
  const bGroups = $derived.by(() => {
    const m = new Map();
    for (const b of shown) { const k = bGroup === 'agent' ? b.agent : dayKey(b.created_at); if (!m.has(k)) m.set(k, []); m.get(k).push(b); }
    return [...m].map(([label, items]) => ({ label, items }));
  });
  async function dismiss(b, status) {
    // optimistic: the card should visibly react right away, not just after the next load
    b.status = status;
    await call('briefings.status', { id: b.id, status });
    loadB();
    // close the Read modal only on an actual dismiss — openRead marks it delivered too and must not self-close
    if (status === 'dismissed' && readB?.id === b.id) readB = null;
  }
  let replyText = $state('');
  let replying = $state(false);
  // b.kind === 'question' is the reliable signal (memory analysis explicitly raised it); the old body-sniffing
  // heuristic stays as a fallback for anything else that happens to read as a question (e.g. a dream briefing).
  const asks = (b) => !b.reply && (b.kind === 'question' || b.questions?.length > 0);
  // a briefing a schedule produced (the reply is an instruction to act: textarea below or a "go")
  const runnable = (b) => !b.reply && b.runnable;
  async function sendReply(text = replyText) {
    replying = true;
    const ok = await call('briefings.reply', { id: readB.id, text });
    replying = false;
    if (ok) { readB.reply = text; readB.replied_at = new Date().toISOString(); replyText = ''; toast(readB.runnable ? `${readB.agent} is running with your reply` : `${readB.agent} got your answer`); loadB(); }
  }
  function openRead(b) { replyText = ''; readB = b; if (b.status === 'new') dismiss(b, 'delivered'); }
  async function saveToObsidian(b) {
    const rel = await call('briefings.save_obsidian', { id: b.id });
    if (rel) toast(`Saved to Obsidian: ${rel}`);
  }
  // the prune button's handler: delete every dismissed and superseded briefing for good. The count
  // comes from what's loaded, so the confirm names a number that matches what the user sees.
  async function pruneDismissed() {
    const gone = briefs.filter((b) => b.status === 'dismissed' || b.status === 'superseded');
    if (!gone.length) return;
    if (!(await confirmBox({ title: 'Prune briefings', text: `Delete ${gone.length} dismissed and superseded briefing${gone.length === 1 ? '' : 's'} for good?`, ok: 'Prune', danger: true }))) return;
    const n = await call('briefings.prune', {});
    if (n != null) { toast(`Pruned ${n} briefing${n === 1 ? '' : 's'}`); loadB(); }
  }

  // ── schedules ──
  let crons = $state([]);
  let cronPreview = $state(null);
  let cOpen = $state(false);
  let nc = $state(null);
  const presets = [
    { value: '*/30 * * * *', label: 'every 30 minutes' }, { value: '0 * * * *', label: 'hourly' }, { value: '0 9 * * *', label: 'daily 09:00' }, { value: '0 8 * * 1-5', label: 'weekdays 08:00' },
    { value: '0 20 * * *', label: 'daily 20:00' }, { value: '0 10 * * 6', label: 'Saturday 10:00' }, { value: '0 9 1 * *', label: 'monthly, the 1st' }, { value: '@every 2h', label: 'every 2 hours' },
  ];
  async function loadC() { crons = (await call('crons.list', {}, { quiet: true })) || []; }
  $effect(() => { loadC(); return listen('cron.fired', loadC); });
  // A schedule can also wake on a tracker event instead of the clock; those are made
  // through chat only, so this page reads the condition out and never edits it.
  const triggerLine = (g) => {
    const kinds = Array.isArray(g?.kinds) && g.kinds.length ? g.kinds.join('/') : typeof g?.kinds === 'string' && g.kinds ? g.kinds : 'any';
    return [g?.tracker, kinds, g?.key, g?.column, g?.contains ? '~' + g.contains : ''].filter(Boolean).join(' · ');
  };

  // ── job suggestions: what the job review (merges of near-duplicates, rewrites of jobs that keep failing) proposes ──
  let proposals = $state([]);
  let revRunning = $state(false);
  const pendingProps = $derived(proposals.filter((p) => p.status === 'pending'));
  const appliedProps = $derived(proposals.filter((p) => p.status === 'applied').slice(0, 5));
  async function loadProps() { proposals = (await call('crons.proposals', {}, { quiet: true })) || []; }
  $effect(() => { if (tab === 'cron') { loadProps(); return listen('jobs.proposal', loadProps); } });
  async function runReview() {
    revRunning = true;
    const ok = await call('crons.review', { run_now: true });
    revRunning = false;
    if (ok) { toast('Job review started — suggestions will appear here'); setTimeout(loadProps, 8000); }
  }
  async function applyProposal(p) { if (await call('crons.apply_proposal', { id: p.id })) { toast(`Applied: ${p.title}`); loadProps(); loadC(); } }
  async function dismissProposal(p) { if (await call('crons.dismiss_proposal', { id: p.id })) { loadProps(); } }
  async function undoProposal(p) { if (await call('crons.undo_proposal', { id: p.id })) { toast(`Undone: ${p.title}`); loadProps(); loadC(); } }
  $effect(() => {
    const expr = cOpen ? nc?.expr : '';
    cronPreview = null;
    if (!expr) return;
    let active = true;
    const timer = setTimeout(async () => {
      const result = await call('crons.preview', { expr }, { quiet: true });
      if (active) cronPreview = result || null;
    }, 300);
    return () => { active = false; clearTimeout(timer); };
  });
  async function saveCron() { if (await call('crons.save', $state.snapshot(nc))) { cOpen = false; loadC(); toast('Schedule saved'); } }
  async function toggleCron(c) { await call('crons.save', $state.snapshot(c)); loadC(); }
  async function runCron(c) { if (await call('crons.run', { id: c.id })) toast(`${c.name} queued`); }
  async function delCron(c) { if (await confirmBox({ title: 'Delete schedule', text: c.name, ok: 'Delete', danger: true })) { await call('crons.delete', { id: c.id }); loadC(); } }

  // ── heartbeat: one standing checklist, looked through quietly every so often ──
  let hb = $state({ enabled: false, every_min: 30, agent: 'Atlas', checklist: '', beats: [], next_run: '' });
  async function loadHb() { const r = await call('heartbeat.get', {}, { quiet: true }); if (r) hb = { ...hb, ...r, beats: r.beats || [] }; }
  async function saveHb() { if (await call('heartbeat.save', { enabled: hb.enabled, every_min: Number(hb.every_min), agent: hb.agent, checklist: hb.checklist })) { toast('Heartbeat saved'); loadHb(); } }
  async function beatNow() { if (await call('heartbeat.run', {})) { toast('A beat is running'); setTimeout(loadHb, 4000); } }
  $effect(() => { if (tab === 'heart') loadHb(); });
  $effect(() => { if (tab === 'heart') return listen('task.update', loadHb); });

</script>

<div class="pg">
  <div class="ctl">
    <Switch bind:checked={cfg.enabled} label="autonomy" onchange={saveCfg} />
    <span class="sm mute" title="a window in which scheduled autonomy stays quiet: a job due inside it is held until the window closes and fires once, event firings wait for the next event after it. May cross midnight; empty = off.">quiet</span>
    <span class="quiet-in" title="start (your time zone)"><Input size="sm" type="time" bind:value={cfg.quiet_start} onchange={saveCfg} disabled={!cfg.enabled} /></span>
    <span class="sm mute">–</span>
    <span class="quiet-in" title="end (your time zone)"><Input size="sm" type="time" bind:value={cfg.quiet_end} onchange={saveCfg} disabled={!cfg.enabled} /></span>
  </div>
  <Tabs tabs={[{ id: 'brief', label: 'Briefings', badge: briefBadge }, { id: 'cron', label: 'Schedules', badge: crons.length ? `${crons.length}${pendingProps.length ? ' · ' + pendingProps.length + '↑' : ''}` : '' }, { id: 'heart', label: 'Heartbeat' }]} bind:active={tab} />

  {#if tab === 'brief'}
    <div class="bar"><span class="sm mute">Briefings distilled from everything known about you land here; importance 4+ is pushed to you immediately. Genuine open questions from memory analysis (e.g. an unresolved preference between two named options) land here too, marked "question", in their own Telegram topic.</span><span class="grow"></span>
      {#if briefs.some((b) => b.status === 'dismissed' || b.status === 'superseded')}<Checkbox bind:checked={showDismissed} label="show dismissed &amp; superseded ({briefs.filter((b) => b.status === 'dismissed' || b.status === 'superseded').length})" /><Button size="sm" variant="ghost" title="delete every dismissed and superseded briefing for good" onclick={pruneDismissed}><Icon name="trash" size={11} /> Prune</Button>{/if}
      <Segmented size="sm" bind:value={bView} options={[{ value: 'cards', label: 'cards' }, { value: 'list', label: 'list' }]} />
      {#if bView === 'list'}<Segmented size="sm" bind:value={bGroup} options={[{ value: 'day', label: 'by day' }, { value: 'agent', label: 'by agent' }]} />{/if}
      <Button size="sm" onclick={() => { S.reader.id = null; S.reader.open = true; }} title="Read them one at a time, full screen"><Icon name="edit" size={11} /> Reader</Button>
    </div>
    {#if bView === 'list'}
      <Panel flush grow>
        <div class="scroll">
          {#each bGroups as g (g.label)}
            <div class="bgh">{g.label} <span class="mute">{g.items.length}</span></div>
            {#each g.items as b (b.id)}
              <button type="button" class="brow" class:unread={b.status === 'new'} class:gone={b.status === 'dismissed' || b.status === 'superseded'} onclick={() => openRead(b)}>
                <Badge tone={b.importance >= 4 ? 'attn' : 'mute'}>P{b.importance}</Badge>
                {#if b.status === 'superseded'}<Badge tone="mute" title={`replaced by a newer report of the same ${b.subject?.startsWith('watch:') ? 'watch' : 'thing'}`}>superseded</Badge>{/if}
                {#if asks(b)}<Badge tone="attn" title="this briefing asks you something">?</Badge>{/if}
                {#if runnable(b)}<Badge tone="ok" title="this briefing came from a schedule — reply to make it run">run</Badge>{/if}
                <span class="hi grow ellipsis">{b.title}</span>
                <span class="sm dim ellipsis" style="max-width:38%">{b.body}</span>
                <span class="sm mute nowrap">{bGroup === 'agent' ? '' : b.agent + ' · '}{ago(b.created_at)}</span>
              </button>
            {/each}
          {:else}<Empty>no briefings yet</Empty>{/each}
        </div>
      </Panel>
    {:else}
    <div class="cards scroll">
      {#each shown as b (b.id)}
        <div class="card" class:unread={b.status === 'new'} class:gone={b.status === 'dismissed' || b.status === 'superseded'}>
          <Panel title={b.title} tone={b.importance >= 4 ? 'attn' : ''}>
            {#snippet right()}
              {#if asks(b)}<Badge tone="attn" title="this briefing asks you something">question</Badge>{:else if b.reply}<Badge tone="ok">answered</Badge>{/if}
              {#if b.status === 'superseded'}<Badge tone="mute" title="replaced by a newer report of the same thing">superseded</Badge>{/if}
              {#if runnable(b)}<Badge tone="ok" title="this briefing came from a schedule — reply to make it run">run</Badge>{/if}
              {#if b.status === 'new'}<Badge tone="accent">unread</Badge>{/if}
              <span class="sm mute">{b.agent} · {ago(b.created_at)}</span><Badge tone={b.importance >= 4 ? 'attn' : 'mute'}>P{b.importance}</Badge>
            {/snippet}
            <button type="button" class="preview" onclick={() => openRead(b)}>{b.body}</button>
            <div class="row end">
              <Button size="sm" variant="ghost" onclick={() => openRead(b)}><Icon name="edit" size={11} /> Read</Button>
              <Button size="sm" variant="ghost" onclick={() => saveToObsidian(b)}>Save to Obsidian</Button>
              {#if b.status !== 'dismissed'}<Button size="sm" variant="ghost" onclick={() => dismiss(b, 'dismissed')}>Dismiss</Button>
              {:else}<Button size="sm" variant="ghost" onclick={() => dismiss(b, 'delivered')}>Restore</Button>{/if}
            </div>
          </Panel>
        </div>
      {:else}
        <Empty>no briefings yet</Empty>
      {/each}
    </div>
    {/if}
  {:else if tab === 'cron'}
    <div class="bar"><span class="sm mute">Each firing starts a fresh session of the agent with the standing prompt, run on the fast routine model and silent unless it has news. Times use your timezone.</span><span class="grow"></span>
      <Button size="sm" loading={revRunning} onclick={runReview} title="Look through the jobs for near-duplicates to merge and ones that keep failing to rewrite"><Icon name="auto" size={11} /> Review jobs</Button>
      <Button size="sm" onclick={() => { nc = { id: 0, name: '', agent: 'Atlas', expr: '0 9 * * *', prompt: '', enabled: true, system: false }; cOpen = true; }}><Icon name="plus" size={11} /> New schedule</Button></div>
    {#if pendingProps.length}
      <Panel title="Suggestions" hint="The job review proposes changes to the schedules itself: near-duplicates that are really one check become one job, a job that keeps failing is rewritten from the evidence of its runs. Nothing changes until you apply it.">
        <div class="scroll">
          {#each pendingProps as p (p.id)}
            <div class="prop">
              <div class="row wrap gap-8">
                <Badge tone={p.kind === 'merge' ? 'accent' : 'mute'}>{p.kind}</Badge>
                <span class="hi">{p.title}</span>
                <Badge tone="ok" title={p.rationale}>{p.kind === 'merge' ? 'same check' : 'from its runs'}</Badge>
              </div>
              <div class="sm dim">{p.rationale}</div>
              {#if p.evidence}<div class="sm mute prop-evidence">{p.evidence}</div>{/if}
              <div class="sm">Proposed prompt: <Tip text={p.new_prompt} max={520} /></div>
              {#if p.new_expr}<div class="sm mute">schedule: <span class="nowrap">{p.new_expr}</span></div>{/if}
              <div class="row end">
                {#if p.names?.length}<span class="sm mute grow">{p.names.join(' · ')}</span>{/if}
                <Button size="sm" variant="primary" onclick={() => applyProposal(p)}><Icon name="check" size={11} /> Apply</Button>
                <Button size="sm" variant="ghost" onclick={() => dismissProposal(p)}>Dismiss</Button>
              </div>
            </div>
          {/each}
        </div>
      </Panel>
    {/if}
    {#if appliedProps.length}
      <Panel title="Recently applied" collapsible open={false}>
        <div class="scroll">
          {#each appliedProps as p (p.id)}
            <div class="row wrap gap-8 sm prop-done">
              <Badge tone={p.auto ? 'attn' : 'mute'} title={p.auto ? 'applied by the autonomy dial (Autonomy.JobsMode)' : 'applied by you'}>{p.auto ? 'auto' : 'applied'}</Badge>
              <span class="hi">{p.title}</span>
              <span class="sm dim grow">{p.rationale}</span>
              <Button size="sm" variant="ghost" onclick={() => undoProposal(p)}>Undo</Button>
            </div>
          {/each}
        </div>
      </Panel>
    {/if}
    <Panel flush grow>
      <div class="scroll">
        <table class="t">
          <thead><tr><th>Name</th><th>Cron</th><th>Prompt</th><th style="width:50px">Next</th><th style="width:44px">Last</th><th style="width:54px">On</th><th style="width:150px"></th></tr></thead>
          <tbody>
            {#each crons as c (c.id)}
              <tr class:off={!c.enabled}>
                <td class="hi">{#if c.system}<Badge tone="accent">built-in</Badge> {/if}{#if c.finished_at}<Badge tone="mute" title={'Finished: ' + (c.finished_note || '')}>finished</Badge> {/if}{c.name}{#if c.issues?.length} <Badge tone="attn" title={c.issues.join('\n')}>review</Badge>{/if}</td>
                <td class="mute nowrap">
                  {#if c.trigger?.tracker}
                    <span class="sm dim trig" title="fires on tracker events instead of a clock — made and managed through chat">fires on: {triggerLine(c.trigger)}</span>
                  {:else if c.once}<span class="sm dim trig" title="fires once, then finishes itself — made through chat">{c.finished_at ? 'once (fired)' : 'once, in ' + until(c.next_run)}</span>
                  {:else}{c.expr}{/if}
                </td>
                <td class="dim sm"><Tip text={c.prompt} max={280} /></td>
                <td class="mute sm">{c.enabled ? until(c.next_run) : '—'}</td>
                <td class="mute sm">{ago(c.last_run)}</td>
                <td><Switch bind:checked={c.enabled} onchange={() => toggleCron(c)} /></td>
                <td class="end nowrap">
                  <Button size="sm" variant="ghost" onclick={() => runCron(c)}><Icon name="play" size={10} /> Run</Button>
                  <Button size="sm" variant="ghost" onclick={() => { nc = structuredClone($state.snapshot(c)); cOpen = true; }}>Edit</Button>
                  {#if !c.system}<Button size="sm" variant="ghost" onclick={() => delCron(c)}><Icon name="trash" size={11} /></Button>{/if}
                </td>
              </tr>
            {/each}
          </tbody>
        </table>
      </div>
    </Panel>
  {:else if tab === 'heart'}
    <div class="body scroll">
      <div class="sm mute">One checklist, looked through every so often by the fast routine model — and silent unless an item needs you. Write what you want watched, one item per line ("new episode of X out?", "anything urgent in my mail?", "is the site back up?"). Each beat is told what you were already told, so the same news is not repeated.</div>
      <div class="row wrap gap-8" style="margin:8px 0">
        <Switch bind:checked={hb.enabled} label="heartbeat on" onchange={saveHb} />
        <span class="sm mute">every</span>
        <Select size="sm" value={String(hb.every_min)} options={[{ value: '15', label: '15 minutes' }, { value: '30', label: '30 minutes' }, { value: '60', label: 'hour' }, { value: '120', label: '2 hours' }, { value: '360', label: '6 hours' }]} onchange={(v) => { hb.every_min = Number(v); }} />
        {#if hb.next_run && hb.enabled}<span class="sm mute">next beat {until(hb.next_run)}</span>{/if}
      </div>
      <Textarea bind:value={hb.checklist} rows={9} mono={false} placeholder={'- Is there a new episode of Haunted Hotel S02 on the tracker?\n- Any unread mail that needs a reply today?\n- Is the delivery I am expecting out for delivery yet?'} />
      <div class="row end" style="margin-top:6px"><Button variant="ghost" onclick={beatNow}>Beat now</Button><Button variant="primary" onclick={saveHb}>Save</Button></div>
      <h4>Recent beats</h4>
      {#each hb.beats as b (b.id)}
        <div class="row wrap gap-8 sm"><Badge tone={b.silent ? 'mute' : b.status === 'done' ? 'accent' : 'err'}>{b.silent ? 'quiet' : b.status === 'done' ? 'told you' : b.status}</Badge><span class="mute">{ago(b.at)}</span>{#if !b.silent}<span class="grow">{b.result}</span>{/if}</div>
      {:else}<div class="sm mute">no beats yet</div>{/each}
    </div>
  {/if}
</div>


<Modal open={!!readB} title={readB?.title || ''} width={640} expandable onclose={() => (readB = null)}>
  {#if readB}
    <div class="sm mute">{readB.agent} · {stamp(readB.created_at)} · P{readB.importance}</div>
    <div class="pre">{readB.body}</div>
    {#if readB.reply}
      <h4>Your answer <span class="mute sm">{ago(readB.replied_at)}</span></h4>
      <div class="pre">{readB.reply}</div>
    {/if}
    {#if readB.questions?.length && !readB.reply}
      <h4>Questions</h4>
      <QuestionForm items={readB.questions} submitLabel="Send answer" onsubmit={(t) => sendReply(t)} />
    {/if}
    {#if runnable(readB)}
      <h4>Run it</h4>
      <div class="row wrap gap-8">
        <Button size="sm" variant="accent" loading={replying} onclick={() => sendReply('go')} title="Dispatch a run of this schedule's standing prompt with your reply">Go</Button>
        <Button size="sm" variant="ghost" onclick={() => dismiss(readB, 'dismissed')} title="Dismiss it — nothing runs">Skip</Button>
      </div>
    {/if}
    <h4>{readB.reply ? 'Add to your answer' : /\?/.test(readB.body) ? 'Answer' : 'Reply'}</h4>
    <Textarea bind:value={replyText} rows={3} mono={false} placeholder={readB.runnable ? `${readB.agent} runs the parent schedule with whatever you write here` : `${readB.agent} reads this, remembers what matters and acts on it`} />
  {/if}
  {#snippet footer()}
    <Button variant="ghost" onclick={() => saveToObsidian(readB)}>Save to Obsidian</Button>
    {#if readB?.status !== 'dismissed'}<Button variant="danger" onclick={() => dismiss(readB, 'dismissed')}>Dismiss</Button>{/if}
    <Button variant="accent" loading={replying} disabled={!replyText.trim()} onclick={() => sendReply()}>Send</Button>
    <Button variant="primary" onclick={() => (readB = null)}>Close</Button>
  {/snippet}
</Modal>

<Modal bind:open={cOpen} title={nc?.id ? 'Edit schedule' : 'New schedule'} width={620}>
  {#if nc}
    {#if nc.issues?.length}<div class="sm" role="alert">{nc.issues.join(' ')}</div>{/if}
    <Field label="Name"><Input bind:value={nc.name} /></Field>
    <div class="row wrap gap-12">
      <div class="grow"><Field label="Preset"><Select value="" options={presets} placeholder="pick a preset…" onchange={(v) => v && (nc.expr = v)} /></Field></div>
    </div>
    <Field label="Cron expression" hint="min hour day month weekday · also @daily, @hourly, @every 2h"><Input bind:value={nc.expr} mono /></Field>
    {#if cronPreview?.warning}<div class="sm" role="alert">{cronPreview.warning}</div>{/if}
    {#if cronPreview?.display?.length}<div class="sm mute">Next runs: {cronPreview.display.join(' · ')}</div>{/if}
    <Field label="Standing prompt" hint="Say what to do and when you want updates; the reply is delivered as a notification unless there is nothing new."><Textarea bind:value={nc.prompt} rows={6} mono={false} /></Field>
    <Switch bind:checked={nc.enabled} label="enabled" />
  {/if}
  {#snippet footer()}<Button variant="ghost" onclick={() => (cOpen = false)}>Cancel</Button><Button variant="primary" disabled={!nc?.name?.trim() || !nc?.prompt?.trim()} onclick={saveCron}>Save</Button>{/snippet}
</Modal>

<style>
  .pg { display: flex; flex-direction: column; gap: 6px; height: 100%; min-height: 0; }
  .ctl { display: flex; flex-wrap: wrap; align-items: center; gap: 8px 16px; flex: none;
    /* phone: one scrolling line instead of a tall wrapped block */ padding: 4px 8px; border: 1px solid var(--line); background: var(--bg-1); }
  .bar { display: flex; align-items: center; gap: 8px; flex: none; }
  .quiet-in { width: 108px; flex: none; }
  tr.off td { opacity: 0.45; }
  .trig { display: inline-block; max-width: 30rem; overflow: hidden; text-overflow: ellipsis; vertical-align: bottom; }
  .body { padding: 18px clamp(14px, 4vw, 56px); display: flex; flex-direction: column; gap: 10px; overflow: auto; min-height: 0; flex: 1; }
  .cards { display: grid; grid-template-columns: repeat(auto-fill, minmax(min(360px, 100%), 1fr)); gap: 8px; align-content: start; flex: 1; }
  /* unread gets its own colored cue independent of the importance badge; dismissed fades until "show dismissed" reveals it */
  .card.unread :global(.p) { border-left: 3px solid var(--accent); background: color-mix(in srgb, var(--accent-bg) 55%, var(--panel-bg)); }
  .card.gone { opacity: 0.5; }
  .preview { display: -webkit-box; -webkit-line-clamp: 4; -webkit-box-orient: vertical; overflow: hidden; width: 100%; text-align: left; background: none; border: 0; padding: 0; margin: 0; color: var(--fg-dim); white-space: pre-wrap; line-height: 1.45; cursor: pointer; }
  .preview:hover { color: var(--fg); }
  .bgh { padding: 6px 10px 2px; font-size: 10px; text-transform: uppercase; letter-spacing: 0.12em; color: var(--fg-mute); border-top: 1px solid var(--line-2); }
  .bgh:first-child { border-top: 0; }
  .brow { display: flex; align-items: center; gap: 10px; width: 100%; padding: 5px 10px; background: none; border: 0; border-bottom: 1px solid var(--line-2); text-align: left; color: var(--fg-dim); }
  .brow:hover { background: var(--bg-2); }
  .brow.unread .hi { color: var(--accent); }
  .brow.gone { opacity: 0.5; }
  .prop { display: flex; flex-direction: column; gap: 4px; padding: 7px 9px; border-bottom: 1px solid var(--line-2); }
  .prop:last-child { border-bottom: 0; }
  .prop-evidence { white-space: pre-wrap; overflow-wrap: anywhere; max-height: 120px; overflow: auto; padding: 5px 7px; background: var(--bg-2); border: 1px solid var(--line-2); }
  .prop-done { padding: 5px 9px; border-bottom: 1px solid var(--line-2); }
  .prop-done:last-child { border-bottom: 0; }
  .pre-full { white-space: pre-wrap; overflow-wrap: anywhere; max-height: 55vh; overflow: auto; margin: 0; padding: 8px; background: var(--bg-2); border: 1px solid var(--line-2); color: var(--fg); font: inherit; line-height: 1.45; }
  @media (max-width: 820px) { .ctl { flex-wrap: nowrap; overflow-x: auto; scrollbar-width: none; white-space: nowrap; } .ctl::-webkit-scrollbar { display: none; } }
</style>
