<script>
  import { masonry } from '../lib/masonry.js';
  import { untrack } from 'svelte';
  import { S, call, listen, toast, confirmBox, loadSetting, saveSetting, loadModels, modelOptions, ago, stamp } from '../lib/store.svelte.js';
  import Panel from '../lib/ui/Panel.svelte';
  import Tabs from '../lib/ui/Tabs.svelte';
  import Button from '../lib/ui/Button.svelte';
  import Input from '../lib/ui/Input.svelte';
  import Select from '../lib/ui/Select.svelte';
  import Switch from '../lib/ui/Switch.svelte';
  import Segmented from '../lib/ui/Segmented.svelte';
  import Badge from '../lib/ui/Badge.svelte';
  import Led from '../lib/ui/Led.svelte';
  import Modal from '../lib/ui/Modal.svelte';
  import Field from '../lib/ui/Field.svelte';
  import Textarea from '../lib/ui/Textarea.svelte';
  import NumberInput from '../lib/ui/NumberInput.svelte';
  import Checkbox from '../lib/ui/Checkbox.svelte';
  import Tags from '../lib/ui/Tags.svelte';
  import OrderedList from '../lib/ui/OrderedList.svelte';
  import Empty from '../lib/ui/Empty.svelte';
  import Icon from '../lib/ui/Icon.svelte';
  import Bar from '../lib/ui/Bar.svelte';
  import ThemePicker from '../lib/ThemePicker.svelte';

  let tab = $state('general');

  // ── general ──
  // model check: probes of what Atlas leans on (plain answers, JSON, real tool calls, staying silent), per model
  let chk = $state({ ref: 'role:chat', busy: false, report: null, err: '', saved: {} });
  const checkOpts = $derived([{ value: 'role:chat', label: 'the main (chat) model' }, { value: 'role:fast', label: 'the aux (fast) model' }, ...modelOptions('chat')]);
  async function runCheck() {
    chk.busy = true; chk.report = null; chk.err = '';
    const r = await call('llm.check', { ref: chk.ref }, { quiet: true, throw: true }).catch((e) => ({ error: e.message }));
    chk.busy = false;
    if (r?.error) chk.err = r.error; else { chk.report = r; chk.saved[chk.ref] = r; }
  }
  // which model each behind-the-scenes action uses: '' = its default, 'main' = the chat model, 'aux' = the fast model
  let modelActions = $state({ choice: {} });
  let actionCatalog = $state([]);
  const actionGroups = $derived([...new Set(actionCatalog.map((a) => a.group))].map((g) => ({ g, items: actionCatalog.filter((a) => a.group === g) })));
  function setAction(id, v) { if (v) modelActions.choice[id] = v; else delete modelActions.choice[id]; saveSetting('model_actions', modelActions, 'Saved'); }
  let gen = $state({ user_name: '', timezone: '', language: '', locale: '', planner_off: false, routing_off: false, deferred_mcp: false, chat_housekeeping_off: false });
  // personality (Settings → personality): display name + graded response-style traits + bounded freeform.
  // "balanced"/"neutral" on every axis is the built-in behaviour — the server renders no directive for it.
  const traitOptions = {
    detail: ['balanced', 'brief', 'thorough'],
    humor: ['balanced', 'never', 'often'],
    formality: ['neutral', 'casual', 'formal'],
    initiative: ['balanced', 'asked', 'proactive'],
  };
  const traitDefaults = { detail: 'balanced', humor: 'balanced', formality: 'neutral', initiative: 'balanced' };
  let pers = $state({ name: 'Atlas', traits: { ...traitDefaults }, extra: '' });
  let ctx = $state({ compact_at: 0.8, target: 0.2 });
  let mem = $state({ process_every_s: 300, raw_batch: 40, reflect_off: false, reflect_after: 8, auto_merge_off: false, hints: '', process_min: 6, entities_off: false, entities_after: 8, analyze_off: false, analyze_after: 12, synth_off: false, synth_after: 6, bookmarks_off: false, digest_off: false, digest_days: 7, verify_off: false, auto_ingest_off: false, dream_off: false });
  let rt = $state({ llm_concurrency: 4 });
  let el = $state({ api_key: '', voice_id: '', model_id: 'eleven_flash_v2_5', monthly_cap: 8000, confirm_over: 600, image_model: 'gemini-2.5-flash-image' });
  let syn = $state({ url: '', account: '', password: '', volume: 'volume1', webdav_url: '', insecure_tls: true, allow_private: true, timeout_seconds: 30 });
  let jac = $state({ url: '', api_key: '', timeout_seconds: 0, indexer_timeout_seconds: 0, allow_private: true });
  let rut = $state({ base_url: '', username: '', password: '', timeout_seconds: 0, allow_private: false });
  let fsolv = $state({ url: '', timeout_seconds: 0, allow_private: true });
  let acfS = $state({ disabled: false, engines: '', user_agent: '', clearance_ttl: 0, solve_timeout: 0, cdp_timeout: 0, cdp_url: '', llm_url: '', llm_model: '', llm_key: '' });
  let opds = $state({ url: '', username: '', password: '', insecure_tls: false, allow_private: true, timeout_seconds: 20 });
  // secret cards: named credentials the agent references (secret:<name>) but never sees. The list
  // RPC is masked by construction — a Card carries no value — so the UI cannot show one either;
  // editing a card means replacing its value, never reading it back.
  let cards = $state([]);
  let cardForm = $state({ name: '', description: '', secret: '', edit: false });
  async function loadCards() { cards = (await call('secret.list', {}, { quiet: true })) || []; }
  async function saveCard() {
    await call('secret.save', { name: cardForm.name, description: cardForm.description, secret: cardForm.secret }, { throw: true });
    toast(cardForm.edit ? 'Card updated' : 'Card saved');
    cardForm = { name: '', description: '', secret: '', edit: false };
    await loadCards();
  }
  function editCard(c) { cardForm = { name: c.name, description: c.description, secret: '', edit: true }; }
  async function delCard(c) {
    if (!(await confirmBox({ title: 'Delete card', text: `Delete “${c.name}”? The agent will no longer be able to use it.`, ok: 'Delete' }))) return;
    await call('secret.delete', { name: c.name }, { throw: true });
    toast('Card deleted');
    await loadCards();
  }
  let lfm = $state({ api_key: '' });
  let dw = $state({ enabled: false, interval_seconds: 300, moves_enabled: false, rules: [] });
  let els = $state(null); // plan and credits
  let voices = $state([]);
  let cal = $state(null); // result of the Calendar & Reminders access check
  let calBusy = $state(false);
  let shortcuts = $state(null);
  let ret = $state({ logs_days: 14, tasks_days: 30, task_statuses: ['done', 'failed', 'cancelled'] });
  const retStatuses = ['done', 'failed', 'cancelled', 'partial'];
  const toggleRetStatus = (s, on) => { const cur = new Set(ret.task_statuses || []); on ? cur.add(s) : cur.delete(s); ret.task_statuses = [...cur]; };
  let gr = $state({ code_review_off: false, tool_repeat_warn: 3, tool_repeat_abort: 5, text_repeat_abort: 2, tool_fail_warn: 3, tool_fail_block: 6, stall_off: false, stall_min: 20, autonomous_boost_pct: 50, autonomous_max_iterations: 60, chat_max_iterations: 0, task_token_warn: 700000, task_token_max: 1200000 });
  // subtasks: whether Atlas may fork short-lived sub-runs of itself, and how far (settings key "subtasks")
  let sub = $state({ enabled: true, max_per_run: 3, max_depth: 1 });
  let nf = $state({ ask: { show: true, external: false }, error: { show: true, external: true }, connection: { show: true, external: false } });
  let cleaning = $state(false);
  // Clean up now runs the retention sweep without waiting for the hourly tick; non-zero days
  // override the configured retention for this one run (0 = as configured, save the edit first).
  async function cleanNow(logsDays = 0, tasksDays = 0) {
    cleaning = true;
    const r = await call('maint.cleanup', { logs_days: logsDays, tasks_days: tasksDays });
    cleaning = false;
    if (r) toast(r.summary || `Removed ${r.logs} log entries, ${r.tasks} tasks, ${r.sessions} sessions`);
  }
  let sweep = $state({ logs: 0, tasks: 0 }); // the Maintenance card's one-off day overrides
  // the resets are double-guarded: this dialog lists what survives and unlocks only once RESET is typed
  let reset = $state(null); // { scope, confirm, busy } while the dialog is open
  let resetOpen = $state(false);
  function openReset(scope) { reset = { scope, confirm: '', busy: false }; resetOpen = true; }
  async function doReset() {
    reset.busy = true;
    const ok = await call('maint.reset', { scope: reset.scope });
    reset.busy = false;
    if (!ok) return; // the error was toasted; the dialog stays open to retry or cancel
    resetOpen = false;
    toast(reset.scope === 'all' ? 'Erased — like a fresh install' : 'Produced data erased — keys and integrations kept');
    // nothing else to reset here: the server cancels running work, re-seeds and re-emits status
  }
  const zones = (() => { try { return Intl.supportedValuesOf('timeZone'); } catch { return ['UTC']; } })();
  const zoneOpts = [{ value: '', label: '(system)' }, ...zones.map((z) => ({ value: z, label: z }))];
  // Effects must not read the state they later assign, or they re-run forever: untrack the loads.
  $effect(() => {
    untrack(() => {
      loadSetting('general', gen).then((v) => (gen = v));
      loadSetting('personality', pers).then((v) => { v.traits = { ...traitDefaults, ...(v.traits || {}) }; v.extra ??= ''; pers = v; });
      loadSetting('model_checks', { checks: {} }).then((v) => (chk.saved = v.checks || {}));
      loadSetting('model_actions', { choice: {} }).then((v) => (modelActions = { choice: v.choice || {} }));
      call('models.actions', {}, { quiet: true }).then((r) => (actionCatalog = r || []));
      loadSetting('context', ctx).then((v) => (ctx = v));
      loadSetting('memory', mem).then((v) => {
        // 0 means "use the built-in default" on the server; show the real number instead
        for (const [k, d] of Object.entries({ process_min: 6, reflect_after: 8, analyze_after: 12, synth_after: 6, entities_after: 8, digest_days: 7 })) if (!v[k]) v[k] = d;
        mem = v;
      });
      loadSetting('runtime', rt).then((v) => (rt = v));
      loadSetting('elevenlabs', el).then((v) => (el = v));
      loadSetting('synology', syn).then((v) => (syn = v));
      loadSetting('jackett', jac).then((v) => (jac = v));
      loadSetting('rutracker', rut).then((v) => (rut = v));
      loadSetting('flaresolverr', fsolv).then((v) => (fsolv = v));
      loadSetting('acf', acfS).then((v) => { v.engines = (v.engines || []).join(', '); acfS = v; });
      loadSetting('opds', opds).then((v) => (opds = v));
      loadSetting('lastfm', lfm).then((v) => (lfm = v));
      loadSetting('download_watch', dw).then((v) => {
        if (!v.interval_seconds) v.interval_seconds = 300; // 0 = the server's default of 300
        if (!v.rules) v.rules = [];
        dw = v;
      });
      loadSetting('retention', ret).then((v) => (ret = v));
      loadSetting('guardrails', gr).then((v) => (gr = v));
      loadSetting('subtasks', sub).then((v) => {
        // 0 means "use the built-in default" on the server; show the real number instead
        if (!v.max_per_run) v.max_per_run = 3;
        if (!v.max_depth) v.max_depth = 1;
        sub = v;
      });
      loadSetting('notifications', nf).then((v) => (nf = v));
    });
  });

  // ── models ──
  let provs = $state([]);
  let presets = $state({});
  let models = $state([]);
  let lists = $state([]);
  let roles = $state({ chat: '', fast: '', embedding: '' });
  let testing = $state({});
  const kinds = ['openai', 'lmstudio', 'gemini', 'grok', 'openrouter', 'custom'];
  async function loadLLM() {
    const p = await call('providers.list', {}, { quiet: true });
    if (p) { provs = p.providers || []; presets = p.presets || {}; provs.forEach((x) => { newKey[x.id] ||= { label: '', api_key: '' }; }); }
    models = (await call('models.list', {}, { quiet: true })) || [];
    lists = (await call('lists.list', {}, { quiet: true })) || [];
    roles = (await call('roles.get', {}, { quiet: true })) || roles;
    loadModels();
  }
  $effect(() => { loadLLM(); });
  const provName = (id) => provs.find((p) => p.id === id)?.name || '?';
  const chatOpts = $derived([{ value: '', label: '(first available)' }, ...modelOptions('chat')]);
  const embOpts = $derived([{ value: '', label: '(none — lexical search only)' }, ...modelOptions('embedding')]);

  async function setRole(r, v) { roles[r] = v || ''; await call('roles.set', $state.snapshot(roles)); loadModels(); }
  async function testRole(r) {
    testing[r] = { busy: true };
    const res = await call('llm.test', { ref: 'role:' + r, kind: r === 'embedding' ? 'embedding' : 'chat' }, { quiet: true, throw: true }).catch((e) => ({ error: e.message }));
    testing[r] = res.error ? { err: res.error } : { ok: r === 'embedding' ? `dim ${res.dim} · ${res.ms} ms` : `${res.model} → “${res.reply}” · ${res.ms} ms` };
  }

  let pOpen = $state(false);
  let prov = $state(null);
  let newKey = $state({});
  async function saveProv() { if (await call('providers.save', $state.snapshot(prov))) { pOpen = false; loadLLM(); } }
  async function delProv(p) { if (await confirmBox({ title: 'Delete provider', text: `${p.name} with its keys and models?`, ok: 'Delete', danger: true })) { await call('providers.delete', { id: p.id }); loadLLM(); } }
  async function addKey(p) {
    const k = newKey[p.id] || {};
    if (!k.api_key && p.kind !== 'lmstudio' && p.kind !== 'custom') return toast('Enter a key', 'warn');
    if (await call('keys.save', { provider_id: p.id, label: k.label || '', api_key: k.api_key || '', enabled: true, priority: p.keys?.length || 0 })) { newKey[p.id] = { label: '', api_key: '' }; loadLLM(); }
  }
  async function saveKey(k) { await call('keys.save', { id: k.id, provider_id: k.provider_id, label: k.label, api_key: '', enabled: k.enabled, priority: k.priority }); loadLLM(); }
  async function delKey(k) { await call('keys.delete', { id: k.id }); loadLLM(); }

  // discover
  let dOpen = $state(false);
  let disc = $state({ provider: null, items: [], busy: false, sel: {} });
  async function discover(p) {
    disc = { provider: p, items: [], busy: true, sel: {} };
    dOpen = true;
    const items = await call('providers.discover', { provider_id: p.id });
    disc.busy = false;
    if (!items) { dOpen = false; return; }
    const have = new Set(models.map((m) => m.name));
    disc.items = items.map((i) => ({ ...i, have: have.has(i.id) }));
    disc.items.filter((i) => !i.have && i.loaded).forEach((i) => (disc.sel[i.id] = true)); // preselect what is already loaded
  }
  async function importSel() {
    const items = disc.items.filter((i) => disc.sel[i.id] && !i.have).map(({ id, kind, context, tools, vision }) => ({ id, kind, context, tools, vision }));
    const n = await call('models.import', { provider_id: disc.provider.id, items });
    if (n !== undefined) { toast(`${n} models imported`); dOpen = false; loadLLM(); }
  }

  // models
  let mOpen = $state(false);
  let mdl = $state(null);
  async function saveModel() { if (await call('models.save', $state.snapshot(mdl))) { mOpen = false; loadLLM(); } }
  async function delModel(m) { if (await confirmBox({ title: 'Delete model', text: m.name, ok: 'Delete', danger: true })) { await call('models.delete', { id: m.id }); loadLLM(); } }

  // lists
  let lOpen = $state(false);
  let lst = $state(null);
  async function saveList() { if (await call('lists.save', $state.snapshot(lst))) { lOpen = false; loadLLM(); } }
  async function delList(l) { if (await confirmBox({ title: 'Delete list', text: l.name, ok: 'Delete', danger: true })) { await call('lists.delete', { id: l.id }); loadLLM(); } }
  const listModelOpts = $derived(models.filter((m) => m.kind === (lst?.kind || 'chat')).map((m) => ({ value: m.name, label: m.name })));

  // ── web ──
  let web = $state({ search_order: [], tavily_key: '', yandex_key: '', yandex_folder: '', yandex_region: '', anysearch_key: '', anysearch_url: '', flaresolverr_url: '', translate_key: '', user_agent: '', allow_private: false, guard_off: false, guard_model_off: false });
  let wprov = $state([]);
  let wq = $state('');
  let wres = $state(null);
  async function loadWeb() {
    const r = await call('web.providers', {}, { quiet: true });
    if (r) { web = { ...web, ...r.config }; wprov = r.providers; }
  }
  $effect(() => { loadWeb(); });
  const wlabels = $derived(Object.fromEntries(wprov.map((p) => [p.id, p.label + (p.available ? '' : ' (no key)')])));
  async function saveWeb() { if (await saveSetting('web', web, 'Web settings saved')) loadWeb(); }
  async function testSearch() { wres = null; wres = (await call('web.search', { query: wq || 'personal assistant' })) || { error: true }; }

  // ── integrations ──
  let tg = $state({ enabled: false, token: '', owner_id: 0, group_id: 0, pair_code: '', mirror_notices: true, interims: true });
  let tgs = $state(null);
  let dc = $state({ enabled: false, token: '', mirror_notices: true });
  let dcs = $state(null);
  let obs = $state({ vault_path: '' });
  let vaults = $state([]);
  let mac = $state({ notifications: true, sound: 'Glass' });
  let br = $state({ headless: true, remote_url: '', chrome_bin: '' });
  let brs = $state(null);
  let fs = $state({ write_roots: [], read_deny: [] });
  let btest = $state(null);
  const sounds = ['Glass', 'Ping', 'Pop', 'Tink', 'Submarine', 'Hero', 'Funk', 'Basso', ''].map((s) => ({ value: s, label: s || '(silent)' }));
  async function loadInt() {
    tg = await loadSetting('telegram', { ...tg, mirror_notices: true, interims: true });
    tgs = await call('telegram.status', {}, { quiet: true });
    dc = await loadSetting('discord', { ...dc, mirror_notices: true });
    dcs = await call('discord.status', {}, { quiet: true });
    obs = await loadSetting('obsidian', obs);
    mac = await loadSetting('macos', mac);
    br = await loadSetting('browser', br);
    brs = await call('browser.status', {}, { quiet: true });
    fs = await loadSetting('fs', fs);
  }
  $effect(() => { if (tab === 'integrations') untrack(() => { loadInt(); loadEl(); }); });
  $effect(() => { if (tab === 'secrets') untrack(loadCards); });
  $effect(() => listen('status', () => { if (tab === 'integrations') { call('telegram.status', {}, { quiet: true }).then((r) => r && (tgs = r)); call('discord.status', {}, { quiet: true }).then((r) => r && (dcs = r)); } }));
  // topics the bot made in the group: delete one, or clear the ones nothing posts to any more
  const reloadTg = async () => { tgs = (await call('telegram.status', {}, { quiet: true })) || tgs; };
  async function removeTopic(t, forget = false) {
    try {
      await call('telegram.topic_delete', { chat_id: t.chat_id, thread_id: t.thread_id, forget_only: forget }, { quiet: true, throw: true });
      await reloadTg();
      return true;
    } catch (e) {
      if (!forget && (await confirmBox({ title: 'Telegram did not delete it', text: `${e.message}\n\nForget “${t.name}” in this list anyway? It stays in the group.`, ok: 'Forget it' }))) return removeTopic(t, true);
      return false;
    }
  }
  async function delTopic(t) {
    if (await confirmBox({ title: 'Delete topic', text: `Delete “${t.name}” in the Telegram group, with everything in it? If something still posts there, the topic is simply created again.`, ok: 'Delete', danger: true })) {
      if (await removeTopic(t)) toast('Topic deleted');
    }
  }
  async function tidyTopics() {
    const list = (await call('telegram.topics_unused', {}, { quiet: true })) || [];
    if (!list.length) return toast('Every topic is still in use');
    const names = list.slice(0, 12).map((t) => '• ' + t.name).join('\n') + (list.length > 12 ? `\n… and ${list.length - 12} more` : '');
    if (!(await confirmBox({ title: 'Remove unused topics', text: `${list.length} topic${list.length === 1 ? '' : 's'} that nothing posts to:\n${names}\n\nDelete them in Telegram?`, ok: 'Delete', danger: true }))) return;
    let n = 0;
    for (const t of list) if (await removeTopic(t)) n++;
    if (n) toast(`${n} topic${n === 1 ? '' : 's'} removed`);
  }
  async function saveTg() { await saveSetting('telegram', tg, 'Telegram settings saved'); setTimeout(async () => (tgs = await call('telegram.status', {}, { quiet: true })), 1500); }
  async function testTg() { const u = await call('telegram.test', { token: tg.token }); if (u) toast(`Bot OK: @${u}`); }
  async function pair() { const c = await call('telegram.pair'); if (c) { tg.pair_code = c; tgs = await call('telegram.status', {}, { quiet: true }); } }
  async function unpair() { if (await call('telegram.unpair')) { tgs = await call('telegram.status', {}, { quiet: true }); toast('Unpaired'); } }
  // discord: the second reach channel (token, pairing, notices channel and its threads)
  async function saveDc() { await saveSetting('discord', dc, 'Discord settings saved'); setTimeout(async () => (dcs = await call('discord.status', {}, { quiet: true })), 1500); }
  async function testDc() { const u = await call('discord.test', { token: dc.token }); if (u) toast(`Bot OK: @${u}`); }
  async function pairDc() { const c = await call('discord.pair'); if (c) { dcs = await call('discord.status', {}, { quiet: true }); toast(`Code: ${c}`); } }
  async function unpairDc() { if (await call('discord.unpair')) { dcs = await call('discord.status', {}, { quiet: true }); toast('Unpaired'); } }
  async function delDcTopic(t) {
    if (await confirmBox({ title: 'Delete thread', text: `Delete “${t.name}” in Discord, with everything in it? If something still posts there, the thread is simply opened again.`, ok: 'Delete', danger: true })) {
      await call('discord.topic_delete', { thread_id: t.thread_id }, { quiet: true });
      dcs = await call('discord.status', {}, { quiet: true });
    }
  }
  async function detectVaults() { vaults = (await call('obsidian.detect', {})) || []; if (!vaults.length) toast('No vaults found — enter the path manually', 'warn'); }
  async function setVault(p) { const r = await call('obsidian.set', { path: p }); if (r) { obs.vault_path = p; toast(p ? 'Vault connected and registered for semantic search' : 'Vault disconnected'); } }
  async function testMac() { if (await call('macos.test')) toast('Notification sent'); }
  async function loadEl(key = '') {
    els = await call('elevenlabs.status', { key }, { quiet: true });
    if (els?.ok) voices = (await call('elevenlabs.voices', { key }, { quiet: true })) || [];
  }
  async function checkCal() {
    calBusy = true;
    cal = await call('calendar.check', {}, { quiet: true, timeout: 120000 });
    calBusy = false;
  }
  async function listShortcuts() { shortcuts = (await call('shortcuts.list', {}, { quiet: true })) || []; }
  async function saveEl() { if (await saveSetting('elevenlabs', el, 'ElevenLabs settings saved')) loadEl(); }
  async function saveSyn() { await saveSetting('synology', syn, 'Synology settings saved'); }
  async function saveJac() { await saveSetting('jackett', jac, 'Jackett settings saved'); }
  async function saveRut() { await saveSetting('rutracker', rut, 'Rutracker settings saved'); }
  async function saveFs() { await saveSetting('flaresolverr', fsolv, 'FlareSolverr settings saved'); }
  async function saveAcf() {
    const payload = { ...acfS, engines: acfS.engines.split(',').map((s) => s.trim()).filter(Boolean) };
    await saveSetting('acf', payload, 'acf settings saved');
  }
  async function saveOpds() { await saveSetting('opds', opds, 'OPDS settings saved'); }
  async function saveLfm() { await saveSetting('lastfm', lfm, 'Last.fm settings saved'); }
  async function saveDw() { await saveSetting('download_watch', dw, 'Download watcher settings saved'); }
  async function savePers() { await saveSetting('personality', pers, 'Personality saved'); }
  // the get-to-know-you interview, user-triggered — the same one first-run setup queues by itself
  let teachBusy = $state(false);
  async function teach() {
    teachBusy = true;
    const r = await call('onboarding.interview', {});
    teachBusy = false;
    if (r) toast('Interview started — watch for the questions at the top of the page');
  }
  function addDwRule() { dw.rules = [...dw.rules, { pattern: '', destination: '', enabled: true }]; }
  function delDwRule(i) { dw.rules = dw.rules.filter((_, j) => j !== i); }
  const creditLeft = $derived(els?.ok ? Math.max(0, els.limit - els.used) : 0);
  const voiceOpts = $derived([{ value: '', label: '(first available voice)' }, ...voices.map((v) => ({ value: v.id, label: v.name, hint: [v.labels?.gender, v.labels?.accent, v.labels?.use_case].filter(Boolean).join(' · ') }))]);
  const elModels = [{ value: 'eleven_flash_v2_5', label: 'Flash v2.5 — 0.5 credit/char, fast, 32 languages' }, { value: 'eleven_multilingual_v2', label: 'Multilingual v2 — 1 credit/char, richer' }, { value: 'eleven_turbo_v2_5', label: 'Turbo v2.5 — 0.5 credit/char' }];
  async function saveBrowser() { await saveSetting('browser', br, 'Browser settings saved'); brs = await call('browser.status', {}, { quiet: true }); }
  async function testBrowser() { btest = { busy: true }; const r = await call('browser.test', { url: 'https://example.com' }, { quiet: true, throw: true }).catch((e) => ({ error: e.message })); btest = r.error ? { err: r.error } : { ok: `“${r.title}” · ${r.bytes} bytes · ${r.ms} ms` }; brs = await call('browser.status', {}, { quiet: true }); }
  const stLed = (s) => ({ ok: 'ok', error: 'error', standby: 'standby', warn: 'warn', off: 'off' })[s] || 'off';

  // ── logs ──
  let logs = $state([]);
  let level = $state('');
  async function loadLogs() { logs = (await call('logs.list', { limit: 300, level }, { quiet: true })) || []; }
  $effect(() => { if (tab === 'logs') { level; untrack(loadLogs); } });
  const lvl = { info: 'dim', warn: 'warn', error: 'err' };
</script>

<div class="pg">
  <Tabs tabs={[{ id: 'general', label: 'General' }, { id: 'models', label: 'Models' }, { id: 'web', label: 'Web' }, { id: 'integrations', label: 'Integrations' }, { id: 'secrets', label: 'Secrets' }, { id: 'context', label: 'Advanced' }, { id: 'notify', label: 'Notifications' }, { id: 'logs', label: 'Logs' }]} bind:active={tab} />
  <div class="body scroll">
    {#if tab === 'general'}
      <div class="masonry" use:masonry style="--mw:380px">
        <Panel title="You">
          <Field label="Name"><Input bind:value={gen.user_name} placeholder="how agents address you" /></Field>
          <Field label="Reply language" hint="preferred language for replies, free text (e.g. Russian, English)"><Input bind:value={gen.language} /></Field>
          <Field label="Timezone" hint="reminders and Atlas's clock"><Select bind:value={gen.timezone} options={zoneOpts} searchable /></Field>
          <Checkbox checked={!gen.planner_off} onchange={(v) => (gen.planner_off = !v)} label="plan messages first — classify work and show a short plan before Atlas starts" />
          <Checkbox checked={gen.deferred_mcp} onchange={(v) => (gen.deferred_mcp = v)} label="load assigned MCP tool schemas on demand (experimental; requires reliable tool search)" />
          <Checkbox checked={!gen.routing_off} onchange={(v) => (gen.routing_off = !v)} label="route clear topics from Main to an existing or new chat — messages in other chats stay where you wrote them" />
          <Checkbox checked={!gen.chat_housekeeping_off} onchange={(v) => (gen.chat_housekeeping_off = !v)} label="tidy chats — once a day suggest merging two chats about one subject, moving off-topic messages to a chat of their own, archiving a stale chat or renaming one that drifted (nothing happens until you agree)" />
          <div class="row"><Button variant="primary" onclick={() => saveSetting('general', gen, 'Saved')}>Save</Button></div>
        </Panel>
        <Panel title={S.status?.name || 'Atlas'}>
          <Field label="Name" hint="how Atlas introduces itself to you (its internal name stays Atlas)"><Input bind:value={pers.name} placeholder="Atlas" /></Field>
          <div class="two">
            <Field label="Detail" hint="brief — answer first, tight; thorough — reasoning and caveats"><Select bind:value={pers.traits.detail} options={traitOptions.detail} /></Field>
            <Field label="Humor" hint="never — strictly business; often — a light touch welcome"><Select bind:value={pers.traits.humor} options={traitOptions.humor} /></Field>
            <Field label="Formality" hint="casual — plain colleague phrasing; formal — polished, no slang"><Select bind:value={pers.traits.formality} options={traitOptions.formality} /></Field>
            <Field label="Initiative" hint="asked — exactly what was asked, no add-ons; proactive — suggests next steps, flags problems"><Select bind:value={pers.traits.initiative} options={traitOptions.initiative} /></Field>
          </div>
          <Field label="Anything else" hint="freeform notes on how it should respond — 256 characters max"><Textarea bind:value={pers.extra} rows={2} mono={false} maxlength="256" placeholder="e.g. calm and direct, occasional dry humor, no filler" /></Field>
          <div class="row"><Button variant="primary" onclick={savePers}>Save</Button></div>
          <hr />
          <div class="sm mute">Teach it about yourself: a short interview — your tech, how you want watch-and-listen handled, how to reach you, hard limits. The answers become memory facts and can be updated any time by running it again.</div>
          <div class="row"><Button loading={teachBusy} onclick={teach}>Teach Atlas about yourself</Button></div>
        </Panel>
        <Panel title="Theme">
          <ThemePicker />
          <div class="sm mute">Applies at once and is remembered on this device (the phone and the Mac can differ).</div>
        </Panel>
        <Panel title="System">
          <div class="kv"><span>Database</span><b>{S.status?.leds?.find((l) => l.id === 'db')?.detail || '—'}</b></div>
          <div class="kv"><span>Version</span><b>{S.status?.version}</b></div>
          <div class="sm mute">Everything here is stored in PostgreSQL; only the connection string lives in <code>~/.atlas/config.json</code>.</div>
        </Panel>
      </div>
    {:else if tab === 'models'}
      <div class="panels">
      <Panel title="Model check">
        <div class="sm mute">Tries a model on what Atlas relies on — a plain answer, valid JSON, a real tool call (not one written out as text) and staying silent when told to — and says what it is fit for. It takes up to a minute or two on a local model.</div>
        <div class="row wrap gap-8" style="margin-top:6px">
          <div class="grow"><Select bind:value={chk.ref} options={checkOpts} searchable /></div>
          <Button variant="primary" loading={chk.busy} onclick={runCheck}>Check</Button>
        </div>
        {#if chk.err}<div class="err sm">{chk.err}</div>{/if}
        {#if chk.report}
          {@const r = chk.report}
          <div class="verdict" class:bad={r.role === 'none'}><b>{r.model}</b> — {r.verdict}</div>
          {#each r.probes as p (p.id)}
            <div class="row wrap gap-8 actrow"><span class={p.ok ? 'ok' : 'err'}>{p.ok ? '✓' : '✗'}</span><span class="grow">{p.label}{#if p.note}<span class="mute sm"> — {p.note}</span>{/if}</span><span class="mute sm">{(p.ms / 1000).toFixed(1)} s</span></div>
          {/each}
          <div class="sm mute">context window {r.window?.toLocaleString?.() || r.window} tokens{#if r.tokens_per_sec} · about {Math.round(r.tokens_per_sec)} tokens/s{/if}</div>
        {/if}
        {#if Object.keys(chk.saved).length}
          <div class="gk" style="margin-top:8px">last checks</div>
          {#each Object.entries(chk.saved) as [ref, r] (ref)}
            <div class="sm"><b>{r.model || ref}</b> <span class="mute">({ref}, {ago(r.at)})</span> — {r.verdict}</div>
          {/each}
        {/if}
      </Panel>
      <Panel title="Model roles">
        <div class="roles">
          {#each [['chat', 'Chat model', 'default for every agent (each agent can override)', chatOpts], ['fast', 'Fast model', 'summaries, extraction, tool selection, judging — small & cheap', chatOpts], ['embedding', 'Embedding model', 'memory & semantic search', embOpts]] as [r, label, hint, opts]}
            <div class="role">
              <Field {label} {hint}><Select value={roles[r]} options={opts} onchange={(v) => setRole(r, v)} searchable /></Field>
              <div class="tst"><Button size="sm" loading={testing[r]?.busy} onclick={() => testRole(r)}>Test</Button>
                {#if testing[r]?.ok}<span class="sm hi">✔ {testing[r].ok}</span>{/if}{#if testing[r]?.err}<span class="sm err">✗ {testing[r].err}</span>{/if}</div>
            </div>
          {/each}
        </div>
      </Panel>

      <div class="wide">
      <Panel title="Providers & keys">
        {#snippet right()}<Button size="sm" variant="ghost" onclick={() => { prov = { id: 0, name: '', kind: 'openai', base_url: presets.openai || '', enabled: true }; pOpen = true; }}><Icon name="plus" size={11} /> Provider</Button>{/snippet}
        {#each provs as p (p.id)}
          <div class="prov">
            <div class="row"><Led state={p.enabled ? 'ok' : 'off'} size={8} /><span class="hi">{p.name}</span><Badge tone="accent">{p.kind}</Badge><span class="sm mute ellipsis grow">{p.base_url}</span>
              <Button size="sm" variant="primary" onclick={() => discover(p)}>Discover models</Button><Button size="sm" variant="ghost" onclick={() => { prov = { ...p }; pOpen = true; }}>Edit</Button><Button size="sm" variant="ghost" onclick={() => delProv(p)}><Icon name="trash" size={11} /></Button></div>
            {#if p.keys?.length}
              <table class="t keys"><tbody>
                {#each p.keys as k (k.id)}
                  <tr><td class="mute">{k.label || 'key'}</td><td class="dim">{k.masked || '(keyless)'}</td><td><Switch bind:checked={k.enabled} onchange={() => saveKey(k)} /></td>
                    <td class="mute sm">prio {k.priority}</td><td class="sm {k.last_error ? 'err' : 'mute'}" title={k.last_error}>{k.cooldown_until && new Date(k.cooldown_until) > new Date() ? '⏸ cooling down' : k.last_error ? 'last call failed' : `${k.uses} calls`}</td>
                    <td class="end"><Button size="sm" variant="ghost" onclick={() => delKey(k)}><Icon name="x" size={10} /></Button></td></tr>
                {/each}
              </tbody></table>
            {/if}
            {#if newKey[p.id]}
              <div class="row addkey">
                <div class="k1"><Input size="sm" bind:value={newKey[p.id].label} placeholder="label" /></div>
                <div class="grow"><Input size="sm" type="password" bind:value={newKey[p.id].api_key} placeholder={p.kind === 'lmstudio' || p.kind === 'custom' ? 'API key (optional)' : 'API key — several keys give automatic fallback'} /></div>
                <Button size="sm" onclick={() => addKey(p)}>Add key</Button>
              </div>
            {/if}
          </div>
        {:else}<Empty>no providers — add OpenAI, Gemini, Grok, OpenRouter, LM Studio or any OpenAI-compatible endpoint</Empty>{/each}
      </Panel>
      </div>

      <div class="wide">
      <Panel title="Models" flush>
        {#snippet right()}<Button size="sm" variant="ghost" onclick={() => { mdl = { id: 0, name: '', provider_id: provs[0]?.id || 0, model_id: '', kind: 'chat', context_window: 32768, supports_tools: true, vision: true, max_output: 0 }; mOpen = true; }}><Icon name="plus" size={11} /> Model</Button>{/snippet}
        <div class="scroll" style="max-height:300px"><table class="t">
          <thead><tr><th>Name</th><th>Provider</th><th>Model id</th><th>Kind</th><th>Context</th><th>Tools</th><th>Sees images</th><th></th></tr></thead>
          <tbody>
            {#each models as m (m.id)}
              <tr><td class="hi">{m.name}</td><td class="dim">{provName(m.provider_id)}</td><td class="mute ellipsis" style="max-width:220px">{m.model_id}</td><td><Badge tone={m.kind === 'chat' ? 'ok' : 'accent'} w={10}>{m.kind}</Badge></td>
                <td class="dim">{(m.context_window / 1024).toFixed(0)}k</td><td>{m.supports_tools ? '✔' : '—'}</td><td>{m.kind === 'chat' ? (m.vision ? '✔' : '—') : ''}</td>
                <td class="end nowrap"><Button size="sm" variant="ghost" onclick={() => { mdl = { ...m }; mOpen = true; }}>Edit</Button><Button size="sm" variant="ghost" onclick={() => delModel(m)}><Icon name="trash" size={11} /></Button></td></tr>
            {:else}<tr><td colspan="8"><Empty>no models — use “Discover models” on a provider</Empty></td></tr>{/each}
          </tbody></table></div>
      </Panel>
      </div>

      <div class="wide">
      <Panel title="Fallback lists">
        {#snippet right()}<Button size="sm" variant="ghost" onclick={() => { lst = { id: 0, name: '', kind: 'chat', models: [] }; lOpen = true; }}><Icon name="plus" size={11} /> List</Button>{/snippet}
        <div class="sm mute">A list is an ordered chain: if the first model or all its keys fail, the next is tried. Use a list name anywhere a model is chosen (roles, agents).</div>
        {#each lists as l (l.id)}
          <div class="row"><span class="hi">⛓ {l.name}</span><Badge tone="mute">{l.kind}</Badge><span class="sm dim grow ellipsis">{l.models.join(' → ')}</span><Button size="sm" variant="ghost" onclick={() => { lst = structuredClone($state.snapshot(l)); lOpen = true; }}>Edit</Button><Button size="sm" variant="ghost" onclick={() => delList(l)}><Icon name="trash" size={11} /></Button></div>
        {/each}
      </Panel>
      </div>

      <div class="wide">
      <Panel title="Which model does what" id="model-actions" collapsible open={false}>
        <div class="sm mute">What Atlas asks a model to do behind the scenes: “main” is the chat model, “aux” the fast one, “default” is Atlas's own choice. An agent's own answers use the model on its profile.</div>
        <div class="acts">
          {#each actionGroups as grp (grp.g)}
            <div class="gk">{grp.g}</div>
            {#each grp.items as a (a.id)}
              <div class="actrow">
                <span class="grow ellipsis" title={a.label}>{a.label}</span>
                <Segmented size="sm" value={modelActions.choice[a.id] || ''} options={[{ value: '', label: `default (${a.default})` }, { value: 'main', label: 'main' }, { value: 'aux', label: 'aux' }]} onchange={(v) => setAction(a.id, v)} />
              </div>
            {/each}
          {/each}
        </div>
      </Panel>
      </div>
      </div>
    {:else if tab === 'web'}
      <div class="masonry" use:masonry style="--mw:380px">
        <Panel title="Search providers (fallback order)">
          <OrderedList bind:value={web.search_order} options={wprov.map((p) => p.id)} labels={wlabels} addLabel="add provider…" />
          <div class="sm mute">The first provider that answers wins. DuckDuckGo needs no key.</div>
          <h4>Yandex Search API</h4>
          <div class="two"><Field label="API key"><Input type="password" bind:value={web.yandex_key} /></Field><Field label="Folder id"><Input bind:value={web.yandex_folder} /></Field></div>
          <Field label="Region id" hint="e.g. 225 = Russia (optional)"><Input bind:value={web.yandex_region} /></Field>
          <h4>AnySearch</h4>
          <div class="two"><Field label="API key"><Input type="password" bind:value={web.anysearch_key} /></Field><Field label="Base URL" hint="optional"><Input bind:value={web.anysearch_url} placeholder="https://api.anysearch.com" /></Field></div>
          <h4>Tavily</h4>
          <Field label="API key"><Input type="password" bind:value={web.tavily_key} /></Field>
        </Panel>
        <Panel title="Fetching & extraction">
          <Field label="FlareSolverr URL" hint="solves anti-bot walls for web_fetch (optional; empty = use the default http://127.0.0.1:8191 automatically when its container is running)"><Input bind:value={web.flaresolverr_url} placeholder="http://127.0.0.1:8191" /></Field>
          <Field label="User agent" hint="empty = a current Safari UA"><Input bind:value={web.user_agent} /></Field>
          <Switch bind:checked={web.allow_private} label="allow fetching localhost / LAN addresses" tone="attn" />
          <Switch checked={!web.guard_off} onchange={(v) => (web.guard_off = !v)} label="guard web searches: cut private details (addresses, emails, keys) out of a query, refuse repeats and runaway search runs" />
          {#if !web.guard_off}<Switch checked={!web.guard_model_off} onchange={(v) => (web.guard_model_off = !v)} label="…and ask the model, in one word, whether each search is worth making (SEARCH / REWRITE / PRIVATE / SKIP) — a private query is rewritten, one that only your own data can answer is held back" />{/if}
          <div class="sm mute">Blocked by default so a web page cannot steer an agent at your local network.</div>
        </Panel>
        <Panel title="Language tools">
          <Field label="Google Cloud Translation API key" hint="for the lexicon_get tool; without it the fast model translates"><Input type="password" bind:value={web.translate_key} /></Field>
        </Panel>
        <Panel title="Test search">
          <div class="row"><div class="grow"><Input bind:value={wq} placeholder="query" onenter={testSearch} /></div><Button onclick={testSearch}>Search</Button></div>
          {#if wres?.results}<div class="sm hi">via {wres.provider}</div>{#each wres.results as r}<div class="sm"><a href={r.url} target="_blank" rel="noopener noreferrer">{r.title}</a><div class="mute ellipsis">{r.snippet}</div></div>{/each}{/if}
        </Panel>
      </div>
      <div class="save-bar"><Button variant="primary" onclick={saveWeb}>Save web settings</Button></div>
    {:else if tab === 'integrations'}
      <div class="masonry" use:masonry style="--mw:380px">
        <Panel title="Telegram">
          {#snippet right()}<Led state={stLed(tgs?.state || 'off')} size={8} /><span class="sm dim">{tgs?.detail || tgs?.state || 'disabled'}</span>{/snippet}
          <Switch bind:checked={tg.enabled} label="enabled" />
          <Field label="Bot token" hint="from @BotFather"><div class="row"><div class="grow"><Input type="password" bind:value={tg.token} /></div><Button size="sm" onclick={testTg} disabled={!tg.token}>Test</Button></div></Field>
          <Switch bind:checked={tg.mirror_notices} label="also send agent notices to my DM" />
          <Switch bind:checked={tg.interims} label="send progress lines while Atlas works (throttled, off restores silence until the answer)" />
          <div class="row"><Button variant="primary" onclick={saveTg}>Save</Button></div>
          <hr />
          <div class="kv"><span>Owner</span><b>{tgs?.paired ? `paired (id ${tgs.owner_id})` : 'not paired'}</b></div>
          {#if tgs?.paired}<div><Button size="sm" variant="danger" onclick={unpair}>Unpair</Button></div>
          {:else}
            <div class="row"><Button size="sm" variant="accent" onclick={pair}>Generate pairing code</Button>{#if tgs?.pair_code}<code class="code">/pair {tgs.pair_code}</code>{/if}</div>
            <div class="sm mute">Send that command to your bot in Telegram. Only the paired account can talk to Atlas.</div>
          {/if}
          <div class="kv"><span>Topics group</span><b>{tgs?.group_id ? tgs.group_id : 'not set'}</b></div>
          <div class="sm mute">Create a supergroup with Topics enabled, add the bot as admin (Manage topics), then send <code>/setgroup</code> there. Agents drop messages into topics by name; your replies in a topic carry its context.</div>
          {#if tgs?.topics?.length}
            <div class="topics">{#each tgs.topics as t (t.chat_id + ':' + t.thread_id)}<div class="sm trow"><span class="hi">{t.name}</span><span class="mute grow ellipsis">by {t.created_by}{t.purpose ? ' — ' + t.purpose.slice(0, 60) : ''}</span><button type="button" class="xbtn" title="Delete this topic in Telegram" aria-label="delete topic {t.name}" onclick={() => delTopic(t)}>×</button></div>{/each}</div>
            <div class="row"><Button size="sm" variant="ghost" title="Topics nothing posts to any more" onclick={tidyTopics}>Remove unused…</Button></div>
          {/if}
        </Panel>
        <Panel title="Discord">
          {#snippet right()}<Led state={stLed(dcs?.state || 'off')} size={8} /><span class="sm dim">{dcs?.detail || dcs?.state || 'disabled'}</span>{/snippet}
          <Switch bind:checked={dc.enabled} label="enabled" />
          <Field label="Bot token" hint="discord.com/developers → your app → Bot; switch on the Message Content intent there too"><div class="row"><div class="grow"><Input type="password" bind:value={dc.token} /></div><Button size="sm" onclick={testDc} disabled={!dc.token}>Test</Button></div></Field>
          <Switch bind:checked={dc.mirror_notices} label="also send agent notices to my DM" />
          <div class="row"><Button variant="primary" onclick={saveDc}>Save</Button></div>
          <hr />
          <div class="kv"><span>Owner</span><b>{dcs?.paired ? `paired (id ${dcs.owner_id})` : 'not paired'}</b></div>
          {#if dcs?.paired}<div><Button size="sm" variant="danger" onclick={unpairDc}>Unpair</Button></div>
          {:else}
            <div class="row"><Button size="sm" variant="accent" onclick={pairDc}>Generate pairing code</Button>{#if dcs?.pair_code}<code class="code">pair {dcs.pair_code}</code>{/if}</div>
            <div class="sm mute">Send that to your bot in a Discord DM. Only the paired account can talk to Atlas.</div>
          {/if}
          <div class="kv"><span>Notices channel</span><b>{dcs?.channel_id ? dcs.channel_id : 'not set'}</b></div>
          <div class="sm mute">Invite the bot to a server, then send <code>setchannel</code> in the channel agents should use. Agents open a thread per subject there; your replies in a thread keep its context.</div>
          {#if dcs?.topics?.length}
            <div class="topics">{#each dcs.topics as t (t.thread_id)}<div class="sm trow"><span class="hi">{t.name}</span><span class="mute grow ellipsis">by {t.created_by}{t.purpose ? ' — ' + t.purpose.slice(0, 60) : ''}</span><button type="button" class="xbtn" title="Delete this thread in Discord" aria-label="delete thread {t.name}" onclick={() => delDcTopic(t)}>×</button></div>{/each}</div>
          {/if}
        </Panel>
          <Panel title="Obsidian">
            <Field label="Vault path" hint="an iCloud vault lives under ~/Library/Mobile Documents/iCloud~md~obsidian/Documents"><Input bind:value={obs.vault_path} mono placeholder="/path/to/vault" /></Field>
            <div class="row"><Button variant="primary" onclick={() => setVault(obs.vault_path)}>Connect</Button><Button onclick={detectVaults}>Detect vaults</Button>{#if obs.vault_path}<Button variant="ghost" onclick={() => setVault('')}>Disconnect</Button>{/if}</div>
            {#each vaults as v}<div class="row"><span class="sm mute ellipsis grow">{v}</span><Button size="sm" onclick={() => setVault(v)}>Use</Button></div>{/each}
            <div class="sm mute">A connected vault becomes a searchable source for Atlas.</div>
          </Panel>
          <Panel title="Synology NAS">
            <Field label="URL" hint="e.g. https://192.168.88.2:5001"><Input bind:value={syn.url} mono placeholder="https://nas.local:5001" /></Field>
            <Field label="Account" hint="DSM user; a service account without 2FA works best"><Input bind:value={syn.account} /></Field>
            <Field label="Password"><Input type="password" bind:value={syn.password} /></Field>
            <div class="two">
              <Field label="Volume" hint="default for share paths"><Input bind:value={syn.volume} mono /></Field>
              <Field label="Request timeout (s)"><NumberInput bind:value={syn.timeout_seconds} min={5} max={120} step={5} /></Field>
            </div>
            <Field label="WebDAV URL" hint="optional; fs_tree in one request (e.g. https://nas.local:5005)"><Input bind:value={syn.webdav_url} mono /></Field>
            <Switch bind:checked={syn.insecure_tls} label="accept self-signed certificate" />
            <Switch bind:checked={syn.allow_private} label="allow LAN addresses" />
            <div class="row"><Button variant="primary" onclick={saveSyn}>Save</Button></div>
            <div class="sm mute">Enables the ds_add, ds_list and fs_* tools: downloads, files and shares on the NAS.</div>
          </Panel>
          <Panel title="Download watcher">
            <Switch bind:checked={dw.enabled} label="watch Download Station and notify when downloads finish (needs the NAS above)" />
            <Field label="Check every (seconds)" hint="default 300; minimum 30"><NumberInput bind:value={dw.interval_seconds} min={30} max={3600} step={30} /></Field>
            <Switch bind:checked={dw.moves_enabled} label="move finished downloads to their rule's folder" tone="attn" />
            <div class="sm mute">Moving is safe-by-default: files are copied first and the original is removed only after the copy is confirmed, and files already at the destination are never overwritten. Takes effect on the next check.</div>
            <h4>Rules</h4>
            <div class="sm mute">The first enabled rule whose title pattern matches wins. Patterns match anywhere in the task title, ignoring case (e.g. <code>arch.linux</code>).</div>
            {#each dw.rules as r, i (i)}
              <div class="dwrule">
                <div class="row wrap gap-8">
                  <div class="grow"><Input size="sm" bind:value={r.pattern} placeholder="title contains… e.g. ubuntu" /></div>
                  <Switch checked={r.enabled} onchange={(v) => (r.enabled = v)} />
                  <Button size="sm" variant="ghost" onclick={() => delDwRule(i)} title="Remove this rule"><Icon name="trash" size={11} /></Button>
                </div>
                <Input size="sm" bind:value={r.destination} mono placeholder="/media/tv" />
              </div>
            {/each}
            <div class="row"><Button size="sm" onclick={addDwRule}><Icon name="plus" size={11} /> Add rule</Button></div>
            <div class="row"><Button variant="primary" onclick={saveDw}>Save</Button></div>
          </Panel>
          <Panel title="Jackett — torrent search">
            <Field label="URL" hint="e.g. http://192.168.88.2:9117"><Input bind:value={jac.url} mono placeholder="http://jackett.local:9117" /></Field>
            <Field label="API key" hint="Jackett dashboard → API key"><Input type="password" bind:value={jac.api_key} /></Field>
            <div class="two">
              <Field label="Search timeout (s)" hint="0 = 120"><NumberInput bind:value={jac.timeout_seconds} min={0} max={300} step={10} /></Field>
              <Field label="Per-indexer timeout (s)" hint="0 = 20"><NumberInput bind:value={jac.indexer_timeout_seconds} min={0} max={60} step={1} /></Field>
            </div>
            <Switch bind:checked={jac.allow_private} label="allow LAN addresses" />
            <div class="row"><Button variant="primary" onclick={saveJac}>Save</Button></div>
            <div class="sm mute">Enables the torrent_search tool; results hand magnets to ds_add via short t: tokens.</div>
          </Panel>
          <Panel title="Rutracker — torrent tracker">
            <Field label="Base URL" hint="mirror root; empty = https://rutracker.org"><Input bind:value={rut.base_url} mono placeholder="https://rutracker.org" /></Field>
            <div class="two">
              <Field label="Username" hint="forum account"><Input bind:value={rut.username} /></Field>
              <Field label="Password"><Input type="password" bind:value={rut.password} /></Field>
            </div>
            <Field label="Request timeout (s)" hint="0 = 30"><NumberInput bind:value={rut.timeout_seconds} min={5} max={300} step={5} /></Field>
            <Switch bind:checked={rut.allow_private} label="allow LAN addresses (for a local mirror)" />
            <div class="row"><Button variant="primary" onclick={saveRut}>Save</Button></div>
            <div class="sm mute">Enables the rutracker_search and rutracker_fetch tools. Login is a forum session kept in-process; a fetched torrent turns into a magnet staged as a t: token for ds_add, so the tracker passkey never shows in chat.</div>
          </Panel>
          <Panel title="FlareSolverr — Cloudflare bypass">
            <Field label="URL" hint="explicit override; empty = the web_fetch setting, or http://127.0.0.1:8191 auto-detected when its container is running"><Input bind:value={fsolv.url} mono placeholder="http://127.0.0.1:8191" /></Field>
            <Field label="Solve timeout (s)" hint="0 = 60; passed to the solver as maxTimeout"><NumberInput bind:value={fsolv.timeout_seconds} min={10} max={300} step={10} /></Field>
            <Switch bind:checked={fsolv.allow_private} label="allow LAN addresses" />
            <div class="row"><Button variant="primary" onclick={saveFs}>Save</Button></div>
            <div class="sm mute">When a site (rutracker today) answers with a Cloudflare or DDoS-Guard challenge, the solver clears it in a real browser and the request continues with the cleared cookies. Solve happens only on a challenge — normal requests stay direct and fast. Run it on your LAN; do not expose it to the internet.</div>
          </Panel>
          <Panel title="acf — Cloudflare bypass (built-in)">
            <Switch bind:checked={acfS.disabled} label="disabled (take the solver out of the web_fetch ladder)" />
            <Field label="Engine chain" hint="comma list, empty = auto: goja (embedded JS, always on) → cdp (Chrome DevTools) → llm (OpenAI-compatible endpoint)"><Input bind:value={acfS.engines} mono placeholder="auto" /></Field>
            <Field label="User agent" hint="empty = the web_fetch user agent, else acf's default. The stored clearance is bound to it."><Input bind:value={acfS.user_agent} mono /></Field>
            <div class="two">
              <Field label="Clearance TTL (s)" hint="0 = 3600"><NumberInput bind:value={acfS.clearance_ttl} min={0} max={86400} step={300} /></Field>
              <Field label="Goja budget (s)" hint="0 = 45"><NumberInput bind:value={acfS.solve_timeout} min={5} max={300} step={5} /></Field>
            </div>
            <Field label="DevTools URL" hint="cdp engine: empty = the browser panel's remote URL, else 127.0.0.1:9222"><Input bind:value={acfS.cdp_url} mono placeholder="http://127.0.0.1:9222" /></Field>
            <Field label="LLM endpoint" hint="llm engine: OpenAI-compatible base (…/v1); empty = that engine off, e.g. http://127.0.0.1:11434/v1 for Ollama"><Input bind:value={acfS.llm_url} mono /></Field>
            <div class="two">
              <Field label="LLM model"><Input bind:value={acfS.llm_model} mono /></Field>
              <Field label="LLM key"><Input type="password" bind:value={acfS.llm_key} /></Field>
            </div>
            <div class="row"><Button variant="primary" onclick={saveAcf}>Save</Button></div>
            <div class="sm mute">The built-in solver the web_fetch ladder tries first when a site answers like a wall: embedded JS (goja), then a real Chrome over DevTools, then a local LLM. Cookies, cf_clearance tokens and solve attempts live in the atlas database — a cleared host is reused by every web_* tool until its clearance expires, and the cf_cache tool lists and clears it.</div>
          </Panel>
          <!-- one service, one override: an empty URL inherits the web_fetch setting, then the
               default bind a running container answers on — zero configuration to start with -->
          <Panel title="OPDS — e-book catalog">
            <Field label="URL" hint="root feed of a LAN Calibre, Calibre-Web, COPS or any OPDS catalog"><Input bind:value={opds.url} mono placeholder="http://calibre.local:8080/opds" /></Field>
            <div class="two">
              <Field label="Username" hint="HTTP basic auth; empty = none"><Input bind:value={opds.username} /></Field>
              <Field label="Password"><Input type="password" bind:value={opds.password} /></Field>
            </div>
            <Field label="Request timeout (s)" hint="default 20"><NumberInput bind:value={opds.timeout_seconds} min={5} max={120} step={5} /></Field>
            <Switch bind:checked={opds.insecure_tls} label="accept self-signed certificate" />
            <Switch bind:checked={opds.allow_private} label="allow LAN addresses" />
            <div class="row"><Button variant="primary" onclick={saveOpds}>Save</Button></div>
            <div class="sm mute">Enables the opds_search, opds_list_shelves, opds_browse and opds_get_book tools over your e-book library. Downloads come back as links — books are never fetched.</div>
          </Panel>
          <Panel title="Last.fm — music">
            <Field label="API key" hint="free key from last.fm → api → create an API account"><Input type="password" bind:value={lfm.api_key} /></Field>
            <div class="row"><Button variant="primary" onclick={saveLfm}>Save</Button></div>
            <div class="sm mute">Enables the lastfm_find_similar, lastfm_list_artist_tracks, lastfm_list_artist_albums and lastfm_list_album_tracks tools.</div>
          </Panel>
          <Panel title="ElevenLabs — voice, sound effects, images">
            {#snippet right()}{#if els?.ok}<Led state="ok" size={8} /><span class="sm dim">{els.tier} plan</span>{:else if els?.configured}<Led state="error" size={8} /><span class="sm dim">check key</span>{:else}<Led state="off" size={8} /><span class="sm dim">not set up</span>{/if}{/snippet}
            <Field label="API key" hint="elevenlabs.io → Developers → API keys. Needs Text to Speech and Sound Effects access."><div class="row"><div class="grow"><Input type="password" bind:value={el.api_key} /></div><Button size="sm" onclick={() => loadEl(el.api_key)} disabled={!el.api_key}>Test</Button></div></Field>
            {#if els?.ok}
              <div class="kv"><span>Credits this cycle</span><b>{creditLeft.toLocaleString()} of {els.limit.toLocaleString()} left</b></div>
              <Bar value={els.used} max={els.limit || 1} label="{els.used} used" />
            {:else if els?.error}<div class="sm err">{els.error}</div>{/if}
            <Field label="Voice"><Select bind:value={el.voice_id} options={voiceOpts} searchable /></Field>
            <Field label="Speech model"><Select bind:value={el.model_id} options={elModels} /></Field>
            <div class="two">
              <Field label="Monthly cap (credits)" hint="Atlas stops speaking past this, leaving the rest for you"><NumberInput bind:value={el.monthly_cap} min={0} max={10000000} step={500} /></Field>
              <Field label="Ask before speaking over (chars)" hint="0 = never ask"><NumberInput bind:value={el.confirm_over} min={0} max={5000} step={100} /></Field>
            </div>
            <Field label="Image model" hint="image generation needs a Pro plan on ElevenLabs' side"><Input bind:value={el.image_model} mono /></Field>
            <div class="row"><Button variant="primary" onclick={saveEl}>Save</Button></div>
            <div class="sm mute">Agents get <code>tts_speak</code>, <code>voice_play_effect</code>, <code>image_generate</code> and <code>voice_list</code>. Results appear in chat as a player or picture, and are sent as attachments on Telegram.</div>
          </Panel>
          <Panel title="macOS">
            <Switch bind:checked={mac.notifications} label="native notifications when the UI is not in use" onchange={() => saveSetting('macos', mac, 'Saved')} />
            <Field label="Sound"><Select bind:value={mac.sound} options={sounds} onchange={() => saveSetting('macos', mac, 'Saved')} /></Field>
            <div class="row"><Button size="sm" onclick={testMac}>Send test notification</Button></div>
          </Panel>
          <Panel title="Calendar, Reminders & Shortcuts">
            <div class="sm mute">Agents can read and change your calendar and reminders, and run (or, experimentally, create) Apple Shortcuts. macOS asks for permission the first time; the first check also builds a small helper (about 10 seconds).</div>
            <div class="row"><Button size="sm" variant="accent" loading={calBusy} onclick={checkCal}>Check calendar access</Button><Button size="sm" onclick={listShortcuts}>List my shortcuts</Button></div>
            {#if cal?.ok}<div class="sm"><Led state="ok" size={7} /> access granted — {cal.calendars.filter((c) => c.kind === 'events').length} calendars, {cal.calendars.filter((c) => c.kind === 'reminders').length} reminder lists</div>
              <div class="sm mute">{cal.calendars.map((c) => c.title).join(' · ')}</div>
            {:else if cal}<div class="sm err">{cal.error}</div>{/if}
            {#if shortcuts}<div class="sm mute">{shortcuts.length ? `${shortcuts.length} shortcuts: ${shortcuts.join(' · ')}` : 'no shortcuts found'}</div>{/if}
          </Panel>
          <Panel title="Browser automation">
            {#snippet right()}<Led state={stLed(brs?.state || 'off')} size={8} /><span class="sm dim">{brs?.detail || ''}</span>{/snippet}
            <Switch bind:checked={br.headless} label="headless" />
            <Field label="Remote DevTools URL" hint="attach to a Chrome started with --remote-debugging-port (keeps your logins)"><Input bind:value={br.remote_url} placeholder="http://127.0.0.1:9222" /></Field>
            <Field label="Chrome binary" hint="empty = auto-detect"><Input bind:value={br.chrome_bin} mono /></Field>
            <div class="row"><Button variant="primary" onclick={saveBrowser}>Save</Button><Button onclick={testBrowser} loading={btest?.busy}>Test render</Button><Button variant="ghost" onclick={() => call('browser.stop').then(() => toast('Browser closed'))}>Stop</Button></div>
            {#if btest?.ok}<div class="sm hi">✔ {btest.ok}</div>{/if}{#if btest?.err}<div class="sm err">✗ {btest.err}</div>{/if}
          </Panel>
          <Panel title="File access">
            <Field label="Extra writable folders" hint="agents may write only in the atlas data dir plus these"><Tags bind:value={fs.write_roots} placeholder="~/Documents/agents" /></Field>
            <Field label="Extra denied folders" hint="~/.ssh, ~/.aws, keychains… are always denied"><Tags bind:value={fs.read_deny} /></Field>
            <div class="row"><Button variant="primary" onclick={() => saveSetting('fs', fs, 'Saved')}>Save</Button></div>
          </Panel>
      </div>
    {:else if tab === 'secrets'}
      <div class="masonry" use:masonry style="--mw:560px">
        <Panel title="Secret cards">
          <div class="sm mute">Named credentials the agent can use without ever seeing the value. It references a card by name — typing fields in the browser accept <code>secret:&lt;name&gt;</code> — and the value is put in at execution time, never shown in chat, tool previews or memory. Only you can create or change cards, and a saved value is never shown again here.</div>
          <Field label="Name" hint="how the agent asks for it, e.g. avito-login"><Input bind:value={cardForm.name} mono placeholder="avito-login" /></Field>
          <Field label="What it is" hint="shown to the agent next to the name"><Input bind:value={cardForm.description} placeholder="Avito account password" /></Field>
          <Field label="Value" hint={cardForm.edit ? 'type a new value to replace the saved one' : 'the secret itself; kept on this machine'}>
            <Input type="password" bind:value={cardForm.secret} placeholder={cardForm.edit ? '(unchanged)' : ''} />
          </Field>
          <div class="row">
            <Button variant="primary" onclick={saveCard} disabled={!cardForm.name || !cardForm.secret}>{cardForm.edit ? 'Update card' : 'Add card'}</Button>
            {#if cardForm.edit}<Button onclick={() => (cardForm = { name: '', description: '', secret: '', edit: false })}>Cancel</Button>{/if}
          </div>
          <hr />
          {#if cards.length}
            <table class="t"><tbody>
              {#each cards as c (c.name)}
                <tr>
                  <td><b>{c.name}</b>{#if c.description}<div class="sm mute">{c.description}</div>{/if}</td>
                  <td class="sm mute">{ago(c.updated_at)}</td>
                  <td class="row end">
                    <Button size="sm" onclick={() => editCard(c)}>Edit</Button>
                    <Button size="sm" variant="danger" onclick={() => delCard(c)}>Delete</Button>
                  </td>
                </tr>
              {/each}
            </tbody></table>
          {:else}
            <Empty title="No cards yet" text="Add a credential above and the agent can use it by name instead of asking you to paste it into the chat." />
          {/if}
        </Panel>
      </div>
    {:else if tab === 'context'}
      <div class="masonry" use:masonry style="--mw:380px">
        <Panel title="Auto-compaction" hint="When a conversation nears the model window, old tool output is trimmed and the oldest turns summarised. The system prompt and tool definitions are rebuilt on every call and never compacted." id="set.auto-compaction" collapsible resizable>
          <div class="sm mute">When an agent's context reaches the trigger, stale results are dropped and old turns are summarized down to the target (a fixed template; memory hits are dropped since they can be queried again).</div>
          <div class="two"><Field label="Trigger (% of model window)"><NumberInput value={Math.round(ctx.compact_at * 100)} min={40} max={95} step={5} unit="%" onchange={(v) => (ctx.compact_at = v / 100)} /></Field>
            <Field label="Target (%)"><NumberInput value={Math.round(ctx.target * 100)} min={5} max={60} step={5} unit="%" onchange={(v) => (ctx.target = v / 100)} /></Field></div>
          <div class="row"><Button variant="primary" onclick={() => saveSetting('context', ctx, 'Saved')}>Save</Button></div>
        </Panel>
        <Panel title="Model concurrency" id="set.model-concurrency" collapsible resizable>
          <div class="sm mute">How many model calls run at the same time across all agents. Local models on one GPU usually do best with 1–2: extra parallel calls only queue up inside the server. Applies immediately.</div>
          <div class="two"><Field label="Parallel model calls"><NumberInput bind:value={rt.llm_concurrency} min={1} max={16} step={1} /></Field></div>
          <Switch checked={!rt.keep_awake_off} label="keep the Mac awake while agents are working (macOS)" onchange={(v) => (rt.keep_awake_off = !v)} />
          <div class="row"><Button variant="primary" onclick={() => saveSetting('runtime', rt, 'Saved')}>Save</Button></div>
        </Panel>
        <Panel title="Guardrails · loops" hint="Limits that stop an agent that repeats itself or runs away." id="set.guardrails-loops" collapsible resizable>
          <div class="sm mute">Loop detection: when an agent keeps making the identical tool call, or gets stuck regenerating the same text, it is warned once and then the run is stopped rather than left to burn tokens forever.</div>
          <Field label="Chat budget (model turns)" hint="how many tool-call rounds one chat message may take before Atlas must wrap up. 0 = the default 16. Chores in the Background chat and unattended tasks always keep at least their own higher floor."><NumberInput bind:value={gr.chat_max_iterations} min={0} max={100} step={4} /></Field>
          <div class="two"><Field label="Warn after (identical tool call)"><NumberInput bind:value={gr.tool_repeat_warn} min={2} max={9} step={1} /></Field>
            <Field label="Stop after"><NumberInput bind:value={gr.tool_repeat_abort} min={2} max={10} step={1} /></Field></div>
          <Field label="Stop after (stuck repeating text)" hint="lower than the tool threshold — regenerating a whole reply is far more expensive than retrying one call"><NumberInput bind:value={gr.text_repeat_abort} min={1} max={5} step={1} /></Field>
          <div class="two"><Field label="Token budget: warn at" hint="tokens one background task may READ in all (every turn re-reads its context); the agent is told to wrap up. 0 = off"><NumberInput bind:value={gr.task_token_warn} min={0} max={20000000} step={50000} /></Field>
            <Field label="…and stop at" hint="the task ends with what it has; chats with you are never limited"><NumberInput bind:value={gr.task_token_max} min={0} max={20000000} step={50000} /></Field></div>
          <div class="row"><Button variant="primary" onclick={() => saveSetting('guardrails', gr, 'Saved')}>Save</Button></div>
        </Panel>
        <Panel title="Guardrails · long runs" hint="What happens when a task uses its whole iteration budget: automatic analysis and one retry, and how long tasks may run." id="set.guardrails-long-runs" collapsible resizable>
          <div class="sm mute">A tool that keeps failing inside one run (whatever the arguments) is called out to the agent, and switched off for that run, so it reports the problem instead of burning its budget on variations.</div>
          <div class="two"><Field label="Warn after failures in a row" hint="Default 3"><NumberInput bind:value={gr.tool_fail_warn} min={2} max={9} step={1} /></Field>
            <Field label="Switch off after" hint="Default 6"><NumberInput bind:value={gr.tool_fail_block} min={3} max={20} step={1} /></Field></div>
          <div class="sm mute">Stalled tasks: you are notified when a running task shows no sign of life (no model call, tool call or output) for this long. It only tells you; stopping is your call.</div>
          <div class="two"><Switch checked={!gr.stall_off} label="notify about stalled tasks" onchange={(v) => (gr.stall_off = !v)} /><Field label="…after minutes idle" hint="Default 20"><NumberInput bind:value={gr.stall_min} min={5} max={240} step={5} /></Field></div>
          <div class="sm mute">Autonomous runs (a schedule firing, a standing intent waking its owner) get extra iteration budget over the agent's own limit, since nobody is there to ask for more time.</div>
          <div class="two"><Field label="Extra budget" hint="% added to the agent's own limit"><NumberInput bind:value={gr.autonomous_boost_pct} min={0} max={200} step={10} unit="%" /></Field>
            <Field label="Hard cap (iterations)"><NumberInput bind:value={gr.autonomous_max_iterations} min={10} max={200} step={10} /></Field></div>
          <div class="sm mute">When a run uses its whole budget or is stopped as a loop, Atlas analyses it (what was achieved, why it stalled), rewrites the instruction and runs it once more in a fresh session. If that fails too, a delegated task ends as failed with the analysis so the parent agent tells you; a top-level task stays "partial" for your review.</div>
          <Switch checked={!gr.auto_retry_off} label="analyse and retry stalled tasks once" onchange={(v) => (gr.auto_retry_off = !v)} />
          <Switch checked={!gr.code_review_off} label="when a coding task finishes: run the project's checks and have Reviewer judge the diff (shown in Library → Code)" onchange={(v) => (gr.code_review_off = !v)} />
          <div class="row"><Button variant="primary" onclick={() => saveSetting('guardrails', gr, 'Saved')}>Save</Button></div>
        </Panel>
        <Panel title="Subtasks" id="set.subtasks" collapsible resizable>
          <Switch bind:checked={sub.enabled} label="subtasks — Atlas may fork short-lived sub-runs of itself for independent work" />
          <div class="sm mute">A child is the same agent on the same queue, marked under its parent: it never shows on its own in the belts and failure notices — a failed sub-task is its parent's business.</div>
          <div class="two"><Field label="Max per run" hint="core_subtask calls one run may fork; default 3"><NumberInput bind:value={sub.max_per_run} min={1} max={6} step={1} /></Field>
            <Field label="Max depth" hint="how deep sub-runs may fork sub-runs; default 1 — children cannot fork"><NumberInput bind:value={sub.max_depth} min={1} max={3} step={1} /></Field></div>
          <div class="row"><Button variant="primary" onclick={() => saveSetting('subtasks', sub, 'Saved')}>Save</Button></div>
        </Panel>
        <Panel title="Memory · digesting" hint="Digesting turns raw chat messages into stored facts. It runs after enough messages wait (or the oldest is 20 minutes old). Auto-merge folds near-duplicate banks together." id="set.memory-digesting" collapsible resizable>
          <div class="sm mute">Raw conversation is distilled into facts on this cadence; new messages also wake the pipeline sooner.</div>
          <div class="two"><Field label="Digest raw messages every (s)"><NumberInput bind:value={mem.process_every_s} min={30} max={86400} step={30} unit="s" /></Field><Field label="Batch size"><NumberInput bind:value={mem.raw_batch} min={5} max={200} step={5} /></Field></div>
          <Field label="…but only once this many raw messages are waiting" hint="Default 6. A smaller backlog is still digested when its oldest message is 20 minutes old. New messages and facts also wake the pipeline within ~20 s instead of waiting for the timer."><NumberInput bind:value={mem.process_min} min={0} max={200} step={1} /></Field>
          <div class="sm mute">Auto-merge finds project/domain banks that turned out to be the same topic (one per model version instead of one for the family) and merges them — undoable from the Memory page.</div>
          <Switch checked={!mem.auto_merge_off} label="merge near-duplicate banks automatically" onchange={(v) => (mem.auto_merge_off = !v)} />
          <div class="row"><Button variant="primary" onclick={() => saveSetting('memory', mem, 'Saved')}>Save</Button><Button onclick={() => call('memory.process').then((n) => n !== undefined && toast(`${n} facts distilled`))}>Digest now</Button><Button onclick={() => call('memory.reindex').then((n) => n !== undefined && toast(`${n} facts re-embedded`))}>Re-embed all facts</Button><Button onclick={() => call('memory.auto_merge').then((rs) => rs && toast(rs.length ? `${rs.length} bank group(s) merged` : 'No near-duplicate banks found'))}>Merge duplicate banks now</Button></div>
        </Panel>
        <Panel title="Memory · thinking" hint="Reflection draws conclusions from agreeing facts; analysis finds patterns, hypotheses, trends and contradictions per bank; synthesis then thinks across banks in levels. Each starts once enough new material has arrived." id="set.memory-thinking" collapsible resizable>
          <div class="sm mute">What memory works out from its facts, per bank, once enough new ones have arrived.</div>
          <div class="sm mute">Reflection draws conclusions from facts that agree with each other (each keeps its evidence and is revised when the evidence changes).</div>
          <div class="two"><Switch checked={!mem.reflect_off} label="reflect automatically" onchange={(v) => (mem.reflect_off = !v)} /><Field label="…after new facts in a bank" hint="Default 8"><NumberInput bind:value={mem.reflect_after} min={0} max={100} step={1} /></Field></div>
          <div class="sm mute">Deep analysis reads a whole bank and derives patterns, deductions, hypotheses, trends, risks and open questions, flags contradicting facts, retires duplicates and keeps a profile card. It uses the chat model.</div>
          <div class="two"><Switch checked={!mem.analyze_off} label="analyse automatically" onchange={(v) => (mem.analyze_off = !v)} /><Field label="…after new facts in a bank" hint="Default 12"><NumberInput bind:value={mem.analyze_after} min={0} max={200} step={1} /></Field></div>
          <div class="sm mute">Synthesis thinks in levels: level 2 reads the analysis results of all banks together (themes, causes, implications, tensions); level 3 distils standing principles, open tensions and gaps from level 2. Each cites the level below, so every chain ends in real facts, and confidence shrinks per level.</div>
          <div class="two"><Switch checked={!mem.synth_off} label="synthesise automatically" onchange={(v) => (mem.synth_off = !v)} /><Field label="…after new conclusions" hint="Default 6"><NumberInput bind:value={mem.synth_after} min={0} max={200} step={1} /></Field></div>
          <div class="sm mute">Entity extraction pulls people, products, places and their relations out of facts into the entity graph (Memory → graph).</div>
          <div class="two"><Switch checked={!mem.entities_off} label="extract entities automatically" onchange={(v) => (mem.entities_off = !v)} /><Field label="…after new facts in a bank" hint="Default 8"><NumberInput bind:value={mem.entities_after} min={0} max={100} step={1} /></Field></div>
          <div class="row"><Button variant="primary" onclick={() => saveSetting('memory', mem, 'Saved')}>Save</Button></div>
        </Panel>
        <Panel title="Memory · upkeep" hint="Housekeeping around memory: bookmarking pages agents visited, verifying web facts, learning inbox documents and the periodic digest briefing." id="set.memory-upkeep" collapsible resizable>
          <div class="sm mute">Background housekeeping around memory: what to keep, check and summarise.</div>
          <Switch checked={!mem.bookmarks_off} label="bookmark pages the agents visited (the model keeps only reusable references)" onchange={(v) => (mem.bookmarks_off = !v)} />
          <Switch checked={!mem.verify_off} label="have an agent verify unverified web facts and hypotheses (at most every 3 days)" onchange={(v) => (mem.verify_off = !v)} />
          <Switch checked={!mem.dream_off} label="dream: re-check each extracted fact against the conversation it came from, correct what it misheard (at most every 12h, budgeted)" onchange={(v) => (mem.dream_off = !v)} />
          <Switch checked={!mem.auto_ingest_off} label="learn new inbox documents automatically (chats wait until you say which participant you are)" onchange={(v) => (mem.auto_ingest_off = !v)} />
          <div class="two"><Switch checked={!mem.digest_off} label="write a memory digest briefing" onchange={(v) => (mem.digest_off = !v)} /><Field label="…every (days)" hint="Default 7. Sums up what memory learned, worked out and doubts."><NumberInput bind:value={mem.digest_days} min={0} max={60} step={1} /></Field></div>
          <div class="row"><Button variant="primary" onclick={() => saveSetting('memory', mem, 'Saved')}>Save</Button></div>
        </Panel>
        <Panel title="Memory · hints" id="set.memory-hints" collapsible resizable>
          <Field label="Hints for memory" hint="Your own instructions, shown to the model whenever memory distils conversations, draws conclusions or extracts entities. Atlas already tells it your name (General) and that agent names are software, not people. Examples: “Treat the Berlin trip as a project, not a person.” · “Never store prices as facts about me.”"><Textarea bind:value={mem.hints} rows={4} mono={false} placeholder="e.g. I am Danil. Facts about my hardware belong in the user bank." /></Field>
          <div class="row"><Button variant="primary" onclick={() => saveSetting('memory', mem, 'Saved')}>Save</Button></div>
        </Panel>
        <Panel title="Retention" id="set.retention" collapsible resizable>
          <div class="sm mute">How long finished tasks (with their agent sessions) and log entries are kept. 0 keeps them forever. Cleanup runs hourly.</div>
          <div class="two"><Field label="Finished tasks"><NumberInput bind:value={ret.tasks_days} min={0} max={3650} step={5} unit="days" /></Field><Field label="Logs"><NumberInput bind:value={ret.logs_days} min={0} max={3650} step={1} unit="days" /></Field></div>
          <Field label="Remove tasks that ended as" hint="none ticked = every finished task. “partial” runs are resumable, so they are kept unless ticked."><div class="row wrap gap-12">{#each retStatuses as st}<Checkbox checked={(ret.task_statuses || []).includes(st)} label={st} onchange={(v) => toggleRetStatus(st, v)} />{/each}</div></Field>
          <div class="row"><Button variant="primary" onclick={() => saveSetting('retention', ret, 'Saved')}>Save</Button><Button loading={cleaning} onclick={() => cleanNow()}>Clean now</Button></div>
        </Panel>
        <Panel title="Maintenance" id="set.maintenance" collapsible resizable>
          <div class="sm mute">What the sweep is set to right now (edit it in Retention above). It runs hourly on its own; the button runs it at once — old logs first, then finished tasks, then the sessions that belonged to them.</div>
          <div class="kv"><span>Finished tasks kept</span><b>{ret.tasks_days ? `${ret.tasks_days} days` : 'forever'}</b></div>
          <div class="kv"><span>…removed when the tasks ended as</span><b>{ret.task_statuses?.length ? ret.task_statuses.join(', ') : 'any status'}</b></div>
          <div class="kv"><span>Logs kept</span><b>{ret.logs_days ? `${ret.logs_days} days` : 'forever'}</b></div>
          <h4>One-off sweep</h4>
          <div class="sm mute">Clean older than this many days, just this once; leave at 0 to use the configured retention.</div>
          <div class="two"><Field label="Finished tasks"><NumberInput bind:value={sweep.tasks} min={0} max={3650} step={1} unit="days" /></Field><Field label="Logs"><NumberInput bind:value={sweep.logs} min={0} max={3650} step={1} unit="days" /></Field></div>
          <div class="row"><Button variant="primary" loading={cleaning} onclick={() => cleanNow(sweep.logs, sweep.tasks)}>Clean up now</Button></div>
        </Panel>
        <Panel title="Reset — danger zone" tone="err" id="set.reset" collapsible resizable>
          <div class="sm mute">Wipes this atlas on purpose. Running work is cancelled first; the server then re-seeds and re-emits its state, so the app comes back empty by itself.</div>
          <div class="row"><Button variant="danger" onclick={() => openReset('data')}>Erase produced data (keep keys & integrations)</Button></div>
          <div class="sm mute">Tasks, chats, memory, briefings, artifacts, logs and usage history go. Keys and integrations stay.</div>
          <hr />
          <div class="row"><Button variant="danger" onclick={() => openReset('all')}>Erase everything (fresh install)</Button></div>
          <div class="sm mute">Everything above plus the keys and integrations — an empty database, like the very first run.</div>
        </Panel>
      </div>
    {:else if tab === 'notify'}
      <Panel title="What notifies you" id="set.what-notifies-you" collapsible resizable>
        <div class="sm mute">Notifications appear under the bell in the top bar and as a toast. “Also push” sends them to macOS and Telegram (when those are configured).</div>
        <table class="t nt"><thead><tr><th>Event</th><th>Show</th><th>Also push</th></tr></thead><tbody>
          {#each [['ask', 'Atlas needs you (question or approval)', false], ['error', 'A task fails for good', true], ['connection', 'A client connects from another machine, or a connection is denied', true]] as [k, label, ext]}
            <tr><td>{label}</td><td><Switch bind:checked={nf[k].show} /></td><td>{#if ext}<Switch bind:checked={nf[k].external} disabled={!nf[k].show} />{:else}<span class="mute sm" title="Approvals and questions already reach Telegram and macOS on their own">built in</span>{/if}</td></tr>
          {/each}
        </tbody></table>
        <div class="row"><Button variant="primary" onclick={() => saveSetting('notifications', nf, 'Saved')}>Save</Button></div>
      </Panel>
    {:else}
      <div class="row"><div class="w"><Select bind:value={level} options={[{ value: '', label: 'all levels' }, 'info', 'warn', 'error']} size="sm" /></div><Button size="sm" onclick={loadLogs}><Icon name="refresh" size={11} /></Button></div>
      <Panel flush>
        <div class="scroll" style="max-height:70vh"><table class="t"><tbody>
          {#each logs as l (l.id)}<tr><td class="mute nowrap sm">{stamp(l.ts)}</td><td class={lvl[l.level] || 'dim'}>{l.level}</td><td class="dim">{l.source}</td><td class="pre">{l.message}</td></tr>
          {:else}<tr><td><Empty>no log entries</Empty></td></tr>{/each}
        </tbody></table></div>
      </Panel>
    {/if}
  </div>
</div>

<Modal bind:open={pOpen} title={prov?.id ? 'Edit provider' : 'New provider'} width={520}>
  {#if prov}
    <Field label="Name"><Input bind:value={prov.name} placeholder="OpenAI" /></Field>
    <Field label="Kind"><Select bind:value={prov.kind} options={kinds} onchange={(k) => { if (!prov.id || !prov.base_url) prov.base_url = presets[k] || ''; }} /></Field>
    <Field label="Base URL" hint="OpenAI-compatible, including /v1"><Input bind:value={prov.base_url} mono /></Field>
    <Switch bind:checked={prov.enabled} label="enabled" />
  {/if}
  {#snippet footer()}<Button variant="ghost" onclick={() => (pOpen = false)}>Cancel</Button><Button variant="primary" disabled={!prov?.name?.trim()} onclick={saveProv}>Save</Button>{/snippet}
</Modal>

<Modal bind:open={dOpen} title="Models on {disc.provider?.name || ''}" width={900}>
  {#if disc.busy}<Empty>asking the provider…</Empty>{/if}
  <div class="scroll" style="max-height:56vh"><table class="t">
    <thead><tr><th></th><th>Model</th><th>Kind</th><th>Context</th><th>Loaded</th><th>Tools</th></tr></thead>
    <tbody>
      {#each disc.items as i (i.id)}
        <tr class:off={i.have}>
          <td>{#if i.have}<Badge tone="mute">have</Badge>{:else}<Checkbox bind:checked={disc.sel[i.id]} />{/if}</td>
          <td class="hi">{i.id}{#if i.vision}<Badge tone="accent">vision</Badge>{/if}</td>
          <td><Badge tone={i.kind === 'chat' ? 'ok' : 'accent'} w={10}>{i.kind}</Badge></td>
          <td class="dim">{(i.context / 1024).toFixed(0)}k{#if i.max_context && i.max_context !== i.context}<span class="mute sm"> / max {(i.max_context / 1024).toFixed(0)}k</span>{/if}</td>
          <td><Led state={i.loaded ? 'ok' : 'off'} size={8} /></td><td>{i.kind === 'chat' ? (i.tools ? '✔' : '—') : ''}</td>
        </tr>
      {/each}
    </tbody></table></div>
  <div class="sm mute">Context shows the loaded window (or 32k for models not loaded). It drives auto-compaction — edit it per model afterwards if needed.</div>
  {#snippet footer()}<Button variant="ghost" onclick={() => (dOpen = false)}>Close</Button><Button variant="primary" onclick={importSel} disabled={!Object.values(disc.sel).some(Boolean)}>Import selected</Button>{/snippet}
</Modal>

<Modal bind:open={mOpen} title={mdl?.id ? 'Edit model' : 'New model'} width={560}>
  {#if mdl}
    <Field label="Name" hint="how agents and lists refer to it"><Input bind:value={mdl.name} /></Field>
    <div class="two"><Field label="Provider"><Select bind:value={mdl.provider_id} options={provs.map((p) => ({ value: p.id, label: p.name }))} /></Field><Field label="Kind"><Select bind:value={mdl.kind} options={['chat', 'embedding']} /></Field></div>
    <Field label="Model id" hint="sent to the API"><Input bind:value={mdl.model_id} mono /></Field>
    <div class="two"><Field label="Context window (tokens)"><NumberInput bind:value={mdl.context_window} min={512} max={4000000} step={1024} /></Field><Field label="Max output (0 = default)"><NumberInput bind:value={mdl.max_output} min={0} max={200000} step={256} /></Field></div>
    {#if mdl.kind === 'chat'}<div class="sm mute">Tool schemas are always sent to chat models — the "supports tools" note from discovery is informational only. This model: {mdl.supports_tools ? 'advertised tool calling' : 'did not advertise tool calling (schemas are sent anyway)'}.</div>
      <Switch bind:checked={mdl.vision} label="can see images" />{/if}
  {/if}
  {#snippet footer()}<Button variant="ghost" onclick={() => (mOpen = false)}>Cancel</Button><Button variant="primary" disabled={!mdl?.name?.trim() || !mdl?.model_id?.trim()} onclick={saveModel}>Save</Button>{/snippet}
</Modal>

<Modal bind:open={lOpen} title={lst?.id ? 'Edit fallback list' : 'New fallback list'} width={520}>
  {#if lst}
    <Field label="Name"><Input bind:value={lst.name} placeholder="robust-chat" /></Field>
    <Field label="Kind"><Select bind:value={lst.kind} options={['chat', 'embedding']} onchange={() => (lst.models = [])} /></Field>
    <Field label="Chain (first is tried first)"><OrderedList bind:value={lst.models} options={listModelOpts} addLabel="add model…" /></Field>
  {/if}
  {#snippet footer()}<Button variant="ghost" onclick={() => (lOpen = false)}>Cancel</Button><Button variant="primary" disabled={!lst?.name?.trim() || !lst?.models?.length} onclick={saveList}>Save</Button>{/snippet}
</Modal>

<Modal bind:open={resetOpen} tone="err" title={reset?.scope === 'all' ? 'Erase everything' : 'Erase produced data'} width={520}>
  {#if reset}
    {#if reset.scope === 'data'}
      <div class="sm">Tasks, chats, memory, briefings, artifacts, logs and usage history are erased for good.</div>
      <div class="sm mute">What survives:</div>
      <div class="sm pre">API keys &amp; providers
models &amp; fallback lists
MCP servers
skills &amp; skill hubs
tool settings &amp; plugins
document sources (their indexed chunks go)
Telegram topics
all settings</div>
    {:else}
      <div class="sm">The database is emptied completely — everything the app produced, and everything it was wired up with.</div>
      <div class="sm mute">Nothing survives: API keys, providers, models, MCP servers, skills, tool settings, document sources, Telegram wiring and settings go too — like a fresh install. Run “Erase produced data” instead if you only mean to clear the work.</div>
    {/if}
    <Field label="Type RESET to confirm" hint="there is no undo"><Input bind:value={reset.confirm} placeholder="RESET" /></Field>
  {/if}
  {#snippet footer()}<Button variant="ghost" onclick={() => (resetOpen = false)}>Cancel</Button><Button variant="danger" disabled={(reset?.confirm || '').trim() !== 'RESET'} loading={reset?.busy} onclick={doReset}>Erase</Button>{/snippet}
</Modal>

<style>
  .pg { display: flex; flex-direction: column; gap: 8px; height: 100%; min-height: 0; }
  .body { flex: 1; display: flex; flex-direction: column; gap: 8px; padding-right: 2px; }
  /* the Models tab's grid, the Overseer dashboards' way: form panels pair up in equal-width
     columns with their headers on one line, tables and long lists span the full row — a wide
     panel never orphans a half-width one beside it */
  .panels { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 8px; align-items: start; }
  .panels > * { min-width: 0; }
  .wide { grid-column: 1 / -1; display: grid; }
  /* a section-level save footer: full width, right-aligned — the shared Save & apply idiom */
  .save-bar { display: flex; justify-content: flex-end; flex: none; }
  .two { display: grid; grid-template-columns: 1fr 1fr; gap: 8px; }
  .row { flex-wrap: wrap; } /* button rows wrap instead of overflowing a narrow panel */
  .kv { display: flex; justify-content: space-between; color: var(--fg-dim); }
  .kv b { color: var(--fg-hi); font-weight: 500; }
  .roles { display: grid; grid-template-columns: repeat(auto-fit, minmax(min(300px, 100%), 1fr)); gap: 12px; }
  .tst { display: flex; gap: 8px; align-items: center; margin-top: 4px; flex-wrap: wrap; }
  .prov { border: 1px solid var(--line); padding: 6px 8px; display: flex; flex-direction: column; gap: 5px; background: var(--bg); }
  .dwrule { border: 1px solid var(--line-2); padding: 6px 8px; display: flex; flex-direction: column; gap: 5px; }
  .keys td { padding: 1px 6px; }
  .addkey .k1 { width: 130px; }
  .code { color: var(--attn); font-size: var(--fs-lg); letter-spacing: 0.08em; background: var(--attn-bg); border: 1px solid var(--attn-dim); padding: 1px 8px; }
  .topics { max-height: 170px; overflow: auto; border: 1px solid var(--line); padding: 2px 6px; }
  .trow { display: flex; align-items: center; gap: 8px; padding: 2px 0; border-bottom: 1px solid var(--line-2); min-width: 0; }
  .w { width: 160px; }
  tr.off td { opacity: 0.5; }
  .verdict { margin: 8px 0 4px; padding: 6px 8px; border: 1px solid var(--accent-dim); background: var(--bg-2); }
  .verdict.bad { border-color: var(--err); }
  .acts { display: grid; grid-template-columns: repeat(auto-fill, minmax(340px, 1fr)); column-gap: 18px; row-gap: 0; margin-top: 6px; }
  .acts .gk { grid-column: 1 / -1; margin-top: 8px; font-size: 9.5px; text-transform: uppercase; letter-spacing: 0.12em; color: var(--fg-mute); }
  .actrow { display: flex; align-items: center; gap: 8px; padding: 2px 0; border-bottom: 1px solid var(--line-2); font-size: 11px; min-width: 0; }
  /* phones: the Models tab's pairs stack into one column, like the masonry tabs' single column */
  @media (max-width: 820px) { .panels { grid-template-columns: 1fr; } }
</style>
