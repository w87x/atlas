<script>
  // Trackers: named tables of things that change, made and refreshed by the assistant itself through chat
  // ("watch prices for GPUs in tracker 'gpu prices', key item, columns price (number) and stock (bool)").
  // The agent submits snapshots; rows missing from a complete one are kept dimmed, never deleted; alerts
  // are conditions that fire on a real transition. This page reads and deletes — everything else happens in chat.
  import { S, call, confirmBox, ago, stamp, go, toast } from '../lib/store.svelte.js';
  import { masonry } from '../lib/masonry.js';
  import Panel from '../lib/ui/Panel.svelte';
  import Button from '../lib/ui/Button.svelte';
  import Badge from '../lib/ui/Badge.svelte';
  import Empty from '../lib/ui/Empty.svelte';
  import Icon from '../lib/ui/Icon.svelte';
  import Modal from '../lib/ui/Modal.svelte';

  const EV_CAP = 15;

  let list = $state(null); // null until trackers.list answers, [] once it has
  let busy = $state(false);
  let exp = $state({}); // tracker id -> its card is open (cards start folded and lazy-load their detail)
  let details = $state({}); // tracker id -> { tracker, rows, events, alerts } from trackers.get
  let pending = $state({}); // tracker id -> a trackers.get is in flight
  let missed = $state({}); // tracker id -> the detail load failed (Retry)

  async function load() {
    busy = true;
    const r = await call('trackers.list', {}, { quiet: true });
    busy = false;
    if (!r) return;
    // cards start folded; a tracker already known keeps whatever its card was doing
    for (const t of r) if (typeof exp[t.id] !== 'boolean') exp[t.id] = false;
    // a refresh re-reads the open cards too: dropping their cached detail makes the lazy load below refill them
    details = {};
    missed = {};
    // full-width list, most recently refreshed on top: the thing the user last touched reads first
    list = r.slice().sort((a, b) => new Date(b.updated_at || 0) - new Date(a.updated_at || 0) || String(a.name).localeCompare(b.name));
  }
  $effect(() => { load(); });

  async function loadDetail(t) {
    if (pending[t.id]) return;
    pending[t.id] = true;
    const d = await call('trackers.get', { id: t.id }, { quiet: true });
    pending[t.id] = false;
    if (d) details[t.id] = d;
    else missed[t.id] = true;
  }
  $effect(() => { for (const t of list || []) if (exp[t.id] && !details[t.id] && !missed[t.id]) loadDetail(t); });

  async function del(t) {
    if (!(await confirmBox({ title: 'Delete tracker', text: `Delete “${t.name}” — its rows, events and alerts all go with it.`, ok: 'Delete', danger: true }))) return;
    if (await call('trackers.delete', { id: t.id })) {
      delete exp[t.id]; delete details[t.id]; delete pending[t.id]; delete missed[t.id];
      load();
    }
  }

  // ── acting through the assistant, not around it ───────────────────────────
  // Both row removal and a forced refresh are chat instructions, not RPCs: the
  // assistant knows which sources a tracker pulls, what depends on an item
  // (crons, watches, memory) and can ask before acting. The page just words the
  // request and walks over to the conversation.
  async function askRemove(t, r) {
    if (!(await confirmBox({ title: 'Remove item', text: `Ask Wintermute to remove “${r.key}” from “${t.name}” for good? It weighs what depends on the item and may confirm before acting.`, ok: 'Remove', danger: true }))) return;
    if (await call('chat.send', { text: `Remove the item “${r.key}” from the tracker “${t.name}” completely — not as a missing-mark — and update anything that would re-add it.`, topic: '' })) {
      toast(`Asking Wintermute to remove ${r.key}`);
      go('chat');
    }
  }

  async function askRefresh(t) {
    if (await call('chat.send', { text: `Refresh the tracker “${t.name}” now: re-check its sources, submit one complete tracker_snapshot, and tell me what changed (nothing new is fine too).`, topic: '' })) {
      toast(`Asking Wintermute to refresh ${t.name}`);
      go('chat');
    }
  }

  // an image cell, opened full-size
  let lightbox = $state(null); // { src, label }

  // a tracker view's rows/missing_rows/alerts are counts; arrays are read too, in case the server ships the objects
  const rowCount = (t) => (Array.isArray(t.rows) ? t.rows.length : t.rows) || 0;
  const missingCount = (t) => (Array.isArray(t.rows) ? t.rows.filter((r) => r.missing).length : t.missing_rows) || 0;
  const alertCount = (t) => (Array.isArray(t.alerts) ? t.alerts.length : t.alerts) || 0;
  const alertFired = (t) => (Array.isArray(t.alerts) ? t.alerts.some((a) => (a.fired_count || 0) > 0) : alertCount(t) > 0);

  // the key column always leads; a key that is not among the columns gets one so the table shows it either way
  function cols(t) {
    const cs = Array.isArray(t.columns) ? t.columns.slice() : [];
    const i = cs.findIndex((c) => c.name === t.key);
    if (i > 0) cs.unshift(cs.splice(i, 1)[0]);
    else if (i < 0 && t.key) cs.unshift({ name: t.key, type: 'text' });
    return cs;
  }
  const cell = (r, c) => {
    const v = r.values?.[c.name];
    if (c.type === 'bool') return v == null ? '—' : v ? '✓' : '✗';
    return v ?? '—';
  };
  // link-ish cells: href and image values are absolute http(s) URLs by construction
  const linkOf = (r, c) => { const v = r.values?.[c.name]; return typeof v === 'string' && /^https?:\/\//.test(v) ? v : ''; };
  const linkLabel = (u) => {
    try { const p = new URL(u); return p.hostname + (p.pathname && p.pathname !== '/' ? ' ' + p.pathname.slice(0, 18) : ''); }
    catch { return u; }
  };

  const evTone = { added: 'ok', changed: 'accent', back: 'ok', missing: 'warn', alert: 'err', removed: 'mute' };
  const evs = (d) => (d.events || []).slice().sort((a, b) => new Date(b.created_at) - new Date(a.created_at) || (b.id || 0) - (a.id || 0)).slice(0, EV_CAP);
  // an alert without a name is its condition spelled out, e.g. "ms > 10"
  const alertName = (a) => a.name || [a.column, a.op, a.value].filter((x) => x != null && x !== '').join(' ');
</script>

<div class="pg">
  <div class="bar">
    <span class="sm mute">Named tables the assistant keeps refreshed — made and updated through chat, which is also where it announces what changed.</span>
    <span class="grow"></span>
    {#if list?.length}<span class="sm dim">{list.length} tracker{list.length === 1 ? '' : 's'}</span>{/if}
    <Button size="sm" variant="ghost" loading={busy} onclick={load} title="Refresh"><Icon name="refresh" size={11} /></Button>
  </div>

  <div class="body scroll">
    {#if list === null}
      <Empty>loading…</Empty>
    {:else if !list.length}
      <Panel title="No trackers yet">
        <Empty>trackers are born through the assistant</Empty>
        <div class="sm dim">Ask it in chat to track a changing set of things — prices, listings, hosts, releases — and it will create a tracker, keep it refreshed with snapshots, and tell you when something appears, changes, goes missing or trips an alert. This page reads and deletes; everything else happens in chat.</div>
        <div class="eg">Ask me in chat: watch prices for GPUs in tracker ‘gpu prices’ with key item, columns price (number) and stock (bool)</div>
        <div class="row end"><Button size="sm" variant="ghost" onclick={load}><Icon name="refresh" size={11} /> Refresh</Button></div>
      </Panel>
    {:else}
      <div class="masonry" use:masonry style="--mw: 430px">
        {#each list as t (t.id)}
          <Panel title={t.name} collapsible bind:open={exp[t.id]}>
            {#snippet right()}
              <Badge tone="mute" title="rows in the last snapshot">{rowCount(t)} row{rowCount(t) === 1 ? '' : 's'}</Badge>
              <Badge tone={missingCount(t) > 0 ? 'warn' : 'mute'} title="rows that vanished from a complete snapshot — kept dimmed, never deleted">{missingCount(t)} missing</Badge>
              <Badge tone={alertFired(t) ? 'attn' : 'mute'} title="alerts watching this tracker">{alertCount(t)} alert{alertCount(t) === 1 ? '' : 's'}</Badge>
              <span class="sm mute nowrap updstamp" title={stamp(t.updated_at)}>updated {ago(t.updated_at)}</span>
              <Button size="sm" variant="ghost" title="Ask Wintermute to refresh this tracker now — it re-checks the sources and submits a fresh snapshot" onclick={() => askRefresh(t)}><Icon name="refresh" size={11} /></Button>
              <Button size="sm" variant="ghost" title="Delete tracker" onclick={() => del(t)}><Icon name="trash" size={11} /></Button>
            {/snippet}
            {#if !details[t.id]}
              {#if missed[t.id]}
                <div class="row"><span class="sm mute grow">could not load this tracker</span><Button size="sm" variant="ghost" onclick={() => (missed[t.id] = false)}>Retry</Button></div>
              {:else}<Empty>loading…</Empty>{/if}
            {:else}
              {@const d = details[t.id]}
              {@const trk = d.tracker || t}
              {@const cs = cols(trk)}
              {@const ev = evs(d)}
              {#if trk.description}<div class="sm dim">{trk.description}</div>{/if}
              <table class="t">
                <thead><tr>
                  {#each cs as c (c.name)}<th class:num={c.type === 'number'}>{c.name}</th>{/each}
                  <th class="ops" title="remove one item through Wintermute"></th>
                </tr></thead>
                <tbody>
                  {#each d.rows as r (r.key)}
                    <tr class:miss={r.missing} title={r.last_seen ? 'last seen ' + stamp(r.last_seen) : r.first_seen ? 'first seen ' + stamp(r.first_seen) : ''}>
                      <td class="key ellipsis"><span title={r.key}>{r.key}</span>{#if r.missing}<span class="warn sm"> missing since {ago(r.missing_since)}</span>{/if}</td>
                      {#each cs.slice(1) as c (c.name)}
                        <td class:num={c.type === 'number'} class:lk={c.type === 'href'}>
                          {#if c.type === 'image' && linkOf(r, c)}
                            <button type="button" class="thumbbtn" title="{r.key} · open {c.name} full-size" onclick={() => (lightbox = { src: linkOf(r, c), label: `${t.name} · ${r.key} · ${c.name}` })}>
                              <img class="thumb" src={linkOf(r, c)} alt={r.key} loading="lazy" />
                            </button>
                          {:else if c.type === 'href' && linkOf(r, c)}
                            <a class="sm ellipsis" href={linkOf(r, c)} target="_blank" rel="noopener noreferrer" title={linkOf(r, c)}>{linkLabel(linkOf(r, c))}</a>
                          {:else}{cell(r, c)}{/if}
                        </td>
                      {/each}
                      <td class="ops"><button type="button" class="rowdel" title="Remove “{r.key}” from “{t.name}” through Wintermute" onclick={() => askRemove(t, r)}><Icon name="trash" size={10} /></button></td>
                    </tr>
                  {:else}
                    <tr><td colspan={cs.length + 1}><Empty>no rows yet</Empty></td></tr>
                  {/each}
                </tbody>
              </table>
              <div class="sec" title={t.last_event_at ? 'last event ' + stamp(t.last_event_at) : ''}>events</div>
              {#if ev.length}
                <div class="evs">
                  {#each ev as e (e.id)}
                    <div class="ev">
                      <Badge tone={evTone[e.kind] || 'mute'}>{e.kind}</Badge>
                      <span class="hi ellipsis" title={e.key}>{e.key}</span>
                      <span class="dim grow ellipsis sm" title={e.detail}>{e.detail}</span>
                      <span class="mute sm nowrap">{ago(e.created_at)}</span>
                    </div>
                  {/each}
                  {#if (d.events || []).length > ev.length}<div class="sm mute">+{(d.events || []).length - ev.length} more</div>{/if}
                </div>
              {:else}
                <div class="sm mute">no events yet</div>
              {/if}
              {#if (d.alerts || []).length}
                <div class="sec">alerts</div>
                <div class="evs">
                  {#each d.alerts as a (a.id)}
                    <div class="ev">
                      <span class="hi">{alertName(a)}</span>
                      {#if a.key}<span class="dim sm nowrap">(key: {a.key})</span>{/if}
                      {#if String(a.state) === 'true'}<Badge tone="err">fired</Badge>
                      {:else if String(a.state) === 'false'}<Badge tone="ok">armed</Badge>
                      {:else}<Badge tone="mute">waiting for data</Badge>{/if}
                      {#if (a.fired_count || 0) > 0}<span class="mute sm nowrap">fired {a.fired_count}× · last {ago(a.last_fired_at)}</span>{/if}
                    </div>
                  {/each}
                </div>
              {/if}
            {/if}
          </Panel>
        {/each}
      </div>
    {/if}
  </div>
</div>

<!-- one image cell, opened full-size: anything else about it is in the table row already -->
<Modal open={!!lightbox} onclose={() => (lightbox = null)} title={lightbox?.label || ''} width={920}>
  {#if lightbox}
    <div class="lbox"><img src={lightbox.src} alt={lightbox.label} loading="lazy" /></div>
  {/if}
</Modal>

<style>
  .pg { display: flex; flex-direction: column; gap: 6px; height: 100%; min-height: 0; }
  .bar { display: flex; align-items: center; gap: 8px; flex: none; }
  .body { flex: 1; min-height: 0; }
  .eg { padding: 6px 9px; background: var(--bg-2); border: 1px dashed var(--line-2); color: var(--fg-dim); font-size: var(--fs-sm); overflow-wrap: anywhere; }
  table.t { font-size: var(--fs-sm); }
  th.num, td.num { text-align: right; }
  td.key { white-space: nowrap; max-width: 26rem; overflow: hidden; text-overflow: ellipsis; }
  td.key span[title] { max-width: 16rem; display: inline-block; vertical-align: bottom; overflow: hidden; text-overflow: ellipsis; }
  td.lk { white-space: nowrap; max-width: 18rem; overflow: hidden; text-overflow: ellipsis; }
  td.lk a { color: var(--accent); }
  td.lk a:hover { color: var(--accent-hi); text-decoration: none; }
  .thumbbtn { padding: 0; border: 1px solid var(--line-2); background: var(--bg-2); line-height: 0; cursor: zoom-in; }
  .thumb { max-height: 22px; max-width: 90px; display: inline-block; }
  td.ops, th.ops { width: 26px; text-align: center; padding-left: 2px; padding-right: 2px; }
  .rowdel { background: none; border: 0; padding: 1px; color: var(--fg-faint); cursor: pointer; }
  .rowdel:hover { color: var(--err); }
  tr.miss td { color: var(--fg-mute); }
  .sec { flex: none; margin-top: 2px; padding-top: 4px; border-top: 1px solid var(--line-2); font-size: 10px; text-transform: uppercase; letter-spacing: 0.12em; color: var(--fg-mute); }
  .evs { display: flex; flex-direction: column; gap: 3px; }
  .ev { display: flex; align-items: center; gap: 7px; min-width: 0; font-size: var(--fs-sm); }
  .lbox { display: flex; justify-content: center; }
  .lbox img { max-width: 100%; max-height: 66vh; }
</style>
