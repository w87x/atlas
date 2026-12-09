<script>
  // Full-screen artifact viewer: the Library table links artifacts out as raw bytes, but most of
  // what Atlas produces is meant to be READ — a markdown note, a PDF, a diagram, JSON. This viewer
  // renders each artifact by what it is, in place: markdown through RichMessage (Svelte nodes,
  // never innerHTML — artifacts are agent-authored, the same discipline the raw route enforces by
  // refusing to serve them as HTML), PDFs and media through native embeds, JSON/YAML as a tree.
  // It is deep-linkable (#artifact=<id>), so "open in a new window" is just a link — the app
  // reads the hash at boot and here on every change.
  import { S, call, toast, stamp, until } from './store.svelte.js';
  import { artifactUrl } from './ws.js';
  import RichMessage from './rich/RichMessage.svelte';
  import JsonTree from './rich/JsonTree.svelte';
  import { parseStructured } from './rich/yaml.js';
  import Badge from './ui/Badge.svelte';
  import Button from './ui/Button.svelte';
  import FullscreenToggle from './FullscreenToggle.svelte';

  let rootEl = $state();
  let meta = $state(null);
  let text = $state('');
  let loadErr = $state('');

  const human = (n) => (n >= 1e9 ? (n / 1e9).toFixed(1) + ' GB' : n >= 1e6 ? (n / 1e6).toFixed(1) + ' MB' : n >= 1e3 ? (n / 1e3).toFixed(0) + ' KB' : n + ' B');

  // the artifact's shape decides how it is shown. The name counts as much as the mime: agents
  // often save markdown or CSV under a generic text/plain.
  const kind = $derived.by(() => {
    if (!meta) return '';
    const mime = (meta.mime || '').toLowerCase();
    const name = (meta.name || '').toLowerCase();
    if (mime.includes('markdown') || /\.(md|markdown)$/.test(name)) return 'md';
    if (mime.startsWith('image/')) return 'image';
    if (mime.startsWith('audio/')) return 'audio';
    if (mime.startsWith('video/')) return 'video';
    if (mime.includes('pdf') || name.endsWith('.pdf')) return 'pdf';
    if (mime.includes('json') || /\.(json|ya?ml)$/.test(name)) return 'tree';
    if (mime.startsWith('text/') || /\.(txt|csv|log|go|js|ts|py|rs|sh|html?|css|xml|srt|vtt|toml|ini)$/.test(name)) return 'text';
    return 'raw';
  });

  // meta arrives through the listing (the viewer also opens from a bare hash, where the Library
  // never ran); the text body is fetched only for the kinds that render as characters
  $effect(() => {
    const id = S.viewArtifact;
    meta = null;
    text = '';
    loadErr = '';
    if (!id) return;
    call('artifacts.list', {}, { quiet: true }).then((r) => {
      if (S.viewArtifact === id) meta = (r || []).find((a) => a.id === id) || null;
    });
  });
  $effect(() => {
    const m = meta;
    const id = S.viewArtifact;
    text = '';
    loadErr = '';
    if (!m || !id || !['md', 'tree', 'text'].includes(kind)) return;
    fetch(artifactUrl(id))
      .then((r) => {
        if (!r.ok) throw new Error('HTTP ' + r.status);
        return r.text();
      })
      .then((t) => {
        if (S.viewArtifact === id) text = t;
      })
      .catch((e) => (loadErr = 'could not load the content: ' + e.message));
  });

  const tree = $derived.by(() => {
    if (kind !== 'tree' || !text) return null;
    const name = (meta.name || '').toLowerCase();
    const s = name.endsWith('.yaml') || name.endsWith('.yml') ? parseStructured(text, 'yaml') : parseStructured(text, 'json');
    return s ? s.data : null;
  });

  function close() {
    S.viewArtifact = null;
    if (location.hash.startsWith('#artifact=')) history.replaceState(null, '', location.pathname + location.search);
  }
  async function keep() {
    if (!meta) return;
    if (await call('artifacts.keep', { id: meta.id })) {
      meta = { ...meta, expires_at: null };
      toast('Kept for good');
    }
  }
  function key(e) {
    if (e.key === 'Escape' && S.viewArtifact) close();
  }

  // deep links: #artifact=<id> opens this viewer — from a new window, a reload, or a bookmark.
  // replaceState (not assign) when opening from inside, so hashchange cannot loop back.
  $effect(() => {
    if (S.viewArtifact) {
      const want = '#artifact=' + S.viewArtifact;
      if (location.hash !== want) history.replaceState(null, '', location.pathname + location.search + want);
    }
  });
  const onHash = () => {
    const m = location.hash.match(/^#artifact=(\d+)/);
    if (m) S.viewArtifact = Number(m[1]);
  };
  onHash(); // a cold boot straight into a deep link
</script>

<svelte:window onkeydown={key} onhashchange={onHash} />

{#if S.viewArtifact}
  <div class="av" bind:this={rootEl} role="dialog" aria-label="Artifact viewer">
    <header>
      <button type="button" class="x" aria-label="close" onclick={close}>✕</button>
      <div class="tt">
        <span class="nm">{meta ? meta.name : '…'}</span>
        <span class="sm mute">
          {#if meta}#{meta.id} · {meta.mime || 'unknown type'} · {human(meta.size)} · by {meta.created_by} · {stamp(meta.created_at)}{/if}
        </span>
      </div>
      <span class="grow"></span>
      {#if meta?.expires_at}<Button size="sm" onclick={keep} title="a temporary hand-off: deleted {until(meta.expires_at)} unless kept">keep</Button>{/if}
      {#if meta?.tainted}<Badge tone="mute" title="written while untrusted content was in scope">untrusted</Badge>{/if}
      {#if meta}<a class="raw" href={artifactUrl(meta.id)} target="_blank" rel="noopener noreferrer">open raw ↗</a>{/if}
      {#if S.viewArtifact}<button type="button" class="raw" title="keep this viewer in its own window" onclick={() => window.open(location.pathname + location.search + '#artifact=' + S.viewArtifact, '_blank', 'noopener')}>new window ↗</button>{/if}
      <FullscreenToggle target={() => rootEl} class="sm" />
    </header>
    <main>
      {#if loadErr}
        <p class="err">{loadErr}</p>
      {:else if !meta}
        <p class="dim">loading…</p>
      {:else if kind === 'md'}
        {#if text}<article class="doc"><RichMessage text={text} /></article>{:else}<p class="dim">loading…</p>{/if}
      {:else if kind === 'tree'}
        {#if tree}<div class="doc"><JsonTree data={tree} /></div>
          {:else if text}<pre class="plain">{text}</pre>
          {:else}<p class="dim">loading…</p>{/if}
      {:else if kind === 'text'}
        {#if text}<pre class="plain">{text}</pre>{:else}<p class="dim">loading…</p>{/if}
      {:else if kind === 'image'}
        <div class="center"><img src={artifactUrl(meta.id)} alt={meta.name} loading="lazy" /></div>
      {:else if kind === 'audio'}
        <div class="center"><audio controls src={artifactUrl(meta.id)}></audio></div>
      {:else if kind === 'video'}
        <div class="center"><video controls src={artifactUrl(meta.id)}></video></div>
      {:else if kind === 'pdf'}
        <!-- the raw route sandboxes the file, and an embed that cannot render shows its own
             fallback; the header keeps a raw link regardless -->
        <iframe title={meta.name} src={artifactUrl(meta.id)}></iframe>
      {:else}
        <p class="dim">A binary artifact ({meta.mime || 'unknown type'}) — use <a class="raw" href={artifactUrl(meta.id)} target="_blank" rel="noopener noreferrer">open raw</a>.</p>
      {/if}
    </main>
  </div>
{/if}

<style>
  .av { position: fixed; inset: 0; z-index: 200; display: flex; flex-direction: column; background: var(--bg); padding: max(env(safe-area-inset-top), var(--ios-safari-top-floor, 0px)) max(0px, env(safe-area-inset-right)) 0 max(0px, env(safe-area-inset-left)); }
  header { display: flex; align-items: center; gap: 12px; padding: 8px 12px; border-bottom: 1px solid var(--line-2); flex: none; }
  .x { background: none; border: 0; color: var(--fg-dim); font-size: 20px; min-width: 44px; min-height: 44px; }
  .tt { display: flex; flex-direction: column; min-width: 0; }
  .nm { font-weight: 600; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  .grow { flex: 1; }
  .raw { color: var(--fg-mute); text-decoration: none; font-size: 13px; white-space: nowrap; background: none; border: 0; cursor: pointer; padding: 0; }
  .raw:hover { color: var(--accent-hi); }
  main { flex: 1; min-height: 0; overflow-y: auto; padding: 20px; -webkit-overflow-scrolling: touch; }
  .doc { max-width: 780px; margin: 0 auto; }
  .plain { max-width: 900px; margin: 0 auto; white-space: pre-wrap; word-break: break-word; font-family: var(--mono); font-size: 13px; line-height: 1.5; }
  .center { display: flex; align-items: center; justify-content: center; min-height: 60%; }
  .center img { max-width: 100%; max-height: calc(100vh - 140px); object-fit: contain; }
  .center audio, .center video { width: min(680px, 100%); }
  video { max-height: calc(100vh - 140px); }
  iframe { width: 100%; height: 100%; border: 0; background: var(--bg-2); }
  .err { color: var(--danger, #e5484d); }
</style>
