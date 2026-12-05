<script>
  import { S, activeRuns, fmtTokens, go, ago, connStatusText } from './store.svelte.js';
  import Led from './ui/Led.svelte';

  const st = $derived(S.status);
  const runs = $derived(activeRuns());
  const total = $derived(runs.reduce((a, r) => a + r.tokens_in + r.tokens_out, 0));
  const tasks = $derived(st ? [st.queue && `${st.queue} queued`, st.running && `${st.running} running`, st.waiting && `${st.waiting} waiting`].filter(Boolean) : []);
  const connLed = $derived(S.conn === 'open' ? 'ok' : S.conn === 'connecting' ? 'warn' : 'error');
  // Rides the clock's existing 1s tick, so this costs nothing extra while online.
  const connText = $derived.by(() => connStatusText(now));
  // "new connection" used to be its own notification-bell entry — every reconnect from the user's own
  // phone bloated the bell fast, so it's a toast now (store.svelte.js) plus just this: hover for the last
  // one, rather than a permanent list of them. Reads `now` so the "Xm ago" stays fresh across a hover.
  const connTitle = $derived.by(() => { now; return S.lastConn ? `Last connection: ${S.lastConn.addr} · ${ago(S.lastConn.at)} ago` : 'No remote connections seen this session'; });

  // The most-recent live run with morse marks: the status bar is global, so when several run at
  // once the one that last made progress is the one worth watching. Same marks the chat header
  // renders on its live-run row (a dot per tool call, a dash when it ran 8s or longer), so the
  // two never disagree — this is just the bar version, always in view at the bottom.
  const morseRun = $derived.by(() => {
    let best = null;
    for (const r of runs) {
      if (r.done || !r.morse) continue;
      if (!best || (r.lastDeltaAt || r.started) > (best.lastDeltaAt || best.started)) best = r;
    }
    return best;
  });

  // tools the pain reflex has paused (it lifts itself, so entries whose time has passed drop out here without a round trip)
  const paused = $derived((S.paused || []).filter((t) => new Date(t.until) > now));
  const fmtT = (d) => new Date(d).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' });
  const pausedTitle = $derived(paused.map((t) => `${t.tool} until ${fmtT(t.until)} — ${t.last || 'kept failing'}`).join('\n') + '\n\nClick to review or resume.');

  let now = $state(new Date());
  $effect(() => {
    const i = setInterval(() => (now = new Date()), 1000);
    return () => clearInterval(i);
  });
  const pad = (n) => String(n).padStart(2, '0');
</script>

<footer class="sb">
  <div class="leds">
    {#each st?.leds || [] as l (l.id)}
      <button class="led" title="{l.label}{l.detail ? ' — ' + l.detail : ''}" onclick={() => (l.id === 'ask' ? go('chat') : l.id === 'telegram' || l.id === 'browser' || l.id === 'obsidian' ? go('settings') : l.id === 'mcp' ? go('tools') : l.id === 'auto' ? go('autonomy') : null)}>
        <Led state={l.id === 'llm' && S.llm.down ? 'error' : l.id === 'llm' && S.llm.active > 0 ? 'ok' : l.state} pulse={l.state === 'attention'} live={l.id === 'llm' && (S.llm.active > 0 || l.detail === 'generating')} size={8} /><span>{l.label}</span>
      </button>
    {/each}
  </div>
  <div class="mid">
    {#if paused.length}<button class="pausedbtn" title={pausedTitle} onclick={() => go('tools')}><Led state="error" pulse size={7} /> {paused.length === 1 ? paused[0].tool + ' paused' : paused.length + ' tools paused'}</button>{/if}
  </div>
  <div class="right">
    {#if st?.version}<span class="ver" title="atlas v{st.version} — Settings → General → System has the same number; bumped with every shipped round">v{st.version}</span>{/if}
    {#if st && !st.setup}
      {#if tasks.length}<button class="mute lk" title="tasks: waiting for a worker · being worked on · paused until you answer" onclick={() => go('tasks')}>{tasks.join(' · ')}</button>
      {:else}<span class="mute" title="no tasks queued, running or waiting for an answer">tasks idle</span>{/if}
    {/if}
    {#if st && !st.pgvector}<span class="warnc" title="The pgvector extension is missing: memory search works, but compares embeddings in the app, which gets slow as memory grows.">vectors: fallback</span>{/if}
    {#if morseRun}<span class="morsebar" title="{morseRun.agent} — each mark is a tool call, a dash ran 8s or longer">{morseRun.morse}<span class="cur">·</span></span>{/if}
    <button class="wallbtn" title="Full-screen thinking wall" onclick={() => (S.wallOpen = true)}><Led state={runs.some((r) => !r.done) ? 'ok' : 'off'} live={runs.some((r) => !r.done)} size={6} /> thinking{#if runs.filter((r) => !r.done).length} · {runs.filter((r) => !r.done).length}{/if}</button>
    <span class="conn" title={connTitle}><Led state={connLed} pulse={S.conn !== 'open'} size={7} /> {connText}</span>
    <span class="clock" title="local time">{pad(now.getHours())}<span class="blink">:</span>{pad(now.getMinutes())}<span class="blink">:</span>{pad(now.getSeconds())}</span>
  </div>
</footer>

<style>
  .sb { grid-area: sb; display: flex; align-items: center; gap: 14px; padding: 0 10px; background: var(--panel-bg); border-top: 1px solid var(--line-2); font-size: 10.5px; text-transform: uppercase; letter-spacing: 0.07em; min-width: 0; overflow: hidden; }
  .leds { display: flex; gap: 12px; flex: none; align-items: center; }
  .clock { color: var(--fg-dim); font-variant-numeric: tabular-nums; letter-spacing: 0.05em; }
  .ver { color: var(--fg-mute); letter-spacing: 0.05em; }
  .ver:hover { color: var(--fg-dim); }
  .clock .blink { animation: clockblink 1s step-start infinite; }
  @keyframes clockblink { 50% { opacity: 0; } }
  .led { display: inline-flex; align-items: center; gap: 5px; background: none; border: 0; padding: 0; color: var(--fg-dim); font-size: 10.5px; letter-spacing: 0.07em; text-transform: uppercase; }
  .led:hover { color: var(--fg-hi); }
  .mid { flex: 1; min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; text-align: center; }
  .right { display: flex; gap: 12px; flex: none; align-items: center; }
  .lk { background: none; border: 0; padding: 0; font-size: 10.5px; letter-spacing: 0.07em; text-transform: uppercase; } .lk:hover { color: var(--fg); }
  .wallbtn { display: inline-flex; align-items: center; gap: 5px; background: none; border: 0; padding: 0; color: var(--fg-dim); font-size: 10.5px; letter-spacing: 0.07em; text-transform: uppercase; }
  .wallbtn:hover { color: var(--fg-hi); }
  .morsebar { font-variant-numeric: tabular-nums; font-size: 10.5px; letter-spacing: 0.18em; color: var(--fg-faint); white-space: nowrap; max-width: 14em; overflow: hidden; }
  .morsebar .cur { animation: morsedot 1.2s steps(1) infinite; }
  @keyframes morsedot { 50% { opacity: 0.12; } }
  .warnc { color: var(--warn); }
  .pausedbtn { display: inline-flex; align-items: center; gap: 5px; background: none; border: 0; padding: 0; color: var(--err, var(--warn)); font-size: 10.5px; letter-spacing: 0.07em; text-transform: uppercase; }
  .pausedbtn:hover { color: var(--fg-hi); }
  .conn { display: inline-flex; align-items: center; gap: 5px; color: var(--fg-dim); }
  @media (max-width: 820px) {
    .sb { padding: 0 8px env(safe-area-inset-bottom); min-height: 26px; gap: 8px; }
    .led span, .right .mute, .right .lk, .right .warnc { display: none; }
    .leds { gap: 9px; }
  }
</style>
