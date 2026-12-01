<script>
  import { untrack } from 'svelte';
  import { S, call, listen, toast, confirmBox, ago } from '../lib/store.svelte.js';
  import Panel from '../lib/ui/Panel.svelte';
  import Button from '../lib/ui/Button.svelte';
  import Input from '../lib/ui/Input.svelte';
  import Select from '../lib/ui/Select.svelte';
  import Checkbox from '../lib/ui/Checkbox.svelte';
  import Led from '../lib/ui/Led.svelte';
  import Modal from '../lib/ui/Modal.svelte';
  import Field from '../lib/ui/Field.svelte';
  import Textarea from '../lib/ui/Textarea.svelte';
  import Tags from '../lib/ui/Tags.svelte';
  import Empty from '../lib/ui/Empty.svelte';
  import Icon from '../lib/ui/Icon.svelte';
  import Segmented from '../lib/ui/Segmented.svelte';
  import MemoryGraph from '../lib/MemoryGraph.svelte';
  import MemoryGraph3D from '../lib/MemoryGraph3D.svelte';
  import { nearEnd } from '../lib/nearend.js';
  import { labelOf } from '../lib/memory/labels.js';
  import BankPanel from '../lib/memory/BankPanel.svelte';
  import FactRow from '../lib/memory/FactRow.svelte';
  import FactEditModal from '../lib/memory/FactEditModal.svelte';
  import ReviewModal from '../lib/memory/ReviewModal.svelte';
  import ResearchModal from '../lib/memory/ResearchModal.svelte';
  import LearnModal from '../lib/memory/LearnModal.svelte';
  import ModelsModal from '../lib/memory/ModelsModal.svelte';
  import CoreMemoryModal from '../lib/memory/CoreMemoryModal.svelte';
  import TimeModal from '../lib/memory/TimeModal.svelte';
  import HealthModal from '../lib/memory/HealthModal.svelte';
  import ActivityModal from '../lib/memory/ActivityModal.svelte';
  import MergeModal from '../lib/memory/MergeModal.svelte';
  import SplitModal from '../lib/memory/SplitModal.svelte';

  let banks = $state([]);
  let facts = $state([]);
  let stats = $state(null);
  let bank = $state(untrack(() => { const b = S.memoryBank || 0; S.memoryBank = 0; return b; })); // 0 = all
  let q = $state('');
  let history = $state(false);
  let kind = $state(''); // '' | fact | conclusion
  let view = $state('list'); // list | graph | graph3d
  let searching = $state(false);
  let busy = $state('');
  let addOpen = $state(false);
  let add = $state({ bank: 'user', text: '', tags: [] });
  let bankOpen = $state(false);
  let nb = $state({ kind: 'project', name: '', description: '' });
  let ops = $state([]); // merges and splits that can still be undone
  let importer = $state();
  let review = $state(null); // contradictions / stale conclusions / prune candidates, loaded on demand
  let reviewOpen = $state(false);
  async function loadReview() { review = await call('memory.review', {}, { quiet: true }); }
  $effect(() => { loadReview(); return listen('memory.update', loadReview); });
  const reviewCount = $derived(review ? review.contradictions.length + review.stale_conclusions.length + review.prune_candidates.length + review.open.length + review.unverified.length + (review.proposed?.length || 0) : 0);
  let timeOpen = $state(false);
  let healthOpen = $state(false);
  let activityOpen = $state(false);
  let act = $state({ status: { step: '', last_at: 0, next_at: 0 }, events: [] });
  async function loadActivity() { const r = await call('memory.status', {}, { quiet: true }); if (r) act = r; }
  $effect(() => { loadActivity(); const off1 = listen('memory.step', (p) => { act.status.step = p?.step || ''; if (!p?.step) loadActivity(); }); const off2 = listen('log', loadActivity); return () => { off1(); off2(); }; });
  let health = $state([]);
  async function loadHealth() { health = (await call('memory.health', {})) || []; }
  $effect(() => { bank; loadHealth(); });
  let sweepPlan = $state(null);

  async function loadBanks() {
    banks = (await call('memory.banks', {}, { quiet: true })) || [];
    stats = await call('memory.stats', {}, { quiet: true });
    ops = (await call('memory.ops', {}, { quiet: true })) || [];
  }
  const PAGE = 100;
  let hasMore = $state(false);
  // the list loads a page at a time and fetches the next one as you scroll; a refresh keeps as many rows as are showing
  async function loadMore() {
    if (!hasMore || searching) return;
    const r = (await call('memory.facts', { bank_id: bank, kind, history, limit: PAGE, offset: facts.length }, { quiet: true })) || [];
    const have = new Set(facts.map((f) => f.id));
    facts = [...facts, ...r.filter((f) => !have.has(f.id))];
    hasMore = r.length === PAGE;
  }
  async function loadFacts() {
    searching = !!q.trim();
    if (q.trim()) {
      const specs = bank ? [labelOf(banks, bank)] : [];
      facts = ((await call('memory.find', { query: q.trim(), banks: specs, k: 30, history })) || []).filter((f) => !kind || f.kind === kind);
    } else {
      const want = Math.max(PAGE, facts.length);
      facts = (await call('memory.facts', { bank_id: bank, kind, history, limit: want })) || [];
      hasMore = facts.length >= want;
    }
  }
  $effect(() => { bank; history; kind; untrack(() => { facts = []; loadFacts(); }); }); // typing in the search box must not fire a search per keystroke
  $effect(() => { loadBanks(); return listen('memory.update', () => { loadBanks(); loadFacts(); }); });
  // a search-palette link sets S.selectedFact before navigating here
  $effect(() => { if (S.selectedFact != null) { const id = S.selectedFact; S.selectedFact = null; untrack(() => openId(id)); } });

  const bankOpts = $derived(banks.map((b) => ({ value: b.kind === 'user' ? 'user' : `${b.kind}:${b.name}`, label: b.kind === 'user' ? 'user' : `${b.kind}:${b.name}` })));

  async function run(name, method, params = {}, msg) {
    busy = name;
    const r = await call(method, params);
    busy = '';
    if (r !== undefined) { toast(typeof msg === 'function' ? msg(r) : msg); loadBanks(); loadFacts(); }
  }
  async function delFact(f, e) {
    e?.stopPropagation();
    if (await confirmBox({ title: 'Forget fact', text: f.text, ok: 'Forget', danger: true })) { await call('memory.fact_delete', { id: f.id }); loadFacts(); loadBanks(); }
  }
  async function togglePin(f, e) {
    e?.stopPropagation();
    if (await call('memory.fact_pin', { id: f.id, pinned: !f.pinned })) { f.pinned = !f.pinned; loadFacts(); }
  }
  async function splitFact(f, e) {
    e?.stopPropagation();
    const r = await call('memory.fact_split', { id: f.id });
    if (r) { toast(`Split into ${r.length} facts`); loadFacts(); }
  }
  async function addFact() {
    const r = await call('memory.store', add);
    if (r) { toast(r.duplicate ? 'Already known — reinforced' : r.superseded?.length ? 'Stored; older fact retired' : 'Stored'); addOpen = false; add.text = ''; add.tags = []; loadFacts(); loadBanks(); }
  }
  async function createBank() {
    if (await call('memory.bank_save', nb)) { bankOpen = false; nb.name = ''; nb.description = ''; loadBanks(); }
  }
  async function delBank(b) {
    if (await confirmBox({ title: 'Delete bank', text: `Delete ${b.kind}:${b.name} with all ${b.facts} facts?`, ok: 'Delete', danger: true })) { await call('memory.bank_delete', { id: b.id }); if (bank === b.id) bank = 0; loadBanks(); }
  }
  async function undoOp() {
    if (!ops.length) return;
    const r = await call('memory.undo', { id: ops[0].id });
    if (r) { toast(`Undone: ${r}`); bank = 0; loadBanks(); loadFacts(); }
  }
  async function doExport() {
    const d = await call('memory.export', { bank_ids: bank ? [bank] : [] });
    if (!d) return;
    const url = URL.createObjectURL(new Blob([JSON.stringify(d, null, 1)], { type: 'application/json' }));
    const name = bank ? labelOf(banks, bank).replace(/[^\w.-]+/g, '_') : 'all';
    Object.assign(document.createElement('a'), { href: url, download: `atlas-memory-${name}-${new Date().toISOString().slice(0, 10)}.json` }).click();
    setTimeout(() => URL.revokeObjectURL(url), 1000);
    toast(`${d.facts.length} facts in ${d.banks.length} banks exported`);
  }
  async function doImport(e) {
    const f = e.target.files?.[0];
    e.target.value = '';
    if (!f) return;
    let dump;
    try { dump = JSON.parse(await f.text()); } catch { toast('That is not a JSON file', 'warn'); return; }
    if (!(await confirmBox({ title: 'Import memory', text: `Add the facts, banks and links of “${f.name}” to this memory?\nFacts that are already known are skipped.`, ok: 'Import' }))) return;
    const r = await call('memory.import', { dump });
    if (r) { toast(`${r.facts} facts imported (${r.skipped} already known), ${r.links} links`); loadBanks(); loadFacts(); }
  }
  // when a pass changed nothing, say why per bank (a click that shows nothing looks broken)
  function skipNote(rs, verb) {
    if (!rs.length) return `Nothing to ${verb}: no bank has any facts yet`;
    const l = rs.slice(0, 4).map((r) => `${r.bank}: ${r.skipped || `looked at ${r.considered} facts, nothing new to conclude`}`).join(' · ');
    return `Nothing to ${verb} — ${l}${rs.length > 4 ? ` · +${rs.length - 4} more` : ''}`;
  }
  async function reflect() {
    busy = 'reflect';
    const rs = await call('memory.reflect', { bank_id: bank });
    busy = '';
    if (!rs) return;
    const t = rs.reduce((a, r) => ({ n: a.n + r.added, s: a.s + r.strengthened, r: a.r + r.revised + r.retired }), { n: 0, s: 0, r: 0 });
    if (t.n + t.s + t.r) toast(`${t.n} new conclusions, ${t.s} strengthened, ${t.r} revised or retired`);
    else toast(skipNote(rs, 'reflect on'));
    loadBanks(); loadFacts();
  }
  async function analyze() {
    busy = 'analyze';
    const rs = await call('memory.analyze', { bank_id: bank });
    busy = '';
    if (!rs) return;
    const t = rs.reduce((a, r) => ({ i: a.i + r.insights, s: a.s + r.strengthened + r.revised, c: a.c + r.contradictions, d: a.d + r.duplicates }), { i: 0, s: 0, c: 0, d: 0 });
    if (t.i + t.s + t.c + t.d) toast(`${t.i} new insights, ${t.s} updated, ${t.c} contradictions flagged, ${t.d} duplicates retired`);
    else toast(skipNote(rs, 'analyse') + ' — “Analyze across banks” reads the small banks together.');
    loadBanks(); loadFacts(); loadHealth();
  }
  // deep analysis over several banks read together — for banks that are too small to be analysed alone
  async function analyzePooled() {
    busy = 'pool';
    const r = await call('memory.analyze_pooled', { bank_ids: [] });
    busy = '';
    if (!r) return;
    if (r.skipped) toast(`Nothing to analyse across banks: ${r.skipped}`);
    else toast(`${r.insights} new insights, ${r.strengthened + r.revised} updated, ${r.contradictions} contradictions flagged (read ${r.considered} facts from ${r.bank})`);
    loadBanks(); loadFacts(); loadHealth(); loadReview();
  }
  // look-alike facts across the whole memory: the first click only lists what would be merged, the second merges (undo is in the operations log)
  async function sweep(dry) {
    busy = 'sweep';
    const r = await call('memory.sweep', { dry });
    busy = '';
    if (!r) return;
    if (r.skipped) { sweepPlan = null; return toast(`Nothing to sweep: ${r.skipped}`); }
    if (dry) {
      sweepPlan = r.items?.length ? r : null;
      return toast(r.items?.length ? `${r.items.length} duplicate${r.items.length === 1 ? '' : 's'} found among ${r.pairs} look-alike pairs` : `${r.pairs} look-alike pairs judged — none is a true duplicate`);
    }
    sweepPlan = null;
    toast(`${r.merged} duplicate${r.merged === 1 ? '' : 's'} merged${r.left ? `, ${r.left} more pairs waiting` : ''}`);
    loadBanks(); loadFacts(); loadHealth();
  }
  async function synthesize() {
    busy = 'synth';
    const rs = await call('memory.synthesize', { level: 0 });
    busy = '';
    if (!rs) return;
    const n = rs.reduce((a, r) => a + r.new + r.updated + r.retired, 0);
    toast(n ? rs.map((r) => `L${r.level}: ${r.new} new, ${r.updated} updated, ${r.retired} retired`).join(' · ') : (rs.find((r) => r.skipped)?.skipped ? `Nothing to synthesise: ${rs.find((r) => r.skipped).skipped}` : 'Nothing new found'));
    loadBanks(); loadFacts(); loadHealth();
  }
  async function extractEntities() {
    busy = 'entities';
    const rs = await call('memory.entities_extract', { bank_id: bank });
    busy = '';
    if (!rs) return;
    const t = rs.reduce((a, r) => ({ e: a.e + r.entities, r: a.r + r.relations, m: a.m + (r.merged || 0) }), { e: 0, r: 0, m: 0 });
    toast(t.e + t.r + t.m ? `${t.e} entities, ${t.r} relations${t.m ? `, ${t.m} duplicates merged` : ''}` : (rs[0]?.skipped ? `Nothing to extract: ${rs[0].skipped}` : 'Nothing new to extract'));
  }
  async function dedupeFacts() {
    busy = 'dedupe';
    const r = await call('memory.fact_dedupe', { bank: labelOf(banks, bank) });
    busy = '';
    if (r) toast(r.merged ? `Checked ${r.checked}, merged ${r.merged} near-duplicate(s)` : `Checked ${r.checked}, no duplicates found`);
    loadFacts(); loadBanks();
  }

  // ── the fact editor and the dialogs reached from the bar and the bank panel ──
  let editor, researchDlg, learnDlg, modelsDlg, coreDlg, mergeDlg, splitDlg;
  async function openId(id) { const f = await call('memory.fact', { id }); if (f) editor.open(f); }
  function openFromReview(f) { reviewOpen = false; editor.open(f, true); }
  function research(t = {}) { editor.close(); researchDlg.open(t); }
</script>

<div class="pg">
  <div class="bar">
    <div class="srch"><Input bind:value={q} size="sm" placeholder="search memory (semantic)…" onenter={loadFacts} /></div>
    <Button size="sm" onclick={loadFacts}>Search</Button>
    {#if q}<Button size="sm" variant="ghost" onclick={() => { q = ''; loadFacts(); }}>Clear</Button>{/if}
    <Checkbox bind:checked={history} label="history" onchange={loadFacts} />
    <Segmented size="sm" bind:value={view} options={[{ value: 'list', label: 'list' }, { value: 'graph', label: 'graph' }, { value: 'graph3d', label: '3D' }]} />
    <Segmented size="sm" bind:value={kind} options={[{ value: '', label: 'all' }, { value: 'fact', label: 'facts' }, { value: 'conclusion', label: 'conclusions' }]} />
    <span class="grow"></span>
    <Button size="sm" variant="ghost" title="What memory believed on a given date, and what changed day by day" onclick={() => { timeOpen = true; }}>Time</Button>
    <Button size="sm" variant="ghost" title="How each memory job is doing and how healthy each bank is" onclick={() => { healthOpen = true; loadActivity(); loadHealth(); }}>Health</Button>
    <button type="button" class="act" title="What memory maintenance is doing — click for the activity log" onclick={() => { activityOpen = true; loadActivity(); }}><Led state={act.status.step ? 'ok' : 'off'} size={7} /> {act.status.step ? act.status.step + '…' : act.status.last_at ? 'idle · last pass ' + ago(new Date(act.status.last_at * 1000).toISOString()) : 'idle'}</button>
    {#if stats}<span class="sm dim nowrap"><Led state={stats.embedding ? 'ok' : 'off'} size={7} /> embeddings {stats.embedding ? 'on' : 'off'} · {stats.facts} facts · {stats.raw} raw</span>{/if}
    <input bind:this={importer} type="file" accept="application/json,.json" hidden onchange={doImport} />
    <Button size="sm" variant="ghost" title="The few lasting things every agent always knows about you: who you are, how you like things done, what you are on now" onclick={() => coreDlg.open()}>Core memory</Button>
    <Button size="sm" variant={reviewCount ? 'accent' : 'ghost'} title="Contradictions, stale conclusions and facts about to be auto-archived" onclick={() => (reviewOpen = true)}><Icon name="warn" size={11} /> Review{#if reviewCount} · {reviewCount}{/if}</Button>
    <Button size="sm" variant="ghost" title="Send an agent to check something on the web and add what it finds" onclick={() => research()}>Research…</Button>
    <Button size="sm" variant="ghost" title="Teach memory from a document: a chat export (Telegram, WhatsApp), notes, an article, a PDF…" onclick={() => learnDlg.open()}>Learn from document</Button>
    <Button size="sm" variant="ghost" title="Standing questions whose answers memory keeps up to date; agents read them first" onclick={() => modelsDlg.open()}>Models</Button>
    <Button size="sm" variant="ghost" title="Download {bank ? 'this bank' : 'all memory'} as JSON" onclick={doExport}><Icon name="dl" size={11} /> Export</Button>
    <Button size="sm" variant="ghost" title="Add a memory export (JSON) to this memory" onclick={() => importer.click()}>Import</Button>
    <Button size="sm" onclick={() => (addOpen = true)}><Icon name="plus" size={11} /> Fact</Button>
  </div>
  <div class="body">
    <Panel title="Banks" flush>
      <BankPanel {banks} bind:bank {ops} {health} onnewbank={() => (bankOpen = true)} onundo={undoOp} onresearch={research} onmerge={() => mergeDlg.open()} onsplit={() => splitDlg.open()} ondelete={delBank} />
    </Panel>
    <Panel title={searching ? `Results for “${q}”` : bank ? labelOf(banks, bank) : 'All facts'} flush grow>
      {#snippet right()}
        <Button size="sm" variant="ghost" loading={busy === 'reflect'} title="Draw conclusions from facts that agree with each other{bank ? ' in this bank' : ''}" onclick={reflect}>Reflect</Button>
        <Button size="sm" variant="ghost" loading={busy === 'analyze'} title="Deep analysis: patterns, hypotheses, trends, contradictions, duplicates and a profile card{bank ? ' for this bank' : ''}" onclick={analyze}>Analyze</Button>
        <Button size="sm" variant="ghost" loading={busy === 'sweep'} title="Find facts that say the same thing in different words, anywhere in memory. Lists what it would merge first; nothing changes until you confirm" onclick={() => sweep(true)}>Find duplicates</Button>
        <Button size="sm" variant="ghost" loading={busy === 'pool'} title="Read the user bank and every project and domain bank together: patterns, questions and contradictions that span banks — and the way to analyse banks that have too few facts to be analysed alone" onclick={analyzePooled}>Analyze across banks</Button>
        <Button size="sm" variant="ghost" loading={busy === 'synth'} title="Higher levels of thinking across all banks: level 2 syntheses (themes, causes, implications, tensions), then level 3 principles" onclick={synthesize}>Synthesize</Button>
        <Button size="sm" variant="ghost" loading={busy === 'entities'} title="Pull named entities (people, products, places…) and their relations out of facts{bank ? ' in this bank' : ''}" onclick={extractEntities}>Extract entities</Button>
        <Button size="sm" variant="ghost" loading={busy === 'process'} onclick={() => run('process', 'memory.process', {}, (n) => `${n} facts distilled from raw`)}>Digest raw</Button>
        <Button size="sm" variant="ghost" loading={busy === 'reindex'} onclick={() => run('reindex', 'memory.reindex', {}, (n) => `${n} facts re-embedded`)}>Re-embed</Button>
        <Button size="sm" variant="ghost" loading={busy === 'prune'} onclick={() => run('prune', 'memory.prune', {}, (r) => `archived ${r.archived}, purged ${r.purged}`)}>Prune</Button>
        {#if bank}<Button size="sm" variant="ghost" loading={busy === 'dedupe'} title="Find and merge near-duplicate facts in this bank" onclick={dedupeFacts}>Dedupe</Button>{/if}
      {/snippet}
      {#if sweepPlan}
        <div class="sweep">
          <b>{sweepPlan.items.length} duplicate{sweepPlan.items.length === 1 ? '' : 's'} to merge</b> — the weaker fact is retired, the kept one stays; every merge can be undone.
          {#each sweepPlan.items as it (it.drop)}
            <div class="swrow"><span class="keep">keep</span> {it.keep_text}<br /><span class="drop">retire</span> {it.drop_text}</div>
          {/each}
          <Button size="sm" loading={busy === 'sweep'} onclick={() => sweep(false)}>Merge these</Button>
          <Button size="sm" variant="ghost" onclick={() => (sweepPlan = null)}>Dismiss</Button>
        </div>
      {/if}
      {#if view === 'graph3d'}
        <div class="gbody"><MemoryGraph3D {bank} {history} onopen={openId} /></div>
      {:else if view === 'graph'}
        <div class="gbody"><MemoryGraph {bank} {history} onopen={openId} onresearch={research} /></div>
      {:else}
      <div class="scroll" use:nearEnd={loadMore}>
        <table class="t">
          <thead><tr><th style="width:52px">Rank</th><th>Fact</th>{#if !bank || searching}<th>Bank</th>{/if}<th>Tags</th><th style="width:34px" title="linked facts">Links</th><th style="width:34px">Hits</th><th style="width:44px">Age</th><th style="width:52px"></th></tr></thead>
          <tbody>
            {#each facts as f (f.id)}
              <FactRow {f} showbank={!bank || searching} onopen={(f) => editor.open(f)} onpin={togglePin} onsplit={splitFact} ondelete={delFact} />
            {:else}
              <tr><td colspan="8"><Empty>{searching ? 'nothing relevant found' : 'no facts yet — talk to Atlas, memory fills itself'}</Empty></td></tr>
            {/each}
          </tbody>
        </table>
      </div>
      {/if}
    </Panel>
  </div>
</div>

<FactEditModal bind:this={editor} {banks} onfacts={loadFacts} onbanks={loadBanks} onreview={loadReview} onresearch={research} onback={() => (reviewOpen = true)} onopenid={openId} />
<ReviewModal bind:open={reviewOpen} {review} onreview={loadReview} onfacts={loadFacts} onopen={openFromReview} />
<ResearchModal bind:this={researchDlg} />
<LearnModal bind:this={learnDlg} />
<ModelsModal bind:this={modelsDlg} {banks} />
<CoreMemoryModal bind:this={coreDlg} />
<TimeModal bind:open={timeOpen} {banks} {bank} onopenfact={(f) => editor.open(f)} onopenid={openId} />
<HealthModal bind:open={healthOpen} {health} {act} />
<ActivityModal bind:open={activityOpen} {act} />
<MergeModal bind:this={mergeDlg} {banks} bind:bank ondone={() => { loadBanks(); loadFacts(); }} />
<SplitModal bind:this={splitDlg} {banks} {bank} ondone={() => { loadBanks(); loadFacts(); }} />

<Modal bind:open={addOpen} title="Add fact" width={560}>
  <Field label="Bank" hint="pick one or type project:<name> / domain:<name>"><Select bind:value={add.bank} options={bankOpts} searchable /></Field>
  <Field label="Fact" hint="one self-contained sentence"><Textarea bind:value={add.text} rows={3} mono={false} /></Field>
  <Field label="Tags"><Tags bind:value={add.tags} /></Field>
  {#snippet footer()}<Button variant="ghost" onclick={() => (addOpen = false)}>Cancel</Button><Button variant="primary" disabled={!add.text.trim()} onclick={addFact}>Store</Button>{/snippet}
</Modal>

<Modal bind:open={bankOpen} title="New memory bank" width={480}>
  <Field label="Kind"><Select bind:value={nb.kind} options={['project', 'domain']} /></Field>
  <Field label="Name"><Input bind:value={nb.name} placeholder={nb.kind === 'project' ? 'Price check November' : 'Cooking'} /></Field>
  <Field label="Description"><Input bind:value={nb.description} /></Field>
  {#snippet footer()}<Button variant="ghost" onclick={() => (bankOpen = false)}>Cancel</Button><Button variant="primary" disabled={!nb.name.trim()} onclick={createBank}>Create</Button>{/snippet}
</Modal>

<style>
  .sweep { padding: 10px 14px; border-bottom: 1px solid var(--line); font-size: 12.5px; display: grid; gap: 6px; }
  .swrow { padding-left: 8px; border-left: 2px solid var(--line); color: var(--fg-dim, var(--fg)); }
  .swrow .keep, .swrow .drop { font-size: 11px; text-transform: uppercase; letter-spacing: .04em; margin-right: 4px; }
  .swrow .keep { color: var(--ok, #4a9); }
  .pg { display: flex; flex-direction: column; gap: 6px; height: 100%; min-height: 0; }
  .bar { display: flex; flex-wrap: wrap; row-gap: 6px; align-items: center; gap: 8px; flex: none; }
  .srch { width: 320px; }
  @media (max-width: 820px) { .srch { width: 100%; } .body { grid-template-columns: minmax(0, 1fr); grid-template-rows: auto minmax(0, 1fr); } }
  .body { flex: 1; display: grid; grid-template-columns: 190px minmax(0, 1fr); gap: 6px; min-height: 0; }
  .gbody { flex: 1; min-height: 0; display: flex; padding: 6px; }
  .act { background: none; border: 0; color: var(--fg-dim); font: inherit; font-size: 11px; cursor: pointer; display: inline-flex; align-items: center; gap: 5px; }
  .act:hover { color: var(--fg); }
</style>
