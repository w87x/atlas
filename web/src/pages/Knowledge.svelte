<script>
  // Knowledge base: pages distilled by the model from your memory banks, kept in folders. A page records
  // the facts it was built from; the moment one of them is retired, corrected or lapses, the page is stale
  // — dimmed here, never served as current, and rebuilt promptly by the auto-regeneration pass. A smart
  // folder carries a query of its own: the expand pass reads memory and proposes the pages that fit.
  import { untrack } from 'svelte';
  import { S, call, listen, toast, confirmBox, ago, loadSetting, saveSetting } from '../lib/store.svelte.js';
  import RichMessage from '../lib/rich/RichMessage.svelte';
  import Panel from '../lib/ui/Panel.svelte';
  import Button from '../lib/ui/Button.svelte';
  import Input from '../lib/ui/Input.svelte';
  import Switch from '../lib/ui/Switch.svelte';
  import Badge from '../lib/ui/Badge.svelte';
  import Led from '../lib/ui/Led.svelte';
  import Modal from '../lib/ui/Modal.svelte';
  import Field from '../lib/ui/Field.svelte';
  import Textarea from '../lib/ui/Textarea.svelte';
  import NumberInput from '../lib/ui/NumberInput.svelte';
  import Empty from '../lib/ui/Empty.svelte';
  import Icon from '../lib/ui/Icon.svelte';

  let folders = $state([]);
  let pages = $state([]);
  let sel = $state(0);
  let page = $state(null);
  let open = $state({}); // folder ids the tree has expanded

  async function loadTree() {
    const t = await call('kb.list', {}, { quiet: true });
    if (t) { folders = t.folders || []; pages = t.pages || []; }
  }
  async function loadPage() {
    page = sel ? (await call('kb.get', { id: sel }, { quiet: true })) || null : null;
  }
  $effect(() => { loadTree(); });
  $effect(() => { sel; untrack(loadPage); });
  // a search-palette link sets S.selectedKbPage before navigating here
  $effect(() => { if (S.selectedKbPage) { sel = S.selectedKbPage; S.selectedKbPage = null; } });
  $effect(() => listen('kb.update', () => { loadTree(); untrack(loadPage); }));

  const kids = (pid) => folders.filter((f) => (f.parent_id ?? 0) === pid);
  const pagesIn = (fid) => pages.filter((p) => (p.folder_id ?? 0) === fid);
  const folderName = (fid) => folders.find((f) => f.id === fid)?.name || '';
  const tone = (s) => ({ ready: 'ok', generating: 'standby', error: 'error', empty: 'off' })[s || 'empty'] || 'off';

  // ── page editing ──
  let pOpen = $state(false);
  let ep = $state(null);
  function newPage(fid = 0) { ep = { id: 0, folder: fid ? folderName(fid) : '', title: '', query: '', auto: true, body: '' }; pOpen = true; }
  function editPage() { ep = { ...$state.snapshot(page), folder: page.folder_id ? folderName(page.folder_id) : '', body: page.body || '' }; pOpen = true; }
  async function savePage() {
    const isNew = !ep.id;
    const id = await call('kb.save', {
      id: ep.id, title: ep.title, query: ep.query, folder: ep.folder || '', auto: ep.auto,
      body: isNew ? undefined : ep.body,
    });
    if (!id) return;
    pOpen = false;
    sel = id;
    if (isNew) {
      if (ep.query.trim()) { await call('kb.refresh', { id }); toast('Building from memory…'); }
      loadTree();
    } else { loadTree(); loadPage(); }
  }
  async function regenerate() {
    if (await call('kb.refresh', { id: page.id })) { toast('Rebuilding from memory…'); loadTree(); loadPage(); }
  }

  // ── folder editing ──
  let fOpen = $state(false);
  let ef = $state(null);
  function newFolder(pid = 0) { ef = { id: 0, parent_id: pid, name: '', query: '', smart: false, max_pages: 6, refresh_every_h: 0 }; fOpen = true; }
  function editFolder(f) { ef = { ...f, parent_id: f.parent_id ?? 0 }; fOpen = true; }
  async function saveFolder() {
    const id = await call('kb.folder_save', { ...$state.snapshot(ef), parent_id: ef.parent_id || null });
    if (!id) return;
    fOpen = false;
    loadTree();
  }
  async function delFolder(f) {
    if (await confirmBox({ title: 'Delete folder', text: `Delete “${f.name}” with all pages and subfolders inside?`, ok: 'Delete', danger: true })) { await call('kb.folder_delete', { id: f.id }); loadTree(); }
  }
  async function expandFolder(f) {
    if (await call('kb.folder_expand', { id: f.id, generate: true })) toast('Smart folder is working…');
  }

  // ── auto-regeneration settings (settings key "kb") ──
  let cfg = $state({ enabled: true, regen_every_h: 24, min_changes: 3, smart_expand: true, model: '' });
  let cfgOpen = $state(false);
  $effect(() => { untrack(() => loadSetting('kb', cfg).then((c) => (cfg = c))); });
  async function saveCfg() { await saveSetting('kb', cfg, 'Knowledge base settings saved'); }
</script>

{#snippet branch(pid, depth)}
  {#each kids(pid) as f (f.id)}
    <div class="fr" style="padding-left:{6 + depth * 14}px">
      <button type="button" class="fh" onclick={() => (open[f.id] = !open[f.id])}>
        <span class="car">{open[f.id] === false ? '▸' : '▾'}</span><span class="fn ellipsis">{f.name}</span>
        {#if f.smart}<Badge tone="accent" title="smart folder: it proposes its own pages from memory">smart</Badge>{/if}
      </button>
      <span class="acts">
        <button type="button" class="ibtn sm" title="new subfolder" onclick={() => newFolder(f.id)}><Icon name="plus" size={11} /></button>
        {#if f.smart}<button type="button" class="ibtn sm" title="let the folder propose pages now" onclick={() => expandFolder(f)}><Icon name="refresh" size={11} /></button>{/if}
        <button type="button" class="ibtn sm" title="edit folder" onclick={() => editFolder(f)}><Icon name="edit" size={11} /></button>
        <button type="button" class="ibtn sm" title="delete folder" onclick={() => delFolder(f)}><Icon name="trash" size={11} /></button>
      </span>
    </div>
    {#if open[f.id] !== false}
      {@render branch(f.id, depth + 1)}
      {#each pagesIn(f.id) as p (p.id)}{@render prow(p, depth + 1)}{/each}
    {/if}
  {/each}
{/snippet}

{#snippet prow(p, depth)}
  <button type="button" class="pr" class:on={sel === p.id} style="padding-left:{22 + depth * 14}px" onclick={() => (sel = p.id)}>
    <Led state={p.status === 'generating' ? 'standby' : tone(p.status)} pulse={p.status === 'generating'} size={7} />
    <span class="ellipsis">{p.title}</span>
    {#if p.stale}<Badge tone={p.dropped?.length ? 'warn' : 'mute'} title="A fact this page was written from has since been retired, corrected or lapsed. It is rebuilt automatically; Regenerate to do it now.">{p.dropped?.length ? 'stale' : 'expired'}</Badge>{/if}
  </button>
{/snippet}

<div class="pg">
  <div class="bar">
    <span class="sm mute">Pages are distilled from your memory banks; memory stays the source of truth — stale pages rebuild, they are never authoring surfaces.</span>
    <span class="grow"></span>
    <Button size="sm" variant="ghost" onclick={() => (cfgOpen = true)}>Auto-rebuild</Button>
    <Button size="sm" variant="ghost" onclick={() => newFolder(0)}><Icon name="plus" size={11} /> Folder</Button>
    <Button size="sm" variant="primary" onclick={() => newPage(0)}><Icon name="plus" size={11} /> Page</Button>
  </div>

  <div class="body">
    <Panel title="Pages" flush>
      <div class="tree scroll">
        {@render branch(0, 0)}
        {#each pagesIn(0) as p (p.id)}{@render prow(p, 0)}{/each}
        {#if !folders.length && !pages.length}<Empty>no pages yet</Empty>{/if}
      </div>
    </Panel>

    <Panel title={page ? page.title : 'Page'} grow>
      {#snippet right()}
        {#if page}
          <span class="sm mute">{page.generated_at ? 'built ' + ago(page.generated_at) + ' ago · ' + page.sources.length + ' facts' : 'not built yet'}</span>
          <Button size="sm" variant="primary" loading={page.status === 'generating'} onclick={regenerate}><Icon name="refresh" size={11} /> {page.generated_at ? 'Regenerate' : 'Generate'}</Button>
          <Button size="sm" variant="ghost" onclick={editPage}>Edit</Button>
        {/if}
      {/snippet}
      {#if !page}
        <Empty>select a page or create one</Empty>
      {:else}
        {#if page.query}<div class="q"><span class="mute">query</span> {page.query}</div>{/if}
        {#if page.stale}
          <div class="sm warn pre">⚠ Out of date: {page.dropped?.length ? 'facts it rests on were retired or are stale (#' + page.dropped.join(', #') + ')' : page.valid_until ? 'a volatile fact it contains lapsed on ' + String(page.valid_until).slice(0, 10) : 'facts it rests on changed'}. It rebuilds automatically; Regenerate to do it now.</div>
        {/if}
        {#if page.status === 'error'}<div class="err sm pre">{page.error}</div>{/if}
        {#if page.status === 'generating'}<div class="sm dim row gap-4"><Led state="standby" pulse size={7} /> reading memory and writing the page…</div>{/if}
        {#if page.body}<div class="doc"><RichMessage text={page.body} /></div>
        {:else if page.status !== 'generating'}<Empty>this page has not been built yet</Empty>{/if}
      {/if}
    </Panel>
  </div>
</div>

<Modal bind:open={pOpen} title={ep?.id ? 'Edit page' : 'New page'} width={620}>
  {#if ep}
    <Field label="Title"><Input bind:value={ep.title} placeholder="Cooking preferences" /></Field>
    <Field label="Query" hint="what the page should cover — the model reads matching memory facts and writes it up"><Textarea bind:value={ep.query} rows={3} mono={false} autosize /></Field>
    <Field label="Folder" hint="a folder name — created if it does not exist; empty keeps the page at the top level"><Input bind:value={ep.folder} placeholder="Kitchen" /></Field>
    {#if ep.id}
      <Field label="Body" hint="your edit of the prose; the page keeps the facts it rests on and still rebuilds from memory"><Textarea bind:value={ep.body} rows={8} mono={false} autosize /></Field>
    {/if}
    <Switch bind:checked={ep.auto} label="rebuild automatically when memory changed" />
  {/if}
  {#snippet footer()}<Button variant="ghost" onclick={() => (pOpen = false)}>Cancel</Button><Button variant="primary" disabled={!ep?.title?.trim()} onclick={savePage}>{ep?.id ? 'Save' : 'Create & generate'}</Button>{/snippet}
</Modal>

<Modal bind:open={fOpen} title={ef?.id ? 'Edit folder' : 'New folder'} width={560}>
  {#if ef}
    <Field label="Name"><Input bind:value={ef.name} placeholder="Kitchen" /></Field>
    <Switch bind:checked={ef.smart} label="smart folder — it proposes and creates its own pages" />
    {#if ef.smart}
      <Field label="Query" hint="what belongs inside — the expand pass proposes pages from memory"><Textarea bind:value={ef.query} rows={3} mono={false} autosize /></Field>
      <div class="row wrap gap-12">
        <Field label="Max pages"><NumberInput bind:value={ef.max_pages} min={1} max={30} /></Field>
        <Field label="Refresh every" hint="0 = only when the refresh icon is pressed; otherwise the folder re-expands itself at most every N hours"><NumberInput bind:value={ef.refresh_every_h} min={0} max={720} unit="h" /></Field>
      </div>
    {/if}
  {/if}
  {#snippet footer()}<Button variant="ghost" onclick={() => (fOpen = false)}>Cancel</Button><Button variant="primary" disabled={!ef?.name?.trim()} onclick={saveFolder}>Save</Button>{/snippet}
</Modal>

<Modal bind:open={cfgOpen} title="Automatic rebuilding" width={520}>
  <Field label="Writing model" hint="The model that distils pages. Default: the fast (auxiliary) model from Settings → Models; pick a bigger one for better prose.">
    <Input bind:value={cfg.model} placeholder="fast model (default)" />
  </Field>
  <div class="sm mute">Pages with auto-rebuild on are rebuilt when they are older than the interval <b>and</b> at least this many relevant facts were added or retired since they were written. Stale pages rebuild immediately.</div>
  <Switch bind:checked={cfg.enabled} label="enabled" />
  <div class="row wrap gap-12">
    <Field label="At most every"><NumberInput bind:value={cfg.regen_every_h} min={1} max={720} unit="h" /></Field>
    <Field label="…and at least this many changes"><NumberInput bind:value={cfg.min_changes} min={1} max={200} /></Field>
  </div>
  <Switch bind:checked={cfg.smart_expand} label="smart folders may create new pages" />
  {#snippet footer()}<Button variant="ghost" onclick={() => (cfgOpen = false)}>Close</Button><Button variant="primary" onclick={() => saveCfg().then(() => (cfgOpen = false))}>Save</Button>{/snippet}
</Modal>

<style>
  .pg { display: flex; flex-direction: column; gap: 6px; height: 100%; min-height: 0; }
  .bar { display: flex; align-items: center; gap: 8px; flex: none; }
  .body { flex: 1; display: grid; grid-template-columns: 270px minmax(0, 1fr); gap: 6px; min-height: 0; }
  @media (max-width: 820px) { .body { grid-template-columns: minmax(0, 1fr); grid-template-rows: minmax(0, 40%) minmax(0, 1fr); } }
  .tree { flex: 1; padding: 4px 0; }
  .fr { display: flex; align-items: center; gap: 4px; padding-right: 6px; }
  .fh { flex: 1; min-width: 0; display: flex; align-items: center; gap: 5px; background: none; border: 0; padding: 2px 0; color: var(--fg-hi); text-align: left; text-transform: uppercase; letter-spacing: 0.06em; font-size: var(--fs-sm); }
  .car { color: var(--fg-mute); width: 10px; }
  .acts { display: none; gap: 2px; } .fr:hover .acts { display: flex; }
  .pr { display: flex; align-items: center; gap: 7px; width: 100%; background: none; border: 0; border-left: 2px solid transparent; padding: 2px 8px; color: var(--fg-dim); text-align: left; }
  .pr:hover { background: var(--bg-2); color: var(--fg); }
  .pr.on { border-left-color: var(--fg); background: var(--bg-3); color: var(--fg-hi); }
  .q { padding-bottom: 6px; border-bottom: 1px dotted var(--line-2); color: var(--fg-dim); font-size: var(--fs-sm); }
  .doc { max-width: 900px; }
</style>
