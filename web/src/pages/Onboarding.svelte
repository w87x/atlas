<script>
  import { untrack } from 'svelte';
  import { S, call, toast, refreshAll, loadModels, modelOptions } from '../lib/store.svelte.js';
  import Logo from '../lib/ui/Logo.svelte';
  import Button from '../lib/ui/Button.svelte';
  import Input from '../lib/ui/Input.svelte';
  import Select from '../lib/ui/Select.svelte';
  import Field from '../lib/ui/Field.svelte';
  import NumberInput from '../lib/ui/NumberInput.svelte';
  import Checkbox from '../lib/ui/Checkbox.svelte';
  import Badge from '../lib/ui/Badge.svelte';
  import Led from '../lib/ui/Led.svelte';

  // The setup wizard: database → models → about you → done. Shown only while the backend has no database
  // connected (S.status.setup).
  const steps = ['Database', 'Models', 'About you', 'Finish'];
  const setup = $derived(!!S.status?.setup);
  let step = $state(0);

  // ── step 0: database ──
  let db = $state({ host: '127.0.0.1', port: 5432, user: 'postgres', password: '', database: 'atlas' });
  let dbTest = $state(null);
  let dbBusy = $state('');
  $effect(() => { call('setup.info', {}, { quiet: true }).then((i) => i?.has_dsn && (dbTest = { note: `A saved connection exists (${i.dsn}) but the database is not reachable.` })); });
  async function testDb() {
    dbBusy = 'test'; dbTest = null;
    const r = await call('setup.test', db, { quiet: true, throw: true }).catch((e) => ({ error: e.message }));
    dbBusy = ''; dbTest = r;
  }
  async function connectDb() {
    dbBusy = 'connect';
    const r = await call('setup.connect', { ...db, create: true }, { quiet: true, throw: true }).catch((e) => ({ error: e.message }));
    dbBusy = '';
    if (r.error) { dbTest = { error: r.error }; return; }
    toast(r.created ? 'Database created and initialised' : 'Connected');
    await refreshAll();
    step = 1;
  }

  // ── step 1: models ──
  let mk = $state({ kind: 'lmstudio', name: 'LM Studio', base_url: 'http://localhost:1234/v1', key: '' });
  const presets = { lmstudio: ['LM Studio', 'http://localhost:1234/v1'], codex: ['ChatGPT (Codex)', 'codex://app-server'], openai: ['OpenAI', 'https://api.openai.com/v1'], gemini: ['Gemini', 'https://generativelanguage.googleapis.com/v1beta/openai'], grok: ['Grok', 'https://api.x.ai/v1'], openrouter: ['OpenRouter', 'https://openrouter.ai/api/v1'], custom: ['Custom', ''] };
  let found = $state([]);
  let sel = $state({});
  let provId = $state(0);
  let mBusy = $state('');
  let roles = $state({ chat: '', fast: '', embedding: '' });
  let rtest = $state({});
  let hasModels = $state(false);
  async function loadRoles() {
    await loadModels();
    roles = (await call('roles.get', {}, { quiet: true })) || roles;
    hasModels = !!S.models?.models?.length;
  }
  $effect(() => { if (!setup && step === 1) loadRoles(); });
  function pickKind(k) { mk.kind = k; mk.name = presets[k][0]; mk.base_url = presets[k][1]; }
  async function connectProvider() {
    mBusy = 'connect'; found = [];
    const pid = await call('providers.save', { id: 0, name: mk.name, kind: mk.kind, base_url: mk.base_url, enabled: true });
    if (!pid) { mBusy = ''; return; }
    provId = pid;
    if (mk.key.trim()) await call('keys.save', { provider_id: pid, label: 'main', api_key: mk.key.trim(), enabled: true, priority: 0 });
    const items = await call('providers.discover', { provider_id: pid });
    mBusy = '';
    if (!items) return;
    found = items;
    sel = {};
    items.filter((i) => i.loaded).forEach((i) => (sel[i.id] = true));
    if (!Object.values(sel).some(Boolean)) items.slice(0, 3).forEach((i) => (sel[i.id] = true));
  }
  async function importFound() {
    const items = found.filter((i) => sel[i.id]).map(({ id, kind, context, tools, vision }) => ({ id, kind, context, tools, vision }));
    const n = await call('models.import', { provider_id: provId, items });
    if (n === undefined) return;
    toast(`${n} models imported`);
    await loadRoles();
    // sensible defaults: first chat model for chat+fast, first embedding model for memory
    const chats = S.models.models.filter((m) => m.kind === 'chat'), embs = S.models.models.filter((m) => m.kind === 'embedding');
    const r = { chat: roles.chat || chats[0]?.name || '', fast: roles.fast || chats[chats.length > 1 ? 1 : 0]?.name || '', embedding: roles.embedding || embs[0]?.name || '' };
    roles = r; await call('roles.set', r);
    found = [];
  }
  async function setRole(k, v) { roles[k] = v || ''; await call('roles.set', $state.snapshot(roles)); }
  async function testRole(k) {
    rtest[k] = { busy: true };
    const res = await call('llm.test', { ref: 'role:' + k, kind: k === 'embedding' ? 'embedding' : 'chat' }, { quiet: true, throw: true }).catch((e) => ({ error: e.message }));
    rtest[k] = res.error ? { err: res.error } : { ok: k === 'embedding' ? `dim ${res.dim}` : `“${res.reply}” in ${(res.ms / 1000).toFixed(1)}s` };
  }
  const chatOpts = $derived([{ value: '', label: '(none)' }, ...modelOptions('chat')]);
  const embOpts = $derived([{ value: '', label: '(none — no semantic memory)' }, ...modelOptions('embedding')]);

  // ── step 2: about you ──
  let me = $state({ user_name: '', language: '', timezone: '', locale: '' });
  const zones = (() => { try { return Intl.supportedValuesOf('timeZone'); } catch { return []; } })();
  $effect(() => {
    if (step !== 2) return;
    untrack(() => {
      call('settings.get', { key: 'general' }, { quiet: true }).then((g) => {
        if (!g || typeof g !== 'object') return;
        me = { ...me, ...Object.fromEntries(Object.entries(g).filter(([, v]) => v !== '' && v != null)) };
      });
      if (!me.timezone) { try { me.timezone = Intl.DateTimeFormat().resolvedOptions().timeZone; } catch {} }
    });
  });
  async function saveMe() {
    await call('settings.set', { key: 'general', value: $state.snapshot(me) });
    step = 3;
  }

  // ── step 3: finish ──
  async function finish() {
    S.onboardingOpen = false;
    await call('setup.finish', {}, { quiet: true });
    await refreshAll();
    toast('Welcome to Atlas');
  }
</script>

<div class="ov">
  <div class="dlg" role="dialog" aria-label="Atlas setup">
    <header>
      <Logo size={30} /><span class="wm">Atlas</span><span class="sub">first-run setup</span>
    </header>
    <div class="steps">
      {#each steps as s, i}
        <button class="st" class:on={step === i} class:done={step > i} disabled={!setup && i === 0} onclick={() => (step = i)}><span class="n">{step > i ? '✓' : i + 1}</span>{s}</button>
      {/each}
    </div>

    <div class="body narrow">
      {#if step === 0}
        <h2>PostgreSQL</h2>
        <p class="dim">Atlas keeps memory, tasks and settings in PostgreSQL. Point it at a server; the <b class="hi">atlas</b> database is created for you if it does not exist. pgvector is used automatically when the server has it.</p>
        <p class="dim">Once connected, Atlas gives you a short interview — four quick questions that teach it your setup, media preferences and limits.</p>
        <div class="grid">
          <Field label="Host"><Input bind:value={db.host} placeholder="127.0.0.1" /></Field>
          <Field label="Port"><NumberInput bind:value={db.port} min={1} max={65535} /></Field>
          <Field label="User"><Input bind:value={db.user} /></Field>
          <Field label="Password"><Input type="password" bind:value={db.password} /></Field>
          <Field label="Database"><Input bind:value={db.database} /></Field>
        </div>
        {#if dbTest?.error}<div class="err pre">✗ {dbTest.error}</div>{/if}
        {#if dbTest?.note}<div class="attn">{dbTest.note}</div>{/if}
        {#if dbTest?.server}
          <div class="ok-box">
            <div><Led state="ok" size={8} /> server {dbTest.server}</div>
            <div><Led state={dbTest.database_exists ? 'ok' : 'standby'} size={8} /> database “{dbTest.database}” {dbTest.database_exists ? 'exists' : 'will be created'}</div>
            <div><Led state={dbTest.pgvector_available ? 'ok' : 'off'} size={8} /> pgvector {dbTest.pgvector_available ? 'available' : 'not available (in-process similarity will be used)'}</div>
          </div>
        {/if}
        <div class="row end"><Button loading={dbBusy === 'test'} onclick={testDb}>Test connection</Button><Button variant="primary" loading={dbBusy === 'connect'} disabled={!db.host || !db.user} onclick={connectDb}>Create & connect</Button></div>

      {:else if step === 1}
        <h2>Models</h2>
        <p class="dim">Connect any OpenAI-compatible provider. Local models (LM Studio) need no key. You can add more providers, several keys per provider and fallback lists later in Settings.</p>
        {#if hasModels}
          <div class="roles">
            {#each [['chat', 'Chat model', chatOpts], ['fast', 'Fast model (summaries, extraction)', chatOpts], ['embedding', 'Embedding model', embOpts]] as [k, label, opts]}
              <Field {label}><Select value={roles[k]} options={opts} onchange={(v) => setRole(k, v)} searchable />
                <div class="row tst"><Button size="sm" loading={rtest[k]?.busy} disabled={!roles[k]} onclick={() => testRole(k)}>Test</Button>{#if rtest[k]?.ok}<span class="sm hi">✔ {rtest[k].ok}</span>{/if}{#if rtest[k]?.err}<span class="sm err">✗ {rtest[k].err}</span>{/if}</div></Field>
            {/each}
          </div>
          <hr />
          <div class="sm mute">Add another provider:</div>
        {/if}
        <div class="row wrap">
          {#each Object.keys(presets) as k}<Button size="sm" variant={mk.kind === k ? 'primary' : 'ghost'} onclick={() => pickKind(k)}>{presets[k][0]}</Button>{/each}
        </div>
        <div class="grid">
          <Field label="Name"><Input bind:value={mk.name} /></Field>
          <Field label="Base URL"><Input bind:value={mk.base_url} mono /></Field>
          {#if mk.kind !== 'lmstudio' && mk.kind !== 'codex'}<Field label="API key"><Input type="password" bind:value={mk.key} /></Field>{/if}
        </div>
        {#if mk.kind === 'codex'}<div class="sm mute">Uses your ChatGPT subscription through the Codex CLI — no API key. Install it (<code>brew install codex</code>) and sign in once with <code>codex login</code>; you can also sign in from Settings → Models after connecting.</div>{/if}
        <div class="row end"><Button variant="primary" loading={mBusy === 'connect'} disabled={!mk.base_url} onclick={connectProvider}>Connect & discover models</Button></div>
        {#if found.length}
          <div class="scroll list"><table class="t"><tbody>
            {#each found as i (i.id)}<tr><td><Checkbox bind:checked={sel[i.id]} /></td><td class="hi">{i.id}</td><td><Badge tone={i.kind === 'chat' ? 'ok' : 'accent'} w={10}>{i.kind}</Badge></td><td class="dim">{(i.context / 1024).toFixed(0)}k</td><td><Led state={i.loaded ? 'ok' : 'off'} size={8} title={i.loaded ? 'loaded' : 'not loaded'} /></td><td class="mute">{i.tools ? 'tools' : ''}</td></tr>{/each}
          </tbody></table></div>
          <div class="row end"><Button variant="primary" onclick={importFound} disabled={!Object.values(sel).some(Boolean)}>Import selected</Button></div>
        {/if}
        <div class="row end"><Button variant="primary" disabled={!hasModels} onclick={() => (step = 2)}>Next →</Button></div>

      {:else if step === 2}
        <h2>About you</h2>
        <p class="dim">Atlas uses this to address you and to understand what to build for you.</p>
        <div class="grid">
          <Field label="Your name"><Input bind:value={me.user_name} /></Field>
          <Field label="Reply language" hint="e.g. Russian, English"><Input bind:value={me.language} /></Field>
          <Field label="Timezone"><Select bind:value={me.timezone} options={zones.map((z) => ({ value: z, label: z }))} searchable /></Field>
        </div>
        <div class="row end"><Button variant="ghost" onclick={() => (step = 1)}>← Back</Button><Button variant="primary" onclick={saveMe}>Next →</Button></div>

      {:else}
        <h2>Ready</h2>
        <p class="dim">Atlas is configured. A few things worth doing next (all under Settings → Integrations):</p>
        <ul class="next">
          <li><b class="hi">Telegram</b> — talk to Atlas from your phone; it can drop messages into forum topics.</li>
          <li><b class="hi">Obsidian</b> — connect your vault (iCloud is detected automatically) for note search and writing.</li>
          <li><b class="hi">Web search keys</b> — DuckDuckGo works out of the box; Yandex, AnySearch and Tavily improve results.</li>
          <li><b class="hi">Tools</b> — tools start in SAFE mode (they ask before acting); arm the ones you trust.</li>
        </ul>
        <div class="row end"><Button variant="ghost" onclick={() => (step = 2)}>← Back</Button><Button variant="primary" onclick={finish}>Enter Atlas</Button></div>
      {/if}
    </div>
  </div>
</div>

<style>
  .ov { position: fixed; inset: 0; z-index: 2000; background: radial-gradient(ellipse at 50% 30%, color-mix(in srgb, rgb(var(--rgb-fg)) 10%, #000) 0%, color-mix(in srgb, rgb(var(--rgb-fg)) 2%, #000) 75%); display: flex; }
  .dlg { width: 100%; height: 100%; background: var(--bg-1); display: flex; flex-direction: column; min-height: 0; }
  header { display: flex; align-items: center; gap: 12px; padding: 8px 12px; border-bottom: 1px solid var(--line-2); background: var(--bg-2); }
  .wm { font-weight: 700; letter-spacing: 0.34em; font-size: 17px; background: linear-gradient(90deg, var(--fg), var(--accent)); -webkit-background-clip: text; background-clip: text; color: transparent; }
  .sub { color: var(--fg-mute); text-transform: uppercase; letter-spacing: 0.14em; font-size: var(--fs-sm); }
  .steps { display: flex; border-bottom: 1px solid var(--line-2); }
  .st { flex: 1; background: none; border: 0; border-bottom: 2px solid transparent; padding: 6px 4px; color: var(--fg-mute); text-transform: uppercase; letter-spacing: 0.08em; font-size: var(--fs-sm); display: flex; align-items: center; justify-content: center; gap: 6px; }
  .st:disabled { opacity: 0.4; cursor: not-allowed; }
  .st .n { width: 17px; height: 17px; border: 1px solid currentColor; display: inline-flex; align-items: center; justify-content: center; font-size: 10px; border-radius: 50%; }
  .st.on { color: var(--fg-hi); border-bottom-color: var(--fg); text-shadow: var(--glow-sm); }
  .st.done { color: var(--fg-dim); }
  .body { padding: 18px clamp(14px, 4vw, 56px); display: flex; flex-direction: column; gap: 10px; overflow: auto; min-height: 0; flex: 1; }
  .body.narrow > :global(*) { width: 100%; max-width: 940px; margin-inline: auto; }
  header { padding: 10px clamp(14px, 4vw, 56px); }
  .steps { padding: 0 clamp(14px, 4vw, 56px); }
  .grid { display: grid; grid-template-columns: repeat(auto-fit, minmax(min(190px, 100%), 1fr)); gap: 10px; }
  .ok-box { border: 1px solid var(--line-2); background: var(--bg); padding: 6px 10px; display: flex; flex-direction: column; gap: 3px; }
  .roles { display: grid; grid-template-columns: repeat(auto-fit, minmax(min(240px, 100%), 1fr)); gap: 10px; }
  .tst { margin-top: 4px; }
  .list { max-height: 220px; border: 1px solid var(--line); }
  .next { margin: 0; padding-left: 18px; display: flex; flex-direction: column; gap: 5px; color: var(--fg-dim); }
</style>
